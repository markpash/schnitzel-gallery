package main

import (
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

const secretMarker = "do-not-serve-this-secret"

// setupGallery creates this layout in a temp dir and points the server at it:
//
//	root/secret.txt          (outside the gallery; must never be reachable)
//	root/secret.png          (outside the gallery; a valid image)
//	root/gallery/sub/a.png
//	root/cache/thumbnails/   (one level deeper than the gallery, so a
//	                          traversal resolves differently against each)
func setupGallery(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "gallery", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cache", "thumbnails"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte(secretMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	writePNG(t, filepath.Join(root, "secret.png"))
	writePNG(t, filepath.Join(root, "gallery", "sub", "a.png"))

	GALLERY_PATH = filepath.Join(root, "gallery")
	THUMBNAILS_PATH = filepath.Join(root, "cache", "thumbnails")
	INCLUDE_FILES_REGEX = nil
	sem = semaphore.NewWeighted(4)
	if err := openRoots(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		galleryRoot.Close()
		thumbsRoot.Close()
	})

	return root
}

func writePNG(t *testing.T, name string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		img.Set(x, x, color.RGBA{255, 0, 0, 255})
	}
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, target string) (int, string) {
	t.Helper()
	resp, body := do(t, http.MethodGet, target, nil)
	return resp.StatusCode, body
}

// do sends a request through the full router. The target is parsed as a
// server would parse the request line, so "..", "%2F" and friends arrive
// exactly as written.
func do(t *testing.T, method, target string, header http.Header) (*http.Response, string) {
	t.Helper()
	return serve(t, newHandler(), method, target, header)
}

// direct sends a GET straight to the handler for the target's prefix,
// bypassing the router, which redirects paths containing a literal "..",
// so the handlers' protection is tested on its own for those too.
func direct(t *testing.T, target string) (int, string) {
	t.Helper()
	handlers := map[string]http.HandlerFunc{
		"/api/":        handleApi,
		"/gallery/":    galleryHandler,
		"/thumbnails/": thumbnailHandler,
	}
	for prefix, h := range handlers {
		if strings.HasPrefix(target, prefix) {
			resp, body := serve(t, h, http.MethodGet, target, nil)
			return resp.StatusCode, body
		}
	}
	t.Fatalf("no handler for %s", target)
	return 0, ""
}

func serve(t *testing.T, h http.Handler, method, target string, header http.Header) (*http.Response, string) {
	t.Helper()
	// httptest.NewRequest panics on a malformed URL; fail cleanly instead.
	if _, err := url.ParseRequestURI(target); err != nil {
		t.Fatalf("%s %s: not a valid request URI: %v", method, target, err)
	}
	req := httptest.NewRequest(method, target, nil)
	for k, vs := range header {
		req.Header[k] = vs
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestPathTraversalIsBlocked(t *testing.T) {
	root := setupGallery(t)

	targets := []string{
		"/gallery/..%2Fsecret.txt",
		"/gallery/..%2f..%2fsecret.txt",
		"/gallery/sub%2F..%2F..%2Fsecret.txt",
		"/gallery/%2e%2e%2Fsecret.txt",
		"/gallery/../secret.txt",
		"/thumbnails/..%2Fsecret.txt",
		"/thumbnails/..%2Fsecret.png",
		"/thumbnails/%2e%2e%2F%2e%2e%2Fsecret.txt",
		"/api/..%2F",
		"/api/..%2F..%2F",
		"/api/sub%2F..%2F..%2F",
	}

	for _, target := range targets {
		for via, send := range map[string]func(*testing.T, string) (int, string){"router": get, "handler": direct} {
			status, body := send(t, target)
			if strings.Contains(body, secretMarker) {
				t.Errorf("GET %s via %s leaked secret.txt contents (status %d)", target, via, status)
			}
			if status == http.StatusOK && (strings.Contains(body, "secret.txt") || strings.Contains(body, "secret.png")) {
				t.Errorf("GET %s via %s listed files outside the gallery (status %d): %s", target, via, status, body)
			}
		}
	}

	// A traversal through the thumbnail handler must not create files or
	// directories anywhere outside the thumbnails directory.
	// "../gallery/sub/a.png" resolves to the real image against the
	// gallery dir, but to root/cache/gallery/sub/a.png against the
	// thumbnails dir.
	for _, target := range []string{
		"/thumbnails/..%2Fgallery%2Fsub%2Fa.png",
		"/thumbnails/..%2F..%2Fgallery%2Fsub%2Fa.png",
		"/thumbnails/..%2Fsecret.png",
	} {
		get(t, target)
		direct(t, target)
	}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case rel == ".", rel == "secret.txt", rel == "secret.png",
			rel == "gallery", strings.HasPrefix(rel, "gallery"+string(filepath.Separator)),
			rel == "cache", rel == filepath.Join("cache", "thumbnails"),
			strings.HasPrefix(rel, filepath.Join("cache", "thumbnails")+string(filepath.Separator)):
			return nil
		}
		t.Errorf("unexpected file created outside thumbnails dir: %s", rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNormalRequestsStillWork(t *testing.T) {
	setupGallery(t)

	status, body := get(t, "/api/")
	if status != http.StatusOK || !strings.Contains(body, `"name":"sub"`) {
		t.Errorf("GET /api/ = %d %s", status, body)
	}

	status, body = get(t, "/api/sub")
	if status != http.StatusOK || !strings.Contains(body, `"name":"a.png"`) {
		t.Errorf("GET /api/sub = %d %s", status, body)
	}

	status, body = get(t, "/gallery/sub/a.png")
	if status != http.StatusOK || !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("GET /gallery/sub/a.png = %d, body is not the PNG", status)
	}

	// A harmless encoded ".." that stays inside the gallery still
	// resolves. (The router passes "%2F" through unchanged, so this, like
	// the traversal attempts, is down to the handler.)
	status, body = get(t, "/gallery/sub%2F..%2Fsub%2Fa.png")
	if status != http.StatusOK || !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("GET /gallery/sub/../sub/a.png = %d, body is not the PNG", status)
	}

	resp, body := do(t, http.MethodGet, "/thumbnails/sub/a.png", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, "\xff\xd8") {
		t.Errorf("GET /thumbnails/sub/a.png = %d, body is not a JPEG", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("thumbnail Content-Type = %q, want image/jpeg", ct)
	}

	resp, body = do(t, http.MethodGet, "/", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "<title>Schnitzel Gallery</title>") {
		t.Errorf("GET / = %d, not the index page", resp.StatusCode)
	}
	for _, target := range []string{"/index.js", "/styles.css"} {
		if status, _ := get(t, target); status != http.StatusOK {
			t.Errorf("GET %s = %d", target, status)
		}
	}
	if status, _ := get(t, "/nope.html"); status != http.StatusNotFound {
		t.Errorf("GET /nope.html = %d, want 404", status)
	}
	if info, err := os.Stat(filepath.Join(THUMBNAILS_PATH, "sub", "a.png")); err != nil || info.Size() == 0 {
		t.Errorf("thumbnail was not cached inside the thumbnails dir: %v", err)
	}
}

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
}

func TestSymlinksCannotEscape(t *testing.T) {
	root := setupGallery(t)
	gallery := filepath.Join(root, "gallery")

	if err := os.MkdirAll(filepath.Join(root, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePNG(t, filepath.Join(root, "outside", "secret.png"))
	if err := os.WriteFile(filepath.Join(root, "outside", "secret.txt"), []byte(secretMarker), 0o644); err != nil {
		t.Fatal(err)
	}

	// Links that point out of the gallery.
	symlink(t, "../outside", filepath.Join(gallery, "link-out"))
	symlink(t, filepath.Join(root, "secret.txt"), filepath.Join(gallery, "link-abs.txt"))
	symlink(t, "../../secret.png", filepath.Join(gallery, "sub", "link-up.png"))
	// Links that stay inside it.
	symlink(t, "sub", filepath.Join(gallery, "link-in"))
	symlink(t, "a.png", filepath.Join(gallery, "sub", "a-link.png"))
	// A link inside the thumbnails dir must not let the server read
	// thumbnails from, or write them to, somewhere else.
	symlink(t, filepath.Join(root, "outside"), filepath.Join(THUMBNAILS_PATH, "sub"))

	for _, target := range []string{
		"/api/link-out",
		"/gallery/link-out%2Fsecret.txt",
		"/gallery/link-out%2Fsecret.png",
		"/gallery/link-abs.txt",
		"/gallery/sub%2Flink-up.png",
		"/thumbnails/link-out%2Fsecret.png",
		"/thumbnails/sub%2Flink-up.png",
	} {
		status, body := get(t, target)
		if status == http.StatusOK || strings.Contains(body, secretMarker) || strings.Contains(body, "secret.png") {
			t.Errorf("GET %s followed a symlink out of the gallery (status %d)", target, status)
		}
	}

	// Escaping links are hidden from listings; links within the gallery
	// are listed, and a link to a folder is shown as a folder.
	_, body := get(t, "/api/")
	if strings.Contains(body, "link-out") || strings.Contains(body, "link-abs") {
		t.Errorf("listing shows symlinks that point outside the gallery: %s", body)
	}
	if !strings.Contains(body, `{"name":"link-in","path":"link-in","thumbnail":"/thumbnails/link-in/thumbnail.jpg","dir":true}`) {
		t.Errorf("listing does not show link-in as a folder: %s", body)
	}
	_, body = get(t, "/api/sub")
	if strings.Contains(body, "link-up") || !strings.Contains(body, `"name":"a-link.png"`) {
		t.Errorf("sub listing is wrong: %s", body)
	}

	for _, target := range []string{"/api/link-in", "/gallery/link-in%2Fa.png", "/gallery/sub/a-link.png"} {
		if status, _ := get(t, target); status != http.StatusOK {
			t.Errorf("GET %s = %d, want 200 for a symlink inside the gallery", target, status)
		}
	}

	if status, _ := get(t, "/thumbnails/sub/secret.png"); status == http.StatusOK {
		t.Errorf("thumbnail served through a symlink out of the thumbnails dir")
	}
	get(t, "/thumbnails/sub/a.png")
	if _, err := os.Stat(filepath.Join(root, "outside", "a.png")); err == nil {
		t.Errorf("thumbnail written through a symlink out of the thumbnails dir")
	}
}

func TestGalleryFileServing(t *testing.T) {
	root := setupGallery(t)

	// A file well beyond any single buffer, to exercise streaming.
	big := make([]byte, 3<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	if err := os.WriteFile(filepath.Join(root, "gallery", "big.mp4"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := do(t, http.MethodGet, "/gallery/big.mp4", nil)
	if resp.StatusCode != http.StatusOK || body != string(big) {
		t.Errorf("GET big.mp4 = %d, %d bytes; want 200, %d bytes", resp.StatusCode, len(body), len(big))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", ar)
	}

	resp, body = do(t, http.MethodGet, "/gallery/big.mp4", http.Header{"Range": {"bytes=1000000-1000009"}})
	if resp.StatusCode != http.StatusPartialContent || body != string(big[1000000:1000010]) {
		t.Errorf("Range request = %d, %q", resp.StatusCode, body)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 1000000-1000009/3145728" {
		t.Errorf("Content-Range = %q", cr)
	}

	resp, _ = do(t, http.MethodGet, "/gallery/big.mp4", http.Header{"Range": {"bytes=9999999-"}})
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("unsatisfiable Range = %d, want 416", resp.StatusCode)
	}

	resp, body = do(t, http.MethodHead, "/gallery/big.mp4", nil)
	if resp.StatusCode != http.StatusOK || body != "" || resp.ContentLength != int64(len(big)) {
		t.Errorf("HEAD = %d, body %d bytes, Content-Length %d", resp.StatusCode, len(body), resp.ContentLength)
	}

	lastModified := resp.Header.Get("Last-Modified")
	resp, body = do(t, http.MethodGet, "/gallery/big.mp4", http.Header{"If-Modified-Since": {lastModified}})
	if resp.StatusCode != http.StatusNotModified || body != "" {
		t.Errorf("conditional GET = %d, body %d bytes; want 304, empty", resp.StatusCode, len(body))
	}

	// Names with characters that are special in URLs.
	name := "what? #1 100%.png"
	writePNG(t, filepath.Join(root, "gallery", name))
	resp, body = do(t, http.MethodGet, "/gallery/what%3F%20%231%20100%25.png", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("GET %q = %d", name, resp.StatusCode)
	}

	for _, target := range []string{"/gallery/", "/gallery/sub", "/gallery/missing.png"} {
		if status, _ := get(t, target); status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, status)
		}
	}
}

// Names that need care in URLs: "+" is the one the old encoding broke
// ("c+d" was read back as "c d"), but each of these used to fail
// somewhere, mostly as the parent of another file or folder.
var awkwardNames = []string{
	"c+d", "two words", "100% real", "what?", "#hash", "a&b=c",
	"semi;colon", `quote"s`, "back\\slash", "ünïcödé", "dots...",
}

func TestAwkwardNamesRoundTrip(t *testing.T) {
	root := setupGallery(t)
	for _, name := range awkwardNames {
		dir := filepath.Join(root, "gallery", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writePNG(t, filepath.Join(dir, name+".png"))
		writePNG(t, filepath.Join(dir, "thumbnail.png"))
	}

	list := func(apiPath string) []dirItem {
		t.Helper()
		resp, body := do(t, http.MethodGet, "/api/"+apiPath, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/%s = %d", apiPath, resp.StatusCode)
		}
		var items []dirItem
		if err := json.Unmarshal([]byte(body), &items); err != nil {
			t.Fatal(err)
		}
		return items
	}
	isImage := func(target, prefix string) bool {
		t.Helper()
		status, body := get(t, target)
		return status == http.StatusOK && strings.HasPrefix(body, prefix)
	}

	// Follow every link the API hands out, exactly as the frontend does:
	// folders go through the URL hash and back to the API, files and
	// thumbnails are fetched as given.
	found := map[string]bool{}
	for _, d := range list("") {
		if !d.Dir || d.Name == "sub" { // "sub" is part of the default layout
			continue
		}
		found[d.Name] = true
		if want := escapePath(d.Name); d.Path != want {
			t.Errorf("folder %q has path %q, want %q", d.Name, d.Path, want)
		}
		if !isImage(d.Thumbnail, "\xff\xd8") {
			t.Errorf("folder %q: thumbnail %s does not load", d.Name, d.Thumbnail)
		}
		files := list(d.Path)
		if len(files) != 1 || files[0].Name != d.Name+".png" {
			t.Errorf("folder %q (/api/%s) lists %+v, want just %q", d.Name, d.Path, files, d.Name+".png")
			continue
		}
		if !isImage(files[0].Path, "\x89PNG") {
			t.Errorf("file %q: %s does not load", files[0].Name, files[0].Path)
		}
		if !isImage(files[0].Thumbnail, "\xff\xd8") {
			t.Errorf("file %q: thumbnail %s does not load", files[0].Name, files[0].Thumbnail)
		}
	}
	for _, name := range awkwardNames {
		if !found[name] {
			t.Errorf("folder %q missing from the listing", name)
		}
	}

	// "+" is a literal plus, not a space.
	if items := list("c+d"); len(items) != 1 || items[0].Name != "c+d.png" {
		t.Errorf("GET /api/c+d = %+v, want the c+d folder", items)
	}
	if status, _ := get(t, "/api/c%20d"); status != http.StatusNotFound {
		t.Errorf("GET /api/c%%20d = %d, want 404 (there is no \"c d\" folder)", status)
	}
}

func TestThumbnail(t *testing.T) {
	cases := []struct{ w, h, wantW, wantH int }{
		{1200, 800, 400, 266},  // landscape
		{800, 1200, 266, 400},  // portrait
		{3000, 2000, 400, 266}, // large photo
		{401, 401, 400, 400},   // just over, square
		{4000, 10, 400, 1},     // extreme panorama: height clamps to 1
		{10, 4000, 1, 400},     // extreme tall: width clamps to 1
		{500, 300, 400, 240},
		{300, 500, 240, 400},
	}
	for _, c := range cases {
		src := image.NewNRGBA(image.Rect(0, 0, c.w, c.h))
		got := thumbnail(src, thumbnailSize).Bounds()
		if got.Dx() != c.wantW || got.Dy() != c.wantH {
			t.Errorf("thumbnail of %dx%d is %dx%d, want %dx%d", c.w, c.h, got.Dx(), got.Dy(), c.wantW, c.wantH)
		}
	}

	// Images that already fit, including a non-zero origin, come back
	// as they are.
	for _, r := range []image.Rectangle{
		image.Rect(0, 0, 400, 400),
		image.Rect(0, 0, 300, 200),
		image.Rect(50, 50, 450, 350),
	} {
		src := image.NewNRGBA(r)
		if got := thumbnail(src, thumbnailSize); got != image.Image(src) {
			t.Errorf("thumbnail of %v was rescaled, want it returned unchanged", r)
		}
	}

	// Colours survive scaling, including from a non-zero origin.
	src := image.NewNRGBA(image.Rect(100, 100, 1300, 900))
	for y := 100; y < 900; y++ {
		for x := 100; x < 1300; x++ {
			if x < 700 {
				src.Set(x, y, color.NRGBA{200, 30, 30, 255})
			} else {
				src.Set(x, y, color.NRGBA{30, 30, 200, 255})
			}
		}
	}
	thumb := thumbnail(src, thumbnailSize)
	left := color.NRGBAModel.Convert(thumb.At(50, 133)).(color.NRGBA)
	right := color.NRGBAModel.Convert(thumb.At(350, 133)).(color.NRGBA)
	if left != (color.NRGBA{200, 30, 30, 255}) || right != (color.NRGBA{30, 30, 200, 255}) {
		t.Errorf("thumbnail colours are %v and %v, want the source's red and blue", left, right)
	}
}

// thumbColour fetches a thumbnail and returns its status and the colour
// at its centre.
func thumbColour(t *testing.T, target string) (int, color.RGBA) {
	t.Helper()
	resp, body := do(t, http.MethodGet, target, nil)
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("GET %s: Content-Type %q, want image/jpeg", target, ct)
	}
	img, err := jpeg.Decode(strings.NewReader(body))
	if err != nil {
		t.Fatalf("GET %s: not a complete JPEG: %v", target, err)
	}
	b := img.Bounds()
	r, g, bl, _ := img.At((b.Min.X+b.Max.X)/2, (b.Min.Y+b.Max.Y)/2).RGBA()
	return resp.StatusCode, color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), 255}
}

func writeSolidPNG(t *testing.T, name string, w, h int, c color.Color) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{c}, image.Point{}, draw.Src)
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func near(a, b color.RGBA) bool {
	d := func(x, y uint8) int { return max(int(x), int(y)) - min(int(x), int(y)) }
	return d(a.R, b.R) < 12 && d(a.G, b.G) < 12 && d(a.B, b.B) < 12
}

var (
	red  = color.RGBA{220, 20, 20, 255}
	blue = color.RGBA{20, 20, 220, 255}
)

func TestThumbnailCacheFollowsOriginal(t *testing.T) {
	root := setupGallery(t)
	orig := filepath.Join(root, "gallery", "photo.png")
	cached := filepath.Join(THUMBNAILS_PATH, "photo.png")
	setTime := func(name string, tm time.Time) {
		t.Helper()
		if err := os.Chtimes(name, tm, tm); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

	writeSolidPNG(t, orig, 800, 600, red)
	setTime(orig, t0)
	if _, c := thumbColour(t, "/thumbnails/photo.png"); !near(c, red) {
		t.Fatalf("first thumbnail is %v, want red", c)
	}
	info, err := os.Stat(cached)
	if err != nil {
		t.Fatalf("thumbnail was not cached: %v", err)
	}
	if !info.ModTime().Equal(t0) {
		t.Errorf("cached thumbnail has mtime %v, want the original's %v", info.ModTime(), t0)
	}

	// Served from the cache while the original is unchanged.
	made := thumbsMade.Load()
	thumbColour(t, "/thumbnails/photo.png")
	if thumbsMade.Load() != made {
		t.Errorf("unchanged original was regenerated instead of served from the cache")
	}

	// Editing the original (newer mtime) regenerates the thumbnail.
	writeSolidPNG(t, orig, 800, 600, blue)
	setTime(orig, t0.Add(time.Hour))
	if _, c := thumbColour(t, "/thumbnails/photo.png"); !near(c, blue) {
		t.Errorf("thumbnail after editing the original is %v, want blue", c)
	}

	// So does replacing it with an older file, such as a restore from
	// backup or an rsync that keeps modification times.
	writeSolidPNG(t, orig, 800, 600, red)
	setTime(orig, t0.Add(-24*time.Hour))
	if _, c := thumbColour(t, "/thumbnails/photo.png"); !near(c, red) {
		t.Errorf("thumbnail after replacing the original with an older file is %v, want red", c)
	}

	// Once the original is deleted, its cached thumbnail isn't served.
	if err := os.Remove(orig); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, "/thumbnails/photo.png"); status != http.StatusNotFound {
		t.Errorf("thumbnail of a deleted original = %d, want 404", status)
	}

	// Folder thumbnails follow their source image too, whatever its
	// case or extension.
	folderThumb := filepath.Join(root, "gallery", "sub", "Thumbnail.PNG")
	writeSolidPNG(t, folderThumb, 800, 600, red)
	setTime(folderThumb, t0)
	if _, c := thumbColour(t, "/thumbnails/sub/thumbnail.jpg"); !near(c, red) {
		t.Errorf("folder thumbnail is %v, want red", c)
	}
	writeSolidPNG(t, folderThumb, 800, 600, blue)
	setTime(folderThumb, t0.Add(time.Hour))
	if _, c := thumbColour(t, "/thumbnails/sub/thumbnail.jpg"); !near(c, blue) {
		t.Errorf("folder thumbnail after editing its source is %v, want blue", c)
	}

	// An empty file, as older versions of this server could leave
	// behind, is regenerated rather than served.
	writeSolidPNG(t, orig, 800, 600, blue)
	if err := os.WriteFile(cached, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, c := thumbColour(t, "/thumbnails/photo.png"); !near(c, blue) {
		t.Errorf("thumbnail replacing an empty cache file is %v, want blue", c)
	}
}

func TestConcurrentThumbnailRequestsShareOneGeneration(t *testing.T) {
	root := setupGallery(t)
	writeSolidPNG(t, filepath.Join(root, "gallery", "big.png"), 2400, 1600, blue)

	made := thumbsMade.Load()
	const n = 20
	results := make(chan string, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			req := httptest.NewRequest(http.MethodGet, "/thumbnails/big.png", nil)
			rec := httptest.NewRecorder()
			newHandler().ServeHTTP(rec, req)
			results <- rec.Body.String()
		}()
	}
	close(start)
	var first string
	for i := range n {
		body := <-results
		if _, err := jpeg.Decode(strings.NewReader(body)); err != nil {
			t.Fatalf("response %d is not a complete JPEG: %v", i, err)
		}
		if i == 0 {
			first = body
		} else if body != first {
			t.Errorf("response %d differs from the first", i)
		}
	}
	// Requests that arrive after the first generation finished are
	// served from the cache, so this is 1 whatever the timing.
	if got := thumbsMade.Load() - made; got != 1 {
		t.Errorf("%d concurrent requests generated the thumbnail %d times, want 1", n, got)
	}

	cached, err := os.ReadFile(filepath.Join(THUMBNAILS_PATH, "big.png"))
	if err != nil || string(cached) != first {
		t.Errorf("cached thumbnail is missing or differs from what was served: %v", err)
	}
	entries, _ := os.ReadDir(THUMBNAILS_PATH)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestThumbnailPlaceholders(t *testing.T) {
	root := setupGallery(t)
	writeSolidPNG(t, filepath.Join(root, "gallery", "huge.png"), 600, 400, blue)
	if err := os.WriteFile(filepath.Join(root, "gallery", "notes.txt"), []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pretend the limit is small, rather than making a gigantic image.
	defer func(old int64) { maxImagePixels = old }(maxImagePixels)
	maxImagePixels = 600*400 - 1

	made := thumbsMade.Load()
	for _, target := range []string{"/thumbnails/huge.png", "/thumbnails/notes.txt"} {
		resp, body := do(t, http.MethodGet, target, nil)
		img, err := jpeg.Decode(strings.NewReader(body))
		if resp.StatusCode != http.StatusOK || err != nil || img.Bounds() != image.Rect(0, 0, 400, 266) {
			t.Errorf("GET %s = %d, %v; want the 400x266 placeholder", target, resp.StatusCode, err)
			continue
		}
		if _, c := thumbColour(t, target); !near(c, color.RGBA{0, 0, 0, 255}) {
			t.Errorf("GET %s: placeholder is %v, want black", target, c)
		}
		if _, err := os.Stat(filepath.Join(THUMBNAILS_PATH, strings.TrimPrefix(target, "/thumbnails/"))); err == nil {
			t.Errorf("GET %s: placeholder was cached", target)
		}
	}
	if thumbsMade.Load() != made {
		t.Errorf("an image over the pixel limit was decoded")
	}

	// At the limit, it is thumbnailed as normal.
	maxImagePixels = 600 * 400
	if _, c := thumbColour(t, "/thumbnails/huge.png"); !near(c, blue) {
		t.Errorf("image at the pixel limit gave %v, want its blue thumbnail", c)
	}
}

func TestHiddenFiles(t *testing.T) {
	root := setupGallery(t)
	g := filepath.Join(root, "gallery")
	for _, d := range []string{".git", "sub/.cache", "visible"} {
		if err := os.MkdirAll(filepath.Join(g, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{".hidden.png", "._IMG_1234.png", ".git/x.png", "sub/.cache/y.png", "visible/ok.png"} {
		writePNG(t, filepath.Join(g, f))
	}
	if err := os.WriteFile(filepath.Join(g, ".git", "config"), []byte(secretMarker), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"/api/", "/api/sub"} {
		_, body := get(t, target)
		if strings.Contains(body, `"name":".`) {
			t.Errorf("GET %s lists hidden files: %s", target, body)
		}
	}
	_, body := get(t, "/api/")
	if !strings.Contains(body, `"name":"visible"`) {
		t.Errorf("GET /api/ is missing the visible folder: %s", body)
	}

	for _, target := range []string{
		"/api/.git",
		"/api/sub/.cache",
		"/gallery/.hidden.png",
		"/gallery/._IMG_1234.png",
		"/gallery/.git/config",
		"/gallery/.git/x.png",
		"/gallery/sub/.cache/y.png",
		"/gallery/%2Ehidden.png",
		"/thumbnails/.hidden.png",
		"/thumbnails/.git/x.png",
		"/thumbnails/sub/.cache/y.png",
	} {
		status, body := get(t, target)
		if status != http.StatusNotFound || strings.Contains(body, secretMarker) {
			t.Errorf("GET %s = %d, want 404 for a hidden file", target, status)
		}
	}
	if status, _ := get(t, "/gallery/visible/ok.png"); status != http.StatusOK {
		t.Errorf("GET /gallery/visible/ok.png = %d, want 200", status)
	}

	// The server's own temporary thumbnail files are hidden too.
	if err := os.WriteFile(filepath.Join(THUMBNAILS_PATH, ".a.png.0123.tmp"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, "/thumbnails/.a.png.0123.tmp"); status != http.StatusNotFound {
		t.Errorf("temporary thumbnail file served with status %d", status)
	}
}

func TestCachingHeaders(t *testing.T) {
	root := setupGallery(t)
	orig := filepath.Join(root, "gallery", "photo.png")
	writeSolidPNG(t, orig, 800, 600, red)
	t0 := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(orig, t0, t0); err != nil {
		t.Fatal(err)
	}

	item := func() dirItem {
		t.Helper()
		resp, body := do(t, http.MethodGet, "/api/", nil)
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("API Cache-Control = %q, want no-cache", cc)
		}
		var items []dirItem
		if err := json.Unmarshal([]byte(body), &items); err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.Name == "photo.png" {
				return it
			}
		}
		t.Fatalf("photo.png not listed: %s", body)
		return dirItem{}
	}

	before := item()
	for _, u := range []string{before.Path, before.Thumbnail} {
		if !strings.Contains(u, "?v=") {
			t.Fatalf("API URL %q has no version", u)
		}
	}

	for _, kind := range []struct{ name, versioned, plain string }{
		{"original", before.Path, "/gallery/photo.png"},
		{"thumbnail", before.Thumbnail, "/thumbnails/photo.png"},
	} {
		// The URL from the API, with the current version, may be kept for good.
		resp, _ := do(t, http.MethodGet, kind.versioned, nil)
		etag := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusOK || etag == "" {
			t.Fatalf("%s: GET %s = %d, ETag %q", kind.name, kind.versioned, resp.StatusCode, etag)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
			t.Errorf("%s: versioned URL Cache-Control = %q, want immutable", kind.name, cc)
		}
		if lm := resp.Header.Get("Last-Modified"); lm != t0.Format(http.TimeFormat) {
			t.Errorf("%s: Last-Modified = %q, want the original's %q", kind.name, lm, t0.Format(http.TimeFormat))
		}

		// Without a version, or with a stale one, browsers must revalidate.
		for _, u := range []string{kind.plain, kind.plain + "?v=stale"} {
			resp, _ := do(t, http.MethodGet, u, nil)
			if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("%s: GET %s Cache-Control = %q, want no-cache", kind.name, u, cc)
			}
			if resp.Header.Get("ETag") != etag {
				t.Errorf("%s: GET %s ETag %q, want %q", kind.name, u, resp.Header.Get("ETag"), etag)
			}
		}

		// Revalidation is a 304 with no body.
		resp, body := do(t, http.MethodGet, kind.plain, http.Header{"If-None-Match": {etag}})
		if resp.StatusCode != http.StatusNotModified || body != "" {
			t.Errorf("%s: If-None-Match = %d with %d bytes, want 304", kind.name, resp.StatusCode, len(body))
		}
		resp, _ = do(t, http.MethodGet, kind.plain, http.Header{"If-Modified-Since": {t0.Format(http.TimeFormat)}})
		if resp.StatusCode != http.StatusNotModified {
			t.Errorf("%s: If-Modified-Since = %d, want 304", kind.name, resp.StatusCode)
		}
	}

	// Editing the original changes its version, so the API hands out new
	// URLs and old ETags no longer match.
	oldETag := `"` + strings.SplitN(before.Path, "?v=", 2)[1] + `"`
	writeSolidPNG(t, orig, 800, 600, blue)
	t1 := t0.Add(time.Hour)
	if err := os.Chtimes(orig, t1, t1); err != nil {
		t.Fatal(err)
	}
	after := item()
	if after.Path == before.Path || after.Thumbnail == before.Thumbnail {
		t.Errorf("URLs did not change after editing the original: %s, %s", after.Path, after.Thumbnail)
	}
	for _, u := range []string{"/gallery/photo.png", "/thumbnails/photo.png"} {
		resp, _ := do(t, http.MethodGet, u, http.Header{"If-None-Match": {oldETag}})
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s with the old ETag = %d, want 200", u, resp.StatusCode)
		}
	}
	if _, c := thumbColour(t, after.Thumbnail); !near(c, blue) {
		t.Errorf("thumbnail at the new URL is %v, want blue", c)
	}

	// Placeholders and not-found images must not be kept.
	if err := os.WriteFile(filepath.Join(root, "gallery", "notes.txt"), []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"/thumbnails/notes.txt", "/thumbnails/missing.png"} {
		resp, _ := do(t, http.MethodGet, u+"?v=x", nil)
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" || resp.Header.Get("ETag") != "" {
			t.Errorf("GET %s: Cache-Control %q, ETag %q; want no-cache and no ETag", u, cc, resp.Header.Get("ETag"))
		}
	}

	// Embedded static files revalidate by a hash of their contents.
	for _, u := range []string{"/", "/index.js", "/styles.css"} {
		resp, _ := do(t, http.MethodGet, u, nil)
		etag := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusOK || etag == "" || resp.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("GET %s = %d, ETag %q, Cache-Control %q", u, resp.StatusCode, etag, resp.Header.Get("Cache-Control"))
			continue
		}
		resp, _ = do(t, http.MethodGet, u, http.Header{"If-None-Match": {etag}})
		if resp.StatusCode != http.StatusNotModified {
			t.Errorf("GET %s with its ETag = %d, want 304", u, resp.StatusCode)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	root := setupGallery(t)
	g := filepath.Join(root, "gallery")
	files := map[string]string{
		"evil.js":   "window.evil = 1",
		"evil.mjs":  "window.evil = 1",
		"evil.css":  "body { background: red }",
		"evil.html": "<script>window.evil = 1</script>",
		"evil.svg":  `<svg xmlns="http://www.w3.org/2000/svg"><script>window.evil = 1</script></svg>`,
		"doc.pdf":   "%PDF-1.4",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(g, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	check := func(target, wantCSP, wantType string) {
		t.Helper()
		resp, _ := do(t, http.MethodGet, target, nil)
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options = %q, want nosniff", target, got)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != wantCSP {
			t.Errorf("GET %s: Content-Security-Policy = %q, want %q", target, got, wantCSP)
		}
		if wantType != "" && !strings.HasPrefix(resp.Header.Get("Content-Type"), wantType) {
			t.Errorf("GET %s: Content-Type = %q, want %s", target, resp.Header.Get("Content-Type"), wantType)
		}
	}

	// The app itself.
	for _, target := range []string{"/", "/index.js", "/styles.css", "/favicon.svg", "/api/", "/thumbnails/sub/a.png", "/nope.html", "/api/missing"} {
		check(target, appCSP, "")
	}
	check("/favicon.svg", appCSP, "image/svg+xml")

	// Gallery files are sandboxed, scripts and styles are plain text, and
	// PDFs have no policy so the browser's viewer works.
	check("/gallery/sub/a.png", "sandbox", "image/png")
	check("/gallery/evil.html", "sandbox", "text/html")
	check("/gallery/evil.svg", "sandbox", "image/svg+xml")
	check("/gallery/evil.js", "sandbox", "text/plain")
	check("/gallery/evil.mjs", "sandbox", "text/plain")
	check("/gallery/evil.css", "sandbox", "text/plain")
	check("/gallery/doc.pdf", "", "application/pdf")
}
