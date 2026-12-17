package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/vp8"
	_ "golang.org/x/image/vp8l"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

//go:embed static
var static embed.FS

//go:embed notfound.jpg
var notfound []byte

var (
	GALLERY_PATH        = ""
	THUMBNAILS_PATH     = ""
	INCLUDE_FILES_REGEX *regexp.Regexp
)

const defaultThumbnailName = "thumbnail.jpg"

var thumbNameMatch = regexp.MustCompile(`thumbnail\.(jpg|jpeg|png)$`)

var sem *semaphore.Weighted

// maxImagePixels is the largest image, in pixels, that thumbnails are
// made from. Decoding needs several bytes per pixel, and up to
// SG_CONCURRENT_THUMBS images are decoded at once. The default allows
// for the largest camera sensors and most panoramas.
var maxImagePixels int64 = 200_000_000

var galleryRoot, thumbsRoot *os.Root

type dirItem struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Thumbnail string `json:"thumbnail"`
	Dir       bool   `json:"dir"`
}

// openRoots opens the gallery and thumbnails directories as os.Roots.
// Every file access goes through these, so no request can reach a file
// outside them, whether by ".." or by a symlink that points elsewhere.
// Symlinks that stay inside their root keep working.
func openRoots() error {
	var err error
	if galleryRoot, err = os.OpenRoot(GALLERY_PATH); err != nil {
		return err
	}
	if err := os.MkdirAll(THUMBNAILS_PATH, 0o755); err != nil {
		return err
	}
	thumbsRoot, err = os.OpenRoot(THUMBNAILS_PATH)
	return err
}

// requestPath returns the part of the (already decoded) request path
// after prefix as a clean relative path, or "." for the root. Rooting
// the path at "/" before cleaning means any ".." elements can never climb
// above it. The os.Roots enforce this too; cleaning here keeps the paths
// handed back to the client tidy and the include-regex checks meaningful.
//
// Paths use standard URL path encoding, so "+" is a literal plus sign;
// escapePath produces the matching encoding for URLs the API hands out.
func requestPath(r *http.Request, prefix string) string {
	p := path.Clean("/" + strings.TrimPrefix(r.URL.Path, prefix))[1:]
	if p == "" {
		p = "."
	}
	return p
}

// escapePath URL-escapes each segment of a slash-separated path, so
// names containing characters such as "+", "%", "#", "?" or spaces
// survive the round trip through links, the URL hash and requestPath.
func escapePath(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// isHidden reports whether any element of the clean relative path p
// starts with a dot, like ".git", ".DS_Store" or macOS "._IMG_1234.jpg"
// files. Hidden files are left out of listings and never served.
func isHidden(p string) bool {
	for _, elem := range strings.Split(p, "/") {
		if strings.HasPrefix(elem, ".") && elem != "." {
			return true
		}
	}
	return false
}

// version identifies one version of a file by its modification time and
// size. It is the ETag of the file and of its thumbnail, and the API adds
// it to the URLs it hands out as ?v=, so an edited file gets a new URL.
func version(info fs.FileInfo) string {
	return strconv.FormatInt(info.ModTime().UnixNano(), 36) + "-" + strconv.FormatInt(info.Size(), 36)
}

// setCacheHeaders sets the ETag for content identified by ver. If the
// request names that version (?v=), as URLs from the API do, browsers
// may keep the response for good: a different version has a different
// URL. Otherwise they must revalidate, which costs a 304 when unchanged.
func setCacheHeaders(w http.ResponseWriter, r *http.Request, ver string) {
	w.Header().Set("ETag", `"`+ver+`"`)
	if r.URL.Query().Get("v") == ver {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
}

func readDir(root *os.Root, dir string) ([]fs.DirEntry, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func sendStatus(w http.ResponseWriter, code int) {
	http.Error(w, http.StatusText(code), code)
}

func handleApi(w http.ResponseWriter, r *http.Request) {
	apiPath := requestPath(r, "/api/")
	if isHidden(apiPath) {
		sendStatus(w, http.StatusNotFound)
		return
	}

	dirs, err := readDir(galleryRoot, apiPath)
	if err != nil {
		sendStatus(w, http.StatusNotFound)
		return
	}

	items := []dirItem{}
	for _, dirEntry := range dirs {
		if strings.HasPrefix(dirEntry.Name(), ".") {
			continue
		}
		if thumbNameMatch.MatchString(strings.ToLower(dirEntry.Name())) {
			continue
		}

		isDir := dirEntry.IsDir()
		var info fs.FileInfo
		if dirEntry.Type()&fs.ModeSymlink != 0 {
			// Resolve the link within the gallery. Links that point
			// outside it (or nowhere) can't be opened, so hide them;
			// links to folders inside it are shown as folders.
			info, err = galleryRoot.Stat(path.Join(apiPath, dirEntry.Name()))
			if err != nil {
				continue
			}
			isDir = info.IsDir()
		}

		if INCLUDE_FILES_REGEX != nil {
			if !isDir && !INCLUDE_FILES_REGEX.MatchString(strings.ToLower(dirEntry.Name())) {
				continue
			}
		}

		// Every path handed out is URL-escaped. For folders, Path is
		// the relative path the frontend puts in the URL hash and later
		// sends back to the API.
		escaped := escapePath(path.Join(apiPath, dirEntry.Name()))
		item := dirItem{
			Name:      dirEntry.Name(),
			Path:      "/gallery/" + escaped,
			Thumbnail: "/thumbnails/" + escaped,
			Dir:       isDir,
		}

		if item.Dir {
			item.Path = escaped
			item.Thumbnail += "/" + defaultThumbnailName
		} else {
			if info == nil {
				info, err = dirEntry.Info()
			}
			if err == nil {
				v := "?v=" + version(info)
				item.Path += v
				item.Thumbnail += v
			}
		}
		items = append(items, item)
	}

	// Listings change whenever files are added or removed.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(items); err != nil {
		log.Printf("failed to write API response: %s", err)
	}
}

const thumbnailSize = 400

// thumbnail scales img down to fit within size×size, keeping its aspect
// ratio. Images that already fit are returned unchanged. The sizes match
// what nfnt/resize's Thumbnail produced, which this replaces.
func thumbnail(img image.Image, size int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= size && h <= size {
		return img
	}

	if w > size {
		h = max(h*size/w, 1)
		w = size
	}
	if h > size {
		w = max(w*size/h, 1)
		h = size
	}

	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	return dst
}

// placeholderJPEG is served, but not cached, for files that can't be
// turned into a thumbnail: ones that aren't images, can't be decoded or
// are over the pixel limit.
var placeholderJPEG = sync.OnceValue(func() []byte {
	m := image.NewRGBA(image.Rect(0, 0, 400, 266))
	draw.Draw(m, m.Bounds(), image.Transparent, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, nil); err != nil {
		panic(err)
	}
	return buf.Bytes()
})

// thumbGroup makes concurrent requests for the same thumbnail share one
// generation instead of each decoding the original.
var thumbGroup singleflight.Group

// thumbsMade counts thumbnails generated from originals.
var thumbsMade atomic.Int64

// cacheTolerance allows for filesystems that store modification times
// coarsely, such as FAT with its 2 second resolution.
const cacheTolerance = 2 * time.Second

// cachedThumb returns the cached thumbnail at thumbPath if there is one
// for this version of the original: a saved thumbnail takes the
// original's modification time (see saveThumb), so any change to the
// original, including replacing it with an older file, invalidates it.
// Empty files, left by older versions of this server, don't count.
func cachedThumb(thumbPath string, srcModTime time.Time) []byte {
	f, err := thumbsRoot.Open(thumbPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 ||
		info.ModTime().Sub(srcModTime).Abs() > cacheTolerance {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	return data
}

// makeThumb returns a JPEG thumbnail of src, or the placeholder if src
// isn't an image it can thumbnail, and saves real thumbnails to
// thumbPath. Saving happens before it returns, so once a generation
// shared through thumbGroup finishes, later requests find the cache.
func makeThumb(src io.ReadSeeker, thumbPath string, srcModTime time.Time) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	// From here onwards, things get a little intensive, so limit the
	// number of concurrent executions of this code-path.
	if err := sem.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer sem.Release(1)

	// Check the dimensions in the header before decoding, which
	// allocates memory for every pixel: a small file can claim to be
	// enormous.
	cfg, _, err := image.DecodeConfig(src)
	if err != nil {
		return placeholderJPEG(), nil
	}
	if pixels := int64(cfg.Width) * int64(cfg.Height); pixels > maxImagePixels {
		log.Printf("not making a thumbnail of %s: %dx%d is over the limit of %d pixels (SG_MAX_IMAGE_PIXELS)",
			thumbPath, cfg.Width, cfg.Height, maxImagePixels)
		return placeholderJPEG(), nil
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	inputImage, _, err := image.Decode(src)
	if err != nil {
		return placeholderJPEG(), nil
	}
	thumbsMade.Add(1)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, thumbnail(inputImage, thumbnailSize), nil); err != nil {
		return nil, err
	}
	data := buf.Bytes()

	// A thumbnail that can't be cached can still be served.
	if err := saveThumb(thumbPath, data, srcModTime); err != nil {
		log.Printf("failed to save thumbnail %s: %s", thumbPath, err)
	}
	return data, nil
}

// saveThumb writes a thumbnail to a temporary file and renames it into
// place, so readers only ever see a complete thumbnail. It is given the
// original's modification time, which cachedThumb checks.
func saveThumb(thumbPath string, data []byte, srcModTime time.Time) error {
	dir := path.Dir(thumbPath)
	if err := thumbsRoot.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := path.Join(dir, fmt.Sprintf(".%s.%016x.tmp", path.Base(thumbPath), rand.Uint64()))
	if err := thumbsRoot.WriteFile(tmp, data, 0o644); err != nil {
		thumbsRoot.Remove(tmp)
		return err
	}
	if err := thumbsRoot.Chtimes(tmp, time.Now(), srcModTime); err != nil {
		thumbsRoot.Remove(tmp)
		return err
	}
	if err := thumbsRoot.Rename(tmp, thumbPath); err != nil {
		thumbsRoot.Remove(tmp)
		return err
	}
	return nil
}

// findThumbSource opens the folder thumbnail image in dir, a path
// relative to the gallery root.
func findThumbSource(dir string) (*os.File, error) {
	entries, err := readDir(galleryRoot, dir)
	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		if !thumbNameMatch.MatchString(strings.ToLower(entry.Name())) {
			continue
		}

		f, err := galleryRoot.Open(path.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if info, err := f.Stat(); err != nil || info.IsDir() {
			f.Close()
			continue
		}

		return f, nil
	}

	return nil, errors.New("source image for thumbnail not found")
}

// openThumbSource opens the original a thumbnail is made from.
func openThumbSource(urlPath string) (*os.File, error) {
	f, err := galleryRoot.Open(urlPath)
	if err == nil {
		return f, nil
	}
	// A folder's thumbnail is requested as thumbnail.jpg, but the
	// image in the folder may have a different case or extension.
	if path.Base(urlPath) == defaultThumbnailName {
		return findThumbSource(path.Dir(urlPath))
	}
	return nil, err
}

func thumbnailHandler(w http.ResponseWriter, r *http.Request) {
	urlPath := requestPath(r, "/thumbnails/")

	if isHidden(urlPath) || INCLUDE_FILES_REGEX != nil && !INCLUDE_FILES_REGEX.MatchString(strings.ToLower(urlPath)) {
		sendStatus(w, http.StatusNotFound)
		return
	}

	// Find the original first: a cached thumbnail is only served while
	// its original exists and hasn't changed.
	src, err := openThumbSource(urlPath)
	var srcInfo os.FileInfo
	if err == nil {
		defer src.Close()
		srcInfo, err = src.Stat()
	}
	if err != nil {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusNotFound)
		if _, err := w.Write(notfound); err != nil {
			log.Printf("failed to send notfound image: %s", err)
		}
		return
	}

	data := cachedThumb(urlPath, srcInfo.ModTime())
	if data == nil {
		v, err, _ := thumbGroup.Do(urlPath, func() (any, error) {
			// Check again: a generation that finished since the check
			// above has saved the thumbnail.
			if data := cachedThumb(urlPath, srcInfo.ModTime()); data != nil {
				return data, nil
			}
			return makeThumb(src, urlPath, srcInfo.ModTime())
		})
		if err != nil {
			log.Printf("failed to make thumbnail %s: %s", urlPath, err)
			sendStatus(w, http.StatusInternalServerError)
			return
		}
		data = v.([]byte)
	}

	w.Header().Set("Content-Type", "image/jpeg")
	if bytes.Equal(data, placeholderJPEG()) {
		// Not a real thumbnail, and not cached here either: the file
		// may become thumbnailable, for example if the limit is raised.
		w.Header().Set("Cache-Control", "no-cache")
		if _, err := w.Write(data); err != nil {
			log.Printf("failed to send thumbnail: %s", err)
		}
		return
	}
	// The thumbnail is derived from the original, so it shares its
	// version. ServeContent answers If-None-Match and If-Modified-Since.
	setCacheHeaders(w, r, version(srcInfo))
	http.ServeContent(w, r, "", srcInfo.ModTime(), bytes.NewReader(data))
}

func galleryHandler(w http.ResponseWriter, r *http.Request) {
	urlPath := requestPath(r, "/gallery/")

	if isHidden(urlPath) || INCLUDE_FILES_REGEX != nil && !INCLUDE_FILES_REGEX.MatchString(strings.ToLower(urlPath)) {
		sendStatus(w, http.StatusNotFound)
		return
	}

	f, err := galleryRoot.Open(urlPath)
	if err != nil {
		sendStatus(w, http.StatusNotFound)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		sendStatus(w, http.StatusNotFound)
		return
	}

	setGalleryFileSecurityHeaders(w, info.Name())

	// ServeContent handles Range requests (needed for seeking in, and
	// Safari playback of, videos), conditional requests (using the ETag
	// set here, and Last-Modified), HEAD and Content-Type.
	setCacheHeaders(w, r, version(info))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func main() {
	var ok bool
	GALLERY_PATH, ok = os.LookupEnv("SG_GALLERY_PATH")
	if !ok {
		GALLERY_PATH = "./gallery"
	}

	THUMBNAILS_PATH, ok = os.LookupEnv("SG_THUMBNAILS_PATH")
	if !ok {
		THUMBNAILS_PATH = "./thumbnails"
	}

	LISTEN_ADDR, ok := os.LookupEnv("SG_LISTEN_ADDR")
	if !ok {
		LISTEN_ADDR = "127.0.0.1:3000"
	}

	CONCURRENT_THUMBS, ok := os.LookupEnv("SG_CONCURRENT_THUMBS")
	if !ok {
		CONCURRENT_THUMBS = "16"
	}

	c, err := strconv.Atoi(CONCURRENT_THUMBS)
	if err != nil {
		log.Fatal(err)
	}

	if c < 1 {
		log.Fatal("SG_CONCURRENT_THUMBS must be greater than 0")
	}

	sem = semaphore.NewWeighted(int64(c))

	if v, ok := os.LookupEnv("SG_MAX_IMAGE_PIXELS"); ok {
		maxImagePixels, err = strconv.ParseInt(v, 10, 64)
		if err != nil {
			log.Fatal(err)
		}
		if maxImagePixels < 1 {
			log.Fatal("SG_MAX_IMAGE_PIXELS must be greater than 0")
		}
	}

	includeRegex, ok := os.LookupEnv("SG_INCLUDE_FILES_REGEX")
	if ok {
		INCLUDE_FILES_REGEX, err = regexp.Compile(includeRegex)
		if err != nil {
			log.Fatal(err)
		}
	}

	if err := openRoots(); err != nil {
		log.Fatal(err)
	}

	srv := &http.Server{
		Addr:              LISTEN_ADDR,
		Handler:           newHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("listening on http://%s", LISTEN_ADDR)
	log.Fatal(srv.ListenAndServe())
}

// appCSP is the Content-Security-Policy for the app itself: its page,
// script, stylesheet, API and thumbnails. Everything is same-origin and
// there are no inline scripts or styles, so script injected through a
// future XSS bug can't run or load anything from elsewhere.
const appCSP = "default-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'"

// withSecurityHeaders sets headers every response gets. With nosniff,
// browsers only run a response as a script or stylesheet if it is served
// with that type.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", appCSP)
		next.ServeHTTP(w, r)
	})
}

// setGalleryFileSecurityHeaders adjusts the headers for an original from
// the gallery. These are whatever someone put in the gallery, served from
// the app's own origin, so:
//
//   - The sandbox policy gives a file opened directly (an HTML page, or an
//     SVG, which can contain script) a unique origin with scripts, forms
//     and plugins disabled. Images and videos are unaffected. PDFs are
//     exempt, as browsers' PDF viewers don't work in a sandbox; they get
//     no policy at all, since object-src 'none' would block the viewer.
//   - JavaScript and CSS files are served as plain text, so together with
//     nosniff a page can never load one as a script or stylesheet.
func setGalleryFileSecurityHeaders(w http.ResponseWriter, name string) {
	ext := strings.ToLower(path.Ext(name))
	if ext == ".pdf" {
		w.Header().Del("Content-Security-Policy")
	} else {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}

	mediaType, _, _ := mime.ParseMediaType(mime.TypeByExtension(ext))
	if mediaType == "text/css" || strings.Contains(mediaType, "javascript") || strings.Contains(mediaType, "ecmascript") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
}

func newHandler() http.Handler {
	staticFiles, err := fs.Sub(static, "static")
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/", handleApi)
	mux.HandleFunc("GET /thumbnails/", thumbnailHandler)
	mux.HandleFunc("GET /gallery/", galleryHandler)
	mux.Handle("GET /", withStaticETags(staticFiles, http.FileServerFS(staticFiles)))
	return withSecurityHeaders(mux)
}

// withStaticETags gives the embedded static files ETags from hashes of
// their contents. Embedded files have no modification time, so without
// this browsers have nothing to revalidate them with. The ETags change
// whenever a new build changes a file.
func withStaticETags(fsys fs.FS, next http.Handler) http.Handler {
	etags := map[string]string{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		etags["/"+p] = `"` + hex.EncodeToString(sum[:12]) + `"`
		return nil
	})
	if err != nil {
		panic(err)
	}
	etags["/"] = etags["/index.html"]

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etag, ok := etags[r.URL.Path]; ok {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}
