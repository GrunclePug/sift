package media

import (
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func drawPatternImage(w, h int, variant int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		fy := float64(y) / float64(h)
		for x := range w {
			fx := float64(x) / float64(w)
			var luma uint8
			switch variant {
			case 0:
				// Rich asymmetric pattern: bright top-left, dark middle stripe, bright bottom-right waves.
				val := 30.0
				if fx < 0.45 && fy < 0.5 {
					val = 230.0 - fx*200.0
				} else if fx >= 0.45 && fx < 0.72 {
					val = 20.0 + fy*190.0
				} else {
					val = 210.0 - fy*160.0 + fx*40.0
				}
				if int(fx*9+fy*4)%2 == 0 {
					val += 25.0
				}
				luma = clampByte(val)
			default:
				// Opposite/different composition for negative match testing.
				val := 220.0*fx*(1.0-fy) + 180.0*fy*(1.0-fx)
				if (int(fx*6)+int(fy*7))%3 == 0 {
					val = 255.0 - val
				}
				luma = clampByte(val)
			}
			img.SetRGBA(x, y, color.RGBA{R: luma, G: luma, B: luma, A: 255})
		}
	}
	return img
}

func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func TestFileSHA256AndImagePerceptualMatch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	origPath := filepath.Join(tmp, "orig.png")
	reencPath := filepath.Join(tmp, "reenc.jpg")
	otherPath := filepath.Join(tmp, "other.png")

	savePNG := func(p string, img image.Image) {
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, img); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}
	saveJPG := func(p string, img image.Image) {
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 65}); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}

	savePNG(origPath, drawPatternImage(360, 240, 0))
	saveJPG(reencPath, drawPatternImage(180, 120, 0))
	savePNG(otherPath, drawPatternImage(360, 240, 1))

	shaOrig1, err := FileSHA256(origPath)
	if err != nil || len(shaOrig1) != 64 {
		t.Fatalf("FileSHA256 orig = %q, err=%v", shaOrig1, err)
	}
	shaOrig2, err := FileSHA256(origPath)
	if err != nil || shaOrig1 != shaOrig2 {
		t.Fatalf("FileSHA256 not deterministic: %q vs %q", shaOrig1, shaOrig2)
	}
	shaReenc, err := FileSHA256(reencPath)
	if err != nil || shaReenc == shaOrig1 {
		t.Fatalf("expected different SHA-256 for resized JPEG")
	}

	hOrig, err := ImagePHash(ctx, "", origPath)
	if err != nil || !strings.HasPrefix(hOrig, "i:") {
		t.Fatalf("ImagePHash orig = %q, err=%v", hOrig, err)
	}
	hReenc, err := ImagePHash(ctx, "", reencPath)
	if err != nil {
		t.Fatalf("ImagePHash reenc: %v", err)
	}
	hOther, err := ImagePHash(ctx, "", otherPath)
	if err != nil {
		t.Fatalf("ImagePHash other: %v", err)
	}

	ok, score, reason := ComparePerceptual(hOrig, 0, hReenc, 0)
	if !ok || score < 88 {
		t.Errorf("expected resized/recompressed image to match: ok=%v score=%d reason=%q (%s vs %s)", ok, score, reason, hOrig, hReenc)
	}

	if okOther, scoreOther, _ := ComparePerceptual(hOrig, 0, hOther, 0); okOther {
		t.Errorf("visually distinct images should not match: score=%d (%s vs %s)", scoreOther, hOrig, hOther)
	}

	// Still image hash must never match a video thumbnail hash even with identical bits.
	hThumb, err := ThumbPHash(ctx, "", origPath)
	if err != nil || !strings.HasPrefix(hThumb, "t:") {
		t.Fatalf("ThumbPHash = %q, err=%v", hThumb, err)
	}
	if okCross, _, _ := ComparePerceptual(hOrig, 0, hThumb, 10); okCross {
		t.Errorf("image hash must never match video/thumb hash")
	}
}

func TestComparePerceptualVideoRules(t *testing.T) {
	vOrig := "v4:1122334455667788,8877665544332211,aabbccddeeff0011,0123456789abcdef"
	// Shifted by 1 frame (simulating a slightly trimmed intro on another platform).
	vShifted := "v4:8877665544332211,aabbccddeeff0011,0123456789abcdef,fedcba9876543210"
	vDistinct := "v4:ffffffffffffffff,0000000000000000,5555555555555555,aaaaaaaaaaaaaaaa"

	if ok, score, _ := ComparePerceptual(vOrig, 20.0, vOrig, 20.5); !ok || score != 100 {
		t.Errorf("identical v4 hashes: ok=%v score=%d, want true/100", ok, score)
	}
	if ok, score, _ := ComparePerceptual(vOrig, 20.0, vShifted, 19.0); !ok || score < 95 {
		t.Errorf("1-frame shifted v4 hashes should match: ok=%v score=%d", ok, score)
	}
	if ok, _, _ := ComparePerceptual(vOrig, 20.0, vOrig, 60.0); ok {
		t.Errorf("videos with wildly different durations must not match")
	}
	if ok, _, _ := ComparePerceptual(vOrig, 20.0, vDistinct, 20.0); ok {
		t.Errorf("distinct v4 hashes must not match")
	}

	// Thumbnail vs 4-frame video hash.
	thumbMatch := "t:aabbccddeeff0010" // 1 bit off frame #3
	if ok, score, _ := ComparePerceptual(thumbMatch, 20.0, vOrig, 20.0); !ok || score < 95 {
		t.Errorf("thumb matching a v4 frame should match: ok=%v score=%d", ok, score)
	}
	thumbMiss := "t:0000000000000000"
	if ok, _, _ := ComparePerceptual(thumbMiss, 20.0, vOrig, 20.0); ok {
		t.Errorf("unrelated thumb should not match v4 hash")
	}

	// Malformed inputs fail cleanly.
	if ok, _, _ := ComparePerceptual("bad", 10, vOrig, 10); ok {
		t.Errorf("malformed hash should not match")
	}

	// Similarity mode catches moderate differences (11-bit image diff, trimmed video) while strict mode skips them.
	imgA := "i:0000000000000000"
	imgSimilar := "i:00000000000007ff" // 11 bits different (outside <=8 duplicate, inside <=14 similar)
	if ok, _, _, _ := ComparePerceptualMode(imgA, 0, imgSimilar, 0, false); ok {
		t.Errorf("strict mode should not match 11-bit diff image")
	}
	if ok, score, kind, _ := ComparePerceptualMode(imgA, 0, imgSimilar, 0, true); !ok || kind != "similar" || score < 80 {
		t.Errorf("similar mode should match 11-bit diff image: ok=%v kind=%q score=%d", ok, kind, score)
	}

	// Trimmed video (4.5s duration gap on 20s clip, identical frames) rejected by strict duplicate mode, matched by similar mode.
	if ok, _, _, _ := ComparePerceptualMode(vOrig, 20.0, vOrig, 15.5, false); ok {
		t.Errorf("strict mode should reject 4.5s duration gap on 20s video")
	}
	if ok, _, kind, _ := ComparePerceptualMode(vOrig, 20.0, vOrig, 15.5, true); !ok || kind != "similar" {
		t.Errorf("similar mode should match trimmed video: ok=%v kind=%q", ok, kind)
	}
}

func TestVideoPHashWithFFmpeg(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	orig := filepath.Join(tmp, "orig.mp4")
	reenc := filepath.Join(tmp, "reenc.mp4")
	other := filepath.Join(tmp, "other.mp4")

	runFFmpeg := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, string(out))
		}
	}

	runFFmpeg("-y", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=15:duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", orig)
	runFFmpeg("-y", "-v", "error", "-i", orig, "-vf", "scale=160:90", "-c:v", "libx264", "-crf", "32", "-pix_fmt", "yuv420p", reenc)
	runFFmpeg("-y", "-v", "error", "-f", "lavfi", "-i", "smptebars=size=320x180:rate=15:duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", other)

	hOrig, err := VideoPHash(ctx, ffmpegPath, orig, 4.0)
	if err != nil || !strings.HasPrefix(hOrig, "v4:") {
		t.Fatalf("VideoPHash orig = %q, err=%v", hOrig, err)
	}
	hReenc, err := VideoPHash(ctx, ffmpegPath, reenc, 4.0)
	if err != nil || !strings.HasPrefix(hReenc, "v4:") {
		t.Fatalf("VideoPHash reenc = %q, err=%v", hReenc, err)
	}
	hOther, err := VideoPHash(ctx, ffmpegPath, other, 4.0)
	if err != nil || !strings.HasPrefix(hOther, "v4:") {
		t.Fatalf("VideoPHash other = %q, err=%v", hOther, err)
	}

	ok, score, reason := ComparePerceptual(hOrig, 4.0, hReenc, 4.0)
	if !ok || score < 88 {
		t.Errorf("re-encoded video should match original: ok=%v score=%d reason=%q (%s vs %s)", ok, score, reason, hOrig, hReenc)
	}
	if okOther, scoreOther, _ := ComparePerceptual(hOrig, 4.0, hOther, 4.0); okOther {
		t.Errorf("distinct video should not match: score=%d (%s vs %s)", scoreOther, hOrig, hOther)
	}
}
