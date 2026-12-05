package ingest

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

func TestNormalizeAndBuildPullTargets(t *testing.T) {
	cases := []struct {
		name     string
		platform string
		input    string
		want     string
	}{
		{"yt handle", store.PlatformYouTube, "@example", "https://www.youtube.com/@example"},
		{"yt short link", store.PlatformYouTube, "https://youtu.be/dQw4w9WgXcQ?si=trackme", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		{"yt shorts tracking", store.PlatformYouTube, "https://youtube.com/shorts/xyz999?feature=share", "https://www.youtube.com/shorts/xyz999"},
		{"twitter handle", store.PlatformTwitter, "@artist", "https://x.com/artist"},
		{"twitter domain", store.PlatformTwitter, "https://twitter.com/artist/status/42?s=20&t=abc", "https://x.com/artist/status/42"},
		{"instagram handle", store.PlatformInstagram, "@photo", "https://www.instagram.com/photo/"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeSourceInput(tc.platform, tc.input)
			if got != tc.want {
				t.Errorf("NormalizeSourceInput(%q, %q) = %q, want %q", tc.platform, tc.input, got, tc.want)
			}
		})
	}

	// YouTube videos-only vs shorts-only vs both.
	baseSrc := store.Source{
		Platform: store.PlatformYouTube,
		InputURL: "https://www.youtube.com/@example/videos",
	}

	baseSrc.IncludeVideos, baseSrc.IncludeShorts = true, false
	targets := BuildPullTargets(baseSrc)
	if len(targets) != 1 || targets[0].URL != "https://www.youtube.com/@example/videos" || targets[0].MediaTypeHint != store.MediaVideo {
		t.Fatalf("videos-only targets = %+v", targets)
	}

	baseSrc.IncludeVideos, baseSrc.IncludeShorts = false, true
	targets = BuildPullTargets(baseSrc)
	if len(targets) != 1 || targets[0].URL != "https://www.youtube.com/@example/shorts" || targets[0].MediaTypeHint != store.MediaShort {
		t.Fatalf("shorts-only targets = %+v", targets)
	}

	baseSrc.IncludeVideos, baseSrc.IncludeShorts = true, true
	targets = BuildPullTargets(baseSrc)
	if len(targets) != 2 {
		t.Fatalf("both targets len = %d, want 2 (%+v)", len(targets), targets)
	}
}

func makePNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 100, G: 180, B: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestHybridPullApproveRejectEndToEnd(t *testing.T) {
	ctx := t.Context()

	tmp := t.TempDir()
	mediaDir := filepath.Join(tmp, "media")
	if err := media.EnsureLayout(mediaDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(tmp, "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	pngData := makePNGBytes(t, 64, 36)
	var thumbHits atomic.Int32
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short1.png" {
			thumbHits.Add(1)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngData)
	}))
	defer assetSrv.Close()

	// Stub yt-dlp supporting both --flat-playlist --dump-json and download (-o dir/%(id)s.%(ext)s).
	ytdlpStub := filepath.Join(tmp, "fake-yt-dlp.sh")
	ytdlpScript := fmt.Sprintf(`#!/bin/sh
set -eu
out_tpl=""
flat=0
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --flat-playlist) flat=1; shift ;;
    -o) out_tpl="$2"; shift 2 ;;
    *) url="$1"; shift ;;
  esac
done
if [ "$flat" = "1" ]; then
  case "$url" in
    */videos)
      printf '{"id":"vid1","title":"Full Video One","webpage_url":"https://www.youtube.com/watch?v=vid1","upload_date":"20261101","duration":120,"thumbnail":"%s/vid1.png"}\n'
      ;;
    */shorts)
      printf '{"id":"short1","title":"Short Clip One","webpage_url":"https://www.youtube.com/shorts/short1","upload_date":"20261102","duration":25,"thumbnail":"%s/short1.png"}\n'
      ;;
  esac
  exit 0
fi
dir=$(dirname "$out_tpl")
printf 'fake-mp4-bytes' > "$dir/vid1.mp4"
`, assetSrv.URL, assetSrv.URL)
	if err := os.WriteFile(ytdlpStub, []byte(ytdlpScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Stub gallery-dl emitting one image and one video from Twitter/X.
	gdlStub := filepath.Join(tmp, "fake-gallery-dl.sh")
	gdlScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '[[3, "%s/tw_img.png", {"tweet_id": "555", "num": 1, "extension": "png", "content": "Twitter sketch", "author": {"name": "demo"}, "date": "2026-11-03 10:00:00"}], [3, "%s/tw_vid.mp4", {"tweet_id": "556", "num": 1, "extension": "mp4", "type": "video", "content": "Twitter clip", "author": {"name": "demo"}, "thumbnail": "%s/tw_vid.png", "date": "2026-11-03 11:00:00"}]]\n'
`, assetSrv.URL, assetSrv.URL, assetSrv.URL)
	if err := os.WriteFile(gdlStub, []byte(gdlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		MediaDir:       mediaDir,
		Workers:        2,
		MaxVideoHeight: 1080,
		YTDLPBin:       ytdlpStub,
		GalleryDLBin:   gdlStub,
		FFmpegBin:      "",
		FFprobeBin:     "",
	}

	var catalogNotifications atomic.Int32
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger, func() { catalogNotifications.Add(1) })
	mgr.Start(ctx)
	defer mgr.Stop()

	creator, err := st.CreateCreator(ctx, "Demo Creator", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ytSrc, err := st.CreateSource(ctx, store.Source{
		CreatorID:     creator.ID,
		Platform:      store.PlatformYouTube,
		Label:         "@demo",
		InputURL:      "https://www.youtube.com/@demo",
		IncludeVideos: true,
		IncludeShorts: true,
		StageVideos:   false, // hybrid default
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	twSrc, err := st.CreateSource(ctx, store.Source{
		CreatorID:     creator.ID,
		Platform:      store.PlatformTwitter,
		Label:         "@demo",
		InputURL:      "https://x.com/demo",
		IncludeVideos: true,
		IncludeImages: true,
		StageVideos:   false,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.EnqueuePullSource(ctx, ytSrc.ID); err != nil {
		t.Fatalf("EnqueuePullSource yt: %v", err)
	}
	if _, err := mgr.EnqueuePullSource(ctx, twSrc.ID); err != nil {
		t.Fatalf("EnqueuePullSource tw: %v", err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		done := 0
		for _, j := range jobs {
			if j.Status == store.JobCompleted {
				done++
			}
		}
		return done == 2
	})

	pending, total, err := st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || total != 4 {
		t.Fatalf("pending items = %d (err=%v), want 4", total, err)
	}

	bySourceID := make(map[string]store.Item)
	for _, it := range pending {
		bySourceID[it.SourceItemID] = it
	}

	// Verify hybrid behavior:
	// - YouTube video & short: staged_path empty, thumb_path populated.
	// - Twitter image: staged_path populated immediately!
	if bySourceID["vid1"].StagedPath != "" || bySourceID["vid1"].ThumbPath == "" {
		t.Errorf("vid1 hybrid state wrong: staged=%q thumb=%q", bySourceID["vid1"].StagedPath, bySourceID["vid1"].ThumbPath)
	}
	if bySourceID["short1"].MediaType != store.MediaShort || bySourceID["short1"].StagedPath != "" {
		t.Errorf("short1 state wrong: type=%q staged=%q", bySourceID["short1"].MediaType, bySourceID["short1"].StagedPath)
	}
	if bySourceID["555_1"].MediaType != store.MediaImage || bySourceID["555_1"].StagedPath == "" {
		t.Errorf("twitter image must be staged on pull: type=%q staged=%q", bySourceID["555_1"].MediaType, bySourceID["555_1"].StagedPath)
	}
	if bySourceID["555_1"].Width != 64 || bySourceID["555_1"].Height != 36 {
		t.Errorf("twitter image dims = %dx%d, want 64x36", bySourceID["555_1"].Width, bySourceID["555_1"].Height)
	}

	// 1) Approve staged Twitter image -> moves synchronously to library immediately.
	approvedImg, err := mgr.ApproveItem(ctx, bySourceID["555_1"].ID, nil, false)
	if err != nil {
		t.Fatalf("ApproveItem image: %v", err)
	}
	if approvedImg.Status != store.StatusApproved || approvedImg.LibraryPath == "" {
		t.Fatalf("staged image should approve synchronously: status=%q lib=%q", approvedImg.Status, approvedImg.LibraryPath)
	}
	if libAbs, err := media.ResolveContained(mediaDir, approvedImg.LibraryPath); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(libAbs); err != nil {
		t.Fatalf("approved image missing on disk: %v", err)
	}

	// 2) Reject YouTube Short -> deletes thumb, records tombstone, next pull skips without touching server.
	shortThumbAbs, _ := media.ResolveContained(mediaDir, bySourceID["short1"].ThumbPath)
	hitsBeforeRePull := thumbHits.Load()
	if err := mgr.RejectItem(ctx, bySourceID["short1"].ID); err != nil {
		t.Fatalf("RejectItem: %v", err)
	}
	if _, err := os.Stat(shortThumbAbs); !os.IsNotExist(err) {
		t.Errorf("rejected short thumbnail should have been deleted")
	}

	// Re-pull YouTube source -> rejected short must NOT be re-queued or re-fetched.
	if _, err := mgr.EnqueuePullSource(ctx, ytSrc.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		done := 0
		for _, j := range jobs {
			if j.Kind == store.JobKindPull && j.Status == store.JobCompleted {
				done++
			}
		}
		return done == 3
	})
	if thumbHits.Load() != hitsBeforeRePull {
		t.Errorf("rejected short thumbnail was fetched again (%d -> %d)", hitsBeforeRePull, thumbHits.Load())
	}

	// 3) Approve hybrid YouTube video -> runs deferred download worker and approves.
	dlItem, err := mgr.ApproveItem(ctx, bySourceID["vid1"].ID, nil, false)
	if err != nil {
		t.Fatalf("ApproveItem vid1: %v", err)
	}
	if dlItem.Status != store.StatusDownloading && dlItem.Status != store.StatusApproved {
		t.Fatalf("vid1 status = %q, want downloading or approved", dlItem.Status)
	}
	waitUntil(t, 5*time.Second, func() bool {
		it, err := st.GetItem(ctx, bySourceID["vid1"].ID)
		return err == nil && it.Status == store.StatusApproved
	})
	vidApproved, err := st.GetItem(ctx, bySourceID["vid1"].ID)
	if err != nil || vidApproved.LibraryPath == "" {
		t.Fatalf("approved video missing library path: %+v err=%v", vidApproved, err)
	}
	if catalogNotifications.Load() < 2 {
		t.Errorf("expected >= 2 catalog change notifications, got %d", catalogNotifications.Load())
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}
