package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	frameGrayBytes = 9 * 8 // 72 bytes per 9x8 grayscale dHash frame
	videoFrameCnt  = 4
)

// FileSHA256 computes the lowercase hex SHA-256 digest of a file on disk.
func FileSHA256(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", fmt.Errorf("open for sha256: %w", err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %s: %w", absPath, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DHashImage computes a 64-bit difference hash (9x8 area-averaged grayscale)
// from an in-memory Go image.
func DHashImage(img image.Image) uint64 {
	b := img.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}

	var gray [72]byte
	for gy := range 8 {
		y0 := b.Min.Y + (gy*h)/8
		y1 := b.Min.Y + ((gy+1)*h)/8
		if y1 <= y0 {
			y1 = min(b.Max.Y, y0+1)
		}
		for gx := range 9 {
			x0 := b.Min.X + (gx*w)/9
			x1 := b.Min.X + ((gx+1)*w)/9
			if x1 <= x0 {
				x1 = min(b.Max.X, x0+1)
			}
			var sum uint64
			var count uint64
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					r, g, bl, _ := img.At(x, y).RGBA()
					// Standard BT.601 luma from 16-bit channels scaled to 0..255.
					luma := (299*uint64(r>>8) + 587*uint64(g>>8) + 114*uint64(bl>>8)) / 1000
					sum += luma
					count++
				}
			}
			if count > 0 {
				gray[gy*9+gx] = byte(sum / count)
			}
		}
	}
	return DHashFromGray9x8(gray[:])
}

// DHashFromGray9x8 computes a 64-bit dHash from 72 raw 9x8 grayscale bytes.
func DHashFromGray9x8(pixels []byte) uint64 {
	if len(pixels) < frameGrayBytes {
		return 0
	}
	var hash uint64
	var bit uint
	for y := range 8 {
		row := y * 9
		for x := range 8 {
			if pixels[row+x] > pixels[row+x+1] {
				hash |= 1 << bit
			}
			bit++
		}
	}
	return hash
}

// ImagePHash returns an encoded perceptual hash ("i:<16-hex>") for an image file.
// Decodes PNG/JPEG/GIF natively in pure Go and falls back to ffmpeg for WebP/other formats.
func ImagePHash(ctx context.Context, ffmpegBin, absPath string) (string, error) {
	h, err := singleImageDHash(ctx, ffmpegBin, absPath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("i:%016x", h), nil
}

// ThumbPHash returns an encoded thumbnail perceptual hash ("t:<16-hex>") for an
// un-staged video thumbnail so hybrid queue items can still match videos.
func ThumbPHash(ctx context.Context, ffmpegBin, absPath string) (string, error) {
	h, err := singleImageDHash(ctx, ffmpegBin, absPath)
	if err != nil {
		return "", err
	}
	if h == 0 {
		return "", nil // a plain picture, such as the black one a video starts with, is like any other
	}
	return fmt.Sprintf("t:%016x", h), nil
}

// VideoPHash extracts 4 area-scaled 9x8 grayscale frames across the video
// (15%, 35%, 55%, 75% of duration) in one fast ffmpeg pass and returns
// "v4:<h0>,<h1>,<h2>,<h3>". Falls back to a single-frame "t:<hex>" if duration
// is unknown or the clip is too short for 4 seeks.
func VideoPHash(ctx context.Context, ffmpegBin, absPath string, durationSeconds float64) (string, error) {
	if strings.TrimSpace(ffmpegBin) == "" {
		return "", errors.New("ffmpeg binary not configured")
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		return "", fmt.Errorf("ffmpeg unavailable: %w", err)
	}

	if durationSeconds > 0.2 {
		fracs := [videoFrameCnt]float64{0.15, 0.35, 0.55, 0.75}
		args := []string{"-v", "error"}
		for _, f := range fracs {
			ts := durationSeconds * f
			args = append(args, "-ss", fmt.Sprintf("%.3f", ts), "-i", absPath)
		}
		args = append(args,
			"-filter_complex",
			"[0:v]trim=end_frame=1,setpts=PTS-STARTPTS,scale=9:8:flags=area,format=gray[v0];"+
				"[1:v]trim=end_frame=1,setpts=PTS-STARTPTS,scale=9:8:flags=area,format=gray[v1];"+
				"[2:v]trim=end_frame=1,setpts=PTS-STARTPTS,scale=9:8:flags=area,format=gray[v2];"+
				"[3:v]trim=end_frame=1,setpts=PTS-STARTPTS,scale=9:8:flags=area,format=gray[v3];"+
				"[v0][v1][v2][v3]concat=n=4:v=1:a=0",
			"-fps_mode", "passthrough",
			"-f", "rawvideo",
			"pipe:1",
		)
		out, err := exec.CommandContext(ctx, ffmpegBin, args...).Output()
		if err == nil && len(out) >= videoFrameCnt*frameGrayBytes {
			var parts [videoFrameCnt]string
			for i := range videoFrameCnt {
				h := DHashFromGray9x8(out[i*frameGrayBytes : (i+1)*frameGrayBytes])
				parts[i] = fmt.Sprintf("%016x", h)
			}
			return "v4:" + strings.Join(parts[:], ","), nil
		}
	}

	// Fallback: single frame from start of video.
	raw, err := ffmpegSingleFrameGray(ctx, ffmpegBin, absPath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("t:%016x", DHashFromGray9x8(raw)), nil
}

// ComputeFingerprint computes (sha256, phash) for a local image or video file.
func ComputeFingerprint(ctx context.Context, ffmpegBin, absPath, mediaType string, durationSeconds float64) (shaHex, phash string, err error) {
	shaHex, err = FileSHA256(absPath)
	if err != nil {
		return "", "", err
	}
	if mediaType == "image" {
		phash, _ = ImagePHash(ctx, ffmpegBin, absPath)
	} else {
		phash, _ = VideoPHash(ctx, ffmpegBin, absPath, durationSeconds)
	}
	return shaHex, phash, nil
}

// ComparePerceptual compares two encoded perceptual hashes and optional durations
// using standard duplicate thresholds. Returns (matched, similarityPercent 0..100, humanReason).
func ComparePerceptual(hashA string, durA float64, hashB string, durB float64) (bool, int, string) {
	ok, score, _, reason := ComparePerceptualMode(hashA, durA, hashB, durB, false)
	return ok, score, reason
}

// ComparePerceptualMode compares two perceptual hashes, returning
// (matched, similarityPercent 0..100, matchKind "duplicate"|"similar", humanReason).
// When includeSimilar is true, looser thresholds also surface visually similar
// images and clips (bursts, crops, slight edits, trimmed versions) labeled "similar".
func ComparePerceptualMode(hashA string, durA float64, hashB string, durB float64, includeSimilar bool) (bool, int, string, string) {
	kindA, valsA := parsePHash(hashA)
	kindB, valsB := parsePHash(hashB)
	if kindA == "" || kindB == "" || len(valsA) == 0 || len(valsB) == 0 {
		return false, 0, "", ""
	}

	// Never cross-match still images against videos.
	if (kindA == "i") != (kindB == "i") {
		return false, 0, "", ""
	}

	// Image vs image.
	if kindA == "i" && kindB == "i" {
		dist := bits.OnesCount64(valsA[0] ^ valsB[0])
		if dist <= 8 {
			score := int(math.Round(float64(64-dist) * 100.0 / 64.0))
			return true, score, "duplicate", fmt.Sprintf("%d%% visual image match", score)
		}
		if includeSimilar && dist <= 14 {
			score := int(math.Round(float64(64-dist) * 100.0 / 64.0))
			return true, score, "similar", fmt.Sprintf("%d%% similar image", score)
		}
		return false, 0, "", ""
	}

	// Video / thumbnail comparison: try strict duplicate thresholds first.
	if matched, score, reason := compareVideoPerceptual(kindA, valsA, durA, kindB, valsB, durB, false); matched {
		return true, score, "duplicate", reason
	}
	if includeSimilar {
		if matched, score, reason := compareVideoPerceptual(kindA, valsA, durA, kindB, valsB, durB, true); matched {
			return true, score, "similar", reason
		}
	}
	return false, 0, "", ""
}

func compareVideoPerceptual(kindA string, valsA []uint64, durA float64, kindB string, valsB []uint64, durB float64, similar bool) (bool, int, string) {
	if durA > 0 && durB > 0 {
		maxDur := max(durA, durB)
		tol := max(2.5, 0.08*maxDur)
		if similar {
			tol = max(6.0, 0.25*maxDur)
		}
		if math.Abs(durA-durB) > tol {
			return false, 0, ""
		}
	}

	// Full 4-frame video vs 4-frame video with ±1 frame shift tolerance.
	if kindA == "v4" && kindB == "v4" && len(valsA) == videoFrameCnt && len(valsB) == videoFrameCnt {
		bestAvg := 65.0
		matched := false
		for _, shift := range []int{0, -1, 1} {
			var sumDist int
			var pairs int
			var closeFrames int
			frameLimit := 10
			avgLimit := 9.0
			if shift != 0 {
				frameLimit = 9
				avgLimit = 8.0
			}
			if similar {
				frameLimit = 15
				avgLimit = 14.0
				if shift != 0 {
					frameLimit = 14
					avgLimit = 13.0
				}
			}
			for i := range videoFrameCnt {
				j := i + shift
				if j < 0 || j >= videoFrameCnt {
					continue
				}
				d := bits.OnesCount64(valsA[i] ^ valsB[j])
				sumDist += d
				pairs++
				if d <= frameLimit {
					closeFrames++
				}
			}
			if pairs > 0 {
				avg := float64(sumDist) / float64(pairs)
				if avg <= avgLimit && closeFrames >= 2 && avg < bestAvg {
					bestAvg = avg
					matched = true
				}
			}
		}
		if matched {
			score := int(math.Round((64.0 - bestAvg) * 100.0 / 64.0))
			if similar {
				return true, score, fmt.Sprintf("%d%% similar video", score)
			}
			return true, score, fmt.Sprintf("%d%% video frame match", score)
		}
		return false, 0, ""
	}

	// Thumbnail vs 4-frame video, or thumbnail vs thumbnail.
	minDist := 65
	for _, a := range valsA {
		for _, b := range valsB {
			if d := bits.OnesCount64(a ^ b); d < minDist {
				minDist = d
			}
		}
	}
	limit := 6
	if similar {
		limit = 10
	}
	if minDist <= limit {
		score := int(math.Round(float64(64-minDist) * 100.0 / 64.0))
		if similar {
			return true, score, fmt.Sprintf("%d%% similar thumbnail", score)
		}
		return true, score, fmt.Sprintf("%d%% thumbnail match", score)
	}
	return false, 0, ""
}

func parsePHash(raw string) (string, []uint64) {
	kind, rest, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || rest == "" {
		return "", nil
	}
	switch kind {
	case "i", "t":
		v, err := strconv.ParseUint(rest, 16, 64)
		if err != nil {
			return "", nil
		}
		return kind, []uint64{v}
	case "v4":
		parts := strings.Split(rest, ",")
		vals := make([]uint64, 0, len(parts))
		for _, p := range parts {
			v, err := strconv.ParseUint(strings.TrimSpace(p), 16, 64)
			if err != nil {
				return "", nil
			}
			vals = append(vals, v)
		}
		return kind, vals
	default:
		return "", nil
	}
}

func singleImageDHash(ctx context.Context, ffmpegBin, absPath string) (uint64, error) {
	if f, err := os.Open(absPath); err == nil {
		img, _, decErr := image.Decode(f)
		_ = f.Close()
		if decErr == nil {
			return DHashImage(img), nil
		}
	}
	raw, err := ffmpegSingleFrameGray(ctx, ffmpegBin, absPath)
	if err != nil {
		return 0, err
	}
	return DHashFromGray9x8(raw), nil
}

func ffmpegSingleFrameGray(ctx context.Context, ffmpegBin, absPath string) ([]byte, error) {
	if strings.TrimSpace(ffmpegBin) == "" {
		return nil, errors.New("ffmpeg binary not configured")
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		return nil, fmt.Errorf("ffmpeg unavailable: %w", err)
	}
	out, err := exec.CommandContext(ctx, ffmpegBin,
		"-v", "error",
		"-i", absPath,
		"-frames:v", "1",
		"-vf", "scale=9:8:flags=area,format=gray",
		"-f", "rawvideo",
		"pipe:1",
	).Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg frame hash: %w", err)
	}
	if len(out) < frameGrayBytes {
		return nil, fmt.Errorf("ffmpeg frame hash: got %d bytes, want %d", len(out), frameGrayBytes)
	}
	return out[:frameGrayBytes], nil
}
