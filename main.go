package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/vp8"
	_ "golang.org/x/image/vp8l"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/semaphore"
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

	dirs, err := readDir(galleryRoot, apiPath)
	if err != nil {
		sendStatus(w, http.StatusNotFound)
		return
	}

	items := []dirItem{}
	for _, dirEntry := range dirs {
		if thumbNameMatch.MatchString(strings.ToLower(dirEntry.Name())) {
			continue
		}

		isDir := dirEntry.IsDir()
		if dirEntry.Type()&fs.ModeSymlink != 0 {
			// Resolve the link within the gallery. Links that point
			// outside it (or nowhere) can't be opened, so hide them;
			// links to folders inside it are shown as folders.
			info, err := galleryRoot.Stat(path.Join(apiPath, dirEntry.Name()))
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
		}
		items = append(items, item)
	}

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

// makeThumb writes a thumbnail of origFile to dest and caches it at
// thumbPath, which is relative to the thumbnails root.
func makeThumb(dest io.Writer, origFile io.Reader, thumbPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	// From here onwards, things get a little intensive, so limit the
	// number of concurrent executions of this code-path.
	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer sem.Release(1)

	if err := thumbsRoot.MkdirAll(path.Dir(thumbPath), 0o755); err != nil {
		return err
	}

	// If the original file can't be decoded as an image, then generate
	// an all-black default image and return that.
	inputImage, _, err := image.Decode(origFile)
	if err != nil {
		// TODO: This could be done once beforehand.
		m := image.NewRGBA(image.Rect(0, 0, 400, 266))
		draw.Draw(m, m.Bounds(), image.Transparent, image.Point{}, draw.Src)

		// Encode directly to the response
		if err := jpeg.Encode(dest, m, nil); err != nil {
			return err
		}
		return nil
	}

	// If the thumbnail file didn't exist at all, then attempt to create
	// all the parent directories and create the file. We create the
	// file here, despite not writing to it with this handle, because we
	// want to return an error within this request context.
	thumbFile, err := thumbsRoot.Create(thumbPath)
	if err != nil {
		return err
	}
	defer thumbFile.Close()

	// The original file is a valid image, generate and store a
	// thumbnail.
	generatedThumb := thumbnail(inputImage, thumbnailSize)

	// Encode the thumbnail to an in-memory buffer
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, generatedThumb, nil); err != nil {
		return err
	}

	// Asynchronously write the encoded thumbnail to disk. By first
	// making a copy of the buffer contents, then passing that to the
	// goroutine.
	bufCopy := make([]byte, buf.Len())
	copy(bufCopy, buf.Bytes())

	go func(buf []byte) {
		// The handle for the file may not last long enough to be
		// accessed here, so open the file again.
		f, err := thumbsRoot.OpenFile(thumbPath, os.O_WRONLY, 0)
		if err != nil {
			log.Printf("failed to write thumbnail to disk: %s", err.Error())
			return
		}
		defer f.Close()

		if _, err := f.Write(buf); err != nil {
			log.Printf("failed to write thumbnail to disk: %s", err.Error())
		}
	}(bufCopy)

	// Write out the in-memory thumbnail to the response.
	if _, err := buf.WriteTo(dest); err != nil {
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

func thumbnailHandler(w http.ResponseWriter, r *http.Request) {
	urlPath := requestPath(r, "/thumbnails/")

	if INCLUDE_FILES_REGEX != nil && !INCLUDE_FILES_REGEX.MatchString(strings.ToLower(urlPath)) {
		sendStatus(w, http.StatusNotFound)
		return
	}

	thumbPresent := true
	// Check to see if the thumbnail exists on disk
	thumbFile, err := thumbsRoot.Open(urlPath)
	if err != nil {
		// The thumbnail doesn't exist
		thumbPresent = false
	} else {
		defer thumbFile.Close()

		// The thumbnail file exits, but the file may be empty.
		stat, err := thumbFile.Stat()
		if err != nil || stat.Size() < 1 {
			thumbPresent = false
		}
	}

	// If the thumbnail exists, send it.
	if thumbPresent {
		if _, err := io.Copy(w, thumbFile); err != nil {
			log.Printf("failed to send thumbnail: %s", err)
		}
		return
	}

	// The thumbnail isn't present, generate it if necessary.

	// Don't continue if the original file isn't present.
	origFile, err := galleryRoot.Open(urlPath)
	if err != nil {
		// There's an edge-case where the request is for a thumbnail
		// called thumbnail.jpg, but the original image for it would
		// have uppercases, or a different extension/format. Handle this
		// special case.
		if path.Base(urlPath) == defaultThumbnailName {
			// Iterate over the gallery directory and try to find a
			// match.
			origFile, _ = findThumbSource(path.Dir(urlPath))
		}
	}
	defer origFile.Close()

	// The original file doesn't exist, return 404 and a notfound
	// image.
	if origFile == nil {
		w.WriteHeader(http.StatusNotFound)
		if _, err := w.Write(notfound); err != nil {
			log.Printf("failed to send notfound image: %s", err)
		}
		return
	}

	if err := makeThumb(w, origFile, urlPath); err != nil {
		sendStatus(w, http.StatusInternalServerError)
	}
}

func galleryHandler(w http.ResponseWriter, r *http.Request) {
	urlPath := requestPath(r, "/gallery/")

	if INCLUDE_FILES_REGEX != nil && !INCLUDE_FILES_REGEX.MatchString(strings.ToLower(urlPath)) {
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

	// ServeContent handles Range requests (needed for seeking in, and
	// Safari playback of, videos), conditional requests, HEAD and
	// Content-Type.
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

func newHandler() http.Handler {
	staticFiles, err := fs.Sub(static, "static")
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/", handleApi)
	mux.HandleFunc("GET /thumbnails/", thumbnailHandler)
	mux.HandleFunc("GET /gallery/", galleryHandler)
	mux.Handle("GET /", http.FileServerFS(staticFiles))
	return mux
}
