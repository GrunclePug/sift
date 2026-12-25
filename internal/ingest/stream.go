package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// StreamInput is an address a player can read, with the headers its server
// expects.
type StreamInput struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"http_headers"`
}

// Stream is where a video plays from. Audio is nil when Video carries it.
type Stream struct {
	Video StreamInput
	Audio *StreamInput
}

// ResolveStream finds where an item's video plays from: its local file, or its
// site while it waits for approval and has not been downloaded.
func (m *Manager) ResolveStream(ctx context.Context, itemID int64) (Stream, error) {
	item, err := m.store.GetItem(ctx, itemID)
	if err != nil {
		return Stream{}, err
	}
	if path := m.LocalFile(item); path != "" {
		return Stream{Video: StreamInput{URL: path}}, nil
	}
	if item.MediaType == store.MediaImage {
		return Stream{}, errors.New("item is not a video")
	}
	if isAnimation(item) {
		return Stream{}, errors.New("an animation only plays once it is downloaded")
	}
	src := m.itemSource(ctx, item)
	if isDirectVideoURL(item.RemoteMediaURL, item.SourceURL) {
		direct := StreamInput{URL: item.RemoteMediaURL, Headers: map[string]string{"Referer": referrer(item.RemoteMediaURL, item, src)}}
		if m.playable(ctx, direct) {
			return Stream{Video: direct}, nil
		}
		if direct.URL = m.freshMediaURL(ctx, src, item); isDirectVideoURL(direct.URL, "") {
			return Stream{Video: direct}, nil
		}
	}
	video, ok, err := m.videoToOpen(ctx, src, item)
	if err != nil {
		return Stream{}, err
	}
	if !ok {
		return Stream{}, errLinkExpired
	}
	stream, err := resolveStreamYTDLP(ctx, m.cfg, src, video)
	if err != nil && isStreamURL(video.page) {
		// The new link can be a page with several videos, see pageLink.
		if link := strings.TrimPrefix(m.freshMediaURL(ctx, src, item), "ytdl:"); isStreamURL(link) {
			video.page = link
			return resolveStreamYTDLP(ctx, m.cfg, src, video)
		}
	}
	return stream, err
}

// playable reports whether in's server still serves it.
func (m *Manager) playable(ctx context.Context, in StreamInput) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Range", "bytes=0-0")
	for name, value := range in.Headers {
		req.Header.Set(name, value)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent
}

// LocalFile returns the path of an item's media file, or "" if there is none.
func (m *Manager) LocalFile(item store.Item) string {
	return m.existingFile(item.LibraryPath, item.StagedPath)
}

// FileMissing reports whether an item of the library has lost its file.
func (m *Manager) FileMissing(item store.Item) bool {
	return item.Status == store.StatusApproved && m.LocalFile(item) == ""
}

// ThumbFile returns the path of an item's thumbnail, or "" if there is none.
func (m *Manager) ThumbFile(item store.Item) string {
	return m.existingFile(item.ThumbPath)
}

func (m *Manager) existingFile(rels ...string) string {
	for _, rel := range rels {
		path, err := media.ResolveContained(m.cfg.MediaDir, rel)
		if err != nil {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

func resolveStreamYTDLP(ctx context.Context, cfg config.Config, src store.Source, video pageVideo) (Stream, error) {
	args := []string{"--dump-json", "--no-warnings", "-f", streamFormat(effectiveMaxHeight(cfg.MaxVideoHeight, src.MaxVideoHeight))}
	args = appendCookieArgs(args, cfg, src, true)

	var info struct {
		StreamInput
		Requested []StreamInput `json:"requested_formats"`
	}
	if err := video.open(ctx, cfg, src, func(pick []string) error {
		cmd := exec.CommandContext(ctx, cfg.YTDLPBin, append(slices.Concat(args, pick), "--", video.page)...)
		cmd.WaitDelay = 3 * time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("yt-dlp resolve %s: %w (%s)", video.page, err, truncateText(stderr.String(), 400))
		}
		if err := json.NewDecoder(&stdout).Decode(&info); errors.Is(err, io.EOF) {
			return errNoMedia
		} else if err != nil {
			return fmt.Errorf("parse yt-dlp output for %s: %w", video.page, err)
		}
		return nil
	}); err != nil {
		return Stream{}, linkExpired(err)
	}
	if len(info.Requested) == 2 && info.Requested[0].URL != "" && info.Requested[1].URL != "" {
		return Stream{Video: info.Requested[0], Audio: &info.Requested[1]}, nil
	}
	if info.URL == "" {
		return Stream{}, fmt.Errorf("yt-dlp gave no address to play for %s", video.page)
	}
	return Stream{Video: info.StreamInput}, nil
}

// streamFormat asks yt-dlp for formats a player can seek in: plain files over
// HTTP first, then playlists. DASH fragments come last, since a player cannot
// read them as one address.
func streamFormat(maxHeight int) string {
	limit := ""
	if maxHeight > 0 {
		limit = fmt.Sprintf("[height<=%d]", maxHeight)
	}
	const file, whole = "[protocol^=http][protocol!*=dash]", "[protocol!*=dash]"
	return "bv*" + limit + file + "+ba" + file + "/b" + limit + file +
		"/bv*" + limit + whole + "+ba" + whole + "/b" + limit + whole +
		"/w" + whole + "/b"
}
