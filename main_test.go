package main

import (
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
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
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	// Set the raw path directly so the request line is sent exactly as
	// written, without Go normalising "..", "%2F" and friends.
	req.RequestURI = target
	req.URL.Opaque = target

	resp, err := newApp().Test(req, -1)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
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
		status, body := get(t, target)
		if strings.Contains(body, secretMarker) {
			t.Errorf("GET %s leaked secret.txt contents (status %d)", target, status)
		}
		if strings.Contains(body, "secret.txt") || strings.Contains(body, "secret.png") {
			t.Errorf("GET %s listed files outside the gallery (status %d): %s", target, status, body)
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
	}
	waitForThumbnailWrites(t)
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

	// A harmless ".." that stays inside the gallery still resolves.
	status, body = get(t, "/gallery/sub%2F..%2Fsub%2Fa.png")
	if status != http.StatusOK || !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("GET /gallery/sub/../sub/a.png = %d, body is not the PNG", status)
	}

	status, body = get(t, "/thumbnails/sub/a.png")
	if status != http.StatusOK || !strings.HasPrefix(body, "\xff\xd8") {
		t.Errorf("GET /thumbnails/sub/a.png = %d, body is not a JPEG", status)
	}
	waitForThumbnailWrites(t)
	if info, err := os.Stat(filepath.Join(THUMBNAILS_PATH, "sub", "a.png")); err != nil || info.Size() == 0 {
		t.Errorf("thumbnail was not cached inside the thumbnails dir: %v", err)
	}
}

// waitForThumbnailWrites waits for the goroutines that write generated
// thumbnails to disk, so they don't race with the temp dir being removed.
// They hold no lock we can wait on, so poll until no empty files remain.
func waitForThumbnailWrites(t *testing.T) {
	t.Helper()
	for i := 0; i < 100; i++ {
		empty := false
		_ = filepath.Walk(filepath.Dir(GALLERY_PATH), func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.Size() == 0 {
				empty = true
			}
			return nil
		})
		if !empty {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
