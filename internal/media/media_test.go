package media

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveContainedAndMapSpatialPath(t *testing.T) {
	root := t.TempDir()

	good, err := ResolveContained(root, "library/alice/youtube/video/clip.mp4")
	if err != nil {
		t.Fatalf("ResolveContained valid path: %v", err)
	}
	want := filepath.Join(root, "library", "alice", "youtube", "video", "clip.mp4")
	if good != want {
		t.Errorf("got %q, want %q", good, want)
	}

	for _, bad := range []string{"", ".", "..", "../secret.txt", "/etc/passwd", "library/../../etc/passwd"} {
		if _, err := ResolveContained(root, bad); err == nil {
			t.Errorf("ResolveContained(%q) should have failed", bad)
		}
	}

	mapped, err := MapSpatialPath(root, "/mnt/share/sift/", "library/alice/youtube/video/clip.mp4")
	if err != nil {
		t.Fatalf("MapSpatialPath: %v", err)
	}
	if mapped != "/mnt/share/sift/library/alice/youtube/video/clip.mp4" {
		t.Errorf("mapped = %q", mapped)
	}
}

func TestMoveAndProbePNG(t *testing.T) {
	root := t.TempDir()
	if err := EnsureLayout(root); err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	src := filepath.Join(root, "tmp", "sample.png")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	dst := filepath.Join(root, "library", "alice", "twitter", "image", "sample.png")
	if err := MoveFile(src, dst); err != nil {
		t.Fatalf("MoveFile: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source file still exists after move")
	}

	res := Probe(context.Background(), "", dst)
	if res.Width != 320 || res.Height != 180 {
		t.Errorf("Probe dims = %dx%d, want 320x180", res.Width, res.Height)
	}
	if res.MimeType != "image/png" {
		t.Errorf("MimeType = %q, want image/png", res.MimeType)
	}
	if res.FileSize == 0 {
		t.Errorf("FileSize = 0, want > 0")
	}
}
