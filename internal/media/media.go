// Package media manages local file layout, safe path resolution, probing,
// and video thumbnail generation under MEDIA_DIR.
package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// ProbeResult carries basic dimensions, duration, size, and MIME metadata.
type ProbeResult struct {
	Width           int
	Height          int
	DurationSeconds float64
	FileSize        int64
	MimeType        string
}

// EnsureLayout creates the standard media subdirectories under mediaDir.
func EnsureLayout(mediaDir string) error {
	for _, sub := range []string{"staging", "library", "thumbs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(mediaDir, sub), 0o755); err != nil {
			return fmt.Errorf("create media subdir %s: %w", sub, err)
		}
	}
	return nil
}

// ClearTemp removes the work folders that a killed sift left in mediaDir. The
// caller must be the only one using mediaDir.
func ClearTemp(mediaDir string) error {
	tmp := filepath.Join(mediaDir, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "sift-") {
			errs = append(errs, os.RemoveAll(filepath.Join(tmp, entry.Name())))
		}
	}
	return errors.Join(errs...)
}

// ResolveContained resolves a relative path inside mediaDir and rejects any
// path traversal escaping mediaDir.
func ResolveContained(mediaDir, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("empty relative path")
	}
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(cleanRel) || cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes media root", rel)
	}
	absRoot, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", fmt.Errorf("resolve media root: %w", err)
	}
	joined := filepath.Join(absRoot, cleanRel)
	checkRel, err := filepath.Rel(absRoot, joined)
	if err != nil || checkRel == ".." || strings.HasPrefix(checkRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes media root", rel)
	}
	return joined, nil
}

// SafeFilename strips unsafe characters and caps filename length.
func SafeFilename(name string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range strings.TrimSpace(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.':
			b.WriteRune(r)
			prevUnderscore = false
		default:
			if b.Len() > 0 && !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "._-")
	if out == "" {
		return "media"
	}
	return out
}

// itemFilename returns the file name for an item's ID. IDs that SafeFilename
// makes alike, such as addresses that share their first 64 characters, stay
// apart by a hash of the whole ID.
func itemFilename(id string) string {
	name := SafeFilename(id)
	if name == id {
		return name
	}
	sum := sha256.Sum256([]byte(id))
	return name + "-" + hex.EncodeToString(sum[:6])
}

// LibraryRelPath builds a clean, readable relative path under library/.
func LibraryRelPath(creatorSlug, platform, mediaType, publishedAt, sourceItemID, title, ext string) string {
	ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	if ext == "" {
		if mediaType == "image" {
			ext = "jpg"
		} else {
			ext = "mp4"
		}
	}
	datePrefix := "undated"
	if len(publishedAt) >= 10 {
		datePrefix = publishedAt[:10]
	}
	base := fmt.Sprintf("%s_%s_%s.%s", SafeFilename(datePrefix), itemFilename(sourceItemID), SafeFilename(title), ext)
	return filepath.ToSlash(filepath.Join("library", SafeFilename(creatorSlug), SafeFilename(platform), SafeFilename(mediaType), base))
}

// StagedRelPath builds a relative path under staging/.
func StagedRelPath(creatorSlug, platform, sourceItemID, ext string) string {
	ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	if ext == "" {
		ext = "bin"
	}
	return filepath.ToSlash(filepath.Join("staging", SafeFilename(creatorSlug), SafeFilename(platform), itemFilename(sourceItemID)+"."+ext))
}

// ThumbRelPath builds a relative path under thumbs/.
func ThumbRelPath(creatorSlug, platform, sourceItemID, ext string) string {
	ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	if ext == "" {
		ext = "jpg"
	}
	return filepath.ToSlash(filepath.Join("thumbs", SafeFilename(creatorSlug), SafeFilename(platform), itemFilename(sourceItemID)+"."+ext))
}

// MoveFile moves src to dst, creating parent directories and falling back to
// copy+rename across filesystems.
func MoveFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(dst), err)
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Cross-device fallback: write temp in target dir then rename.
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open src %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".sift-move-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", filepath.Dir(dst), err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return fmt.Errorf("copy %s -> %s: %w", src, dst, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, dst, err)
	}
	_ = os.Remove(src)
	return nil
}

// RemoveRel removes a file under mediaDir if rel is non-empty and exists.
func RemoveRel(mediaDir, rel string) error {
	if strings.TrimSpace(rel) == "" {
		return nil
	}
	full, err := ResolveContained(mediaDir, rel)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Probe inspects a local image or video file for size, MIME type, dimensions,
// and duration. Standard Go-decodable images avoid spawning ffprobe.
func Probe(ctx context.Context, ffprobeBin, absPath string) ProbeResult {
	var res ProbeResult
	if st, err := os.Stat(absPath); err == nil {
		res.FileSize = st.Size()
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	res.MimeType = mimeForExt(ext)

	if isImageExt(ext) {
		if f, err := os.Open(absPath); err == nil {
			cfg, _, decErr := image.DecodeConfig(f)
			_ = f.Close()
			if decErr == nil && cfg.Width > 0 && cfg.Height > 0 {
				res.Width = cfg.Width
				res.Height = cfg.Height
				return res
			}
		}
	}

	if strings.TrimSpace(ffprobeBin) == "" {
		return res
	}
	if _, err := exec.LookPath(ffprobeBin); err != nil {
		return res
	}

	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height:format=duration",
		"-of", "json",
		absPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return res
	}

	var parsed struct {
		Streams []struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return res
	}
	if len(parsed.Streams) > 0 {
		res.Width = parsed.Streams[0].Width
		res.Height = parsed.Streams[0].Height
	}
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 {
		res.DurationSeconds = d
	}
	return res
}

// MakeVideoThumb extracts a JPEG poster frame from videoPath to thumbPath using ffmpeg.
// The path can also be a URL. inputArgs are ffmpeg options for reading it.
func MakeVideoThumb(ctx context.Context, ffmpegBin, videoPath, thumbPath string, inputArgs ...string) error {
	if strings.TrimSpace(ffmpegBin) == "" {
		return errors.New("ffmpeg binary not configured")
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		return fmt.Errorf("ffmpeg unavailable: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(thumbPath), 0o755); err != nil {
		return fmt.Errorf("mkdir thumb dir: %w", err)
	}
	frame := func(start string) *exec.Cmd {
		args := append([]string{"-y", "-v", "error", "-ss", start}, inputArgs...)
		return exec.CommandContext(ctx, ffmpegBin, append(args, "-i", videoPath, "-frames:v", "1", "-vf", "scale=480:-2", thumbPath)...)
	}
	_ = os.Remove(thumbPath) // or it could pass for the new one
	var errs []error
	for _, start := range []string{"1", "0"} { // a clip shorter than 1 second has no frame there
		out, err := frame(start).CombinedOutput()
		if err == nil {
			// ffmpeg also succeeds if it found no frame to write.
			if _, err = os.Stat(thumbPath); err == nil {
				return nil
			}
		}
		errs = append(errs, fmt.Errorf("at %s s: %w (%s)", start, err, strings.TrimSpace(string(out))))
	}
	_ = os.Remove(thumbPath)
	return fmt.Errorf("ffmpeg thumb: %w", errors.Join(errs...))
}

// IsSupportedImageExt reports whether ext is an image format supported by the viewer.
func IsSupportedImageExt(ext string) bool {
	return isImageExt(strings.ToLower(ext))
}

// IsSupportedVideoExt reports whether ext is a video format supported by the viewer.
func IsSupportedVideoExt(ext string) bool {
	switch strings.ToLower(strings.TrimPrefix(ext, ".")) {
	case "mp4", "webm", "mov", "mkv", "m4v", "avi":
		return true
	default:
		return false
	}
}

func isImageExt(ext string) bool {
	switch strings.TrimPrefix(ext, ".") {
	case "png", "jpg", "jpeg", "bmp", "webp", "gif":
		return true
	default:
		return false
	}
}

// MimeType returns the media type of a file, by its extension.
func MimeType(path string) string {
	return mimeForExt(strings.ToLower(filepath.Ext(path)))
}

func mimeForExt(ext string) string {
	switch strings.TrimPrefix(ext, ".") {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "mkv":
		return "video/x-matroska"
	case "avi":
		return "video/x-msvideo"
	default:
		if m := mime.TypeByExtension("." + strings.TrimPrefix(ext, ".")); m != "" {
			return m
		}
		return "application/octet-stream"
	}
}
