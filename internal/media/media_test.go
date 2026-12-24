package media

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveContained(t *testing.T) {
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
}

// Items must not share a file, and plain IDs keep the names they always had.
func TestItemFilenames(t *testing.T) {
	const folder = "https://a.test/galleries/2026/pictures-of-a-long-walk-along-the-coast/"
	const cut = "https_a.test_galleries_2026_pictures-of-a-long-walk-along-the-co-"
	seen := map[string]string{}
	for _, c := range []struct{ id, want string }{
		{"1871234567890_2", "1871234567890_2"},
		{"dQw4w9WgXcQ", "dQw4w9WgXcQ"},
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{strings.Repeat("a", 65), strings.Repeat("a", 64) + "-"},
		{folder + "one.jpg", cut},
		{folder + "two.jpg", cut},
		{folder + "two.jpg_2", cut},
		{"https://a.test/x?id=1", "https_a.test_x_id_1-"}, // short enough, but alike
		{"https://a.test/x/id/1", "https_a.test_x_id_1-"},
		{"_dQw4w9WgXc", "dQw4w9WgXc-"},
		{"-dQw4w9WgXc", "dQw4w9WgXc-"},
		{"日本", "media-"},
		{"中国", "media-"},
	} {
		for _, rel := range []string{
			StagedRelPath("demo", "generic", c.id, "jpg"), ThumbRelPath("demo", "generic", c.id, "jpg"),
			LibraryRelPath("demo", "generic", "image", "", c.id, "title", "jpg"),
		} {
			if other, taken := seen[rel]; taken {
				t.Errorf("%s and %s share the file %s", c.id, other, rel)
			}
			seen[rel] = c.id
		}
		name := strings.TrimSuffix(filepath.Base(StagedRelPath("demo", "generic", c.id, "jpg")), ".jpg")
		if name != c.want && (c.want == c.id || !strings.HasPrefix(name, c.want) || len(name) > 64+13) {
			t.Errorf("the file of %s is called %s, want %s", c.id, name, c.want)
		}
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
