package ingest

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		{"instagram handle with a dot", store.PlatformInstagram, "john.doe", "https://www.instagram.com/john.doe/"},
		{"instagram address", store.PlatformInstagram, "instagram.com/john.doe", "https://www.instagram.com/john.doe"},
		{"instagram itself", store.PlatformInstagram, "instagram.com", "https://www.instagram.com"},
		{"yt handle with a dot", store.PlatformYouTube, "john.doe", "https://www.youtube.com/@john.doe"},
		{"twitter bare handle", store.PlatformTwitter, "artist", "https://x.com/artist"},
		{"other site", store.PlatformGeneric, "clips.example", "https://clips.example"},
		{"other site with parameters", store.PlatformGeneric, "clips.example/?t=new&s=cats&si=1&pp=2&feature=3&utm_source=feed&igsh=x", "https://clips.example?feature=3&pp=2&s=cats&si=1&t=new"},
		{"YouTube on another site", store.PlatformGeneric, "https://www.youtube.com/live/abc?si=x&t=5", "https://www.youtube.com/live/abc"},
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

	// Instagram bare profile expands into direct /posts/ and /reels/ targets.
	igSrc := store.Source{
		Platform:      store.PlatformInstagram,
		InputURL:      "https://www.instagram.com/artist/",
		IncludeVideos: true,
		IncludeShorts: true,
		IncludeImages: true,
	}
	igTargets := BuildPullTargets(igSrc)
	if len(igTargets) != 2 || igTargets[0].URL != "https://www.instagram.com/artist/posts/" || igTargets[1].URL != "https://www.instagram.com/artist/reels/" || igTargets[1].MediaTypeHint != store.MediaShort {
		t.Fatalf("instagram both targets = %+v", igTargets)
	}

	igSrc.IncludeShorts = false
	igTargets = BuildPullTargets(igSrc)
	if len(igTargets) != 1 || igTargets[0].URL != "https://www.instagram.com/artist/posts/" {
		t.Fatalf("instagram posts-only targets = %+v", igTargets)
	}

	igSingle := store.Source{
		Platform:      store.PlatformInstagram,
		InputURL:      "https://www.instagram.com/reel/XYZ999/",
		IncludeShorts: true,
	}
	igTargets = BuildPullTargets(igSingle)
	if len(igTargets) != 1 || igTargets[0].URL != "https://www.instagram.com/reel/XYZ999/" || igTargets[0].MediaTypeHint != store.MediaShort {
		t.Fatalf("instagram single reel targets = %+v", igTargets)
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
		MediaDir:           mediaDir,
		Workers:            2,
		MaxVideoHeight:     1080,
		YTDLPBin:           ytdlpStub,
		GalleryDLBin:       gdlStub,
		FFmpegBin:          "",
		FFprobeBin:         "",
		CookiesFromBrowser: "none",
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger)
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

func TestGalleryDLErrorsAndSnowflakeIDs(t *testing.T) {
	tmp := t.TempDir()

	// 1) gallery-dl DataJob exits 0 with [-1, {"error":"AuthRequired",...}].
	authStub := filepath.Join(tmp, "gdl-auth.sh")
	script := "#!/bin/sh\nprintf '[[-1, {\"error\": \"AuthRequired\", \"message\": \"authenticated cookies needed to access this timeline\"}]]\\n'\nexit 0\n"
	if err := os.WriteFile(authStub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		GalleryDLBin:       authStub,
		CookiesFromBrowser: "none",
	}
	src := store.Source{Platform: store.PlatformTwitter, InputURL: "https://x.com/demo"}
	_, err := DiscoverGalleryDL(t.Context(), cfg, src, PullTarget{URL: "https://x.com/demo/media"})
	if err == nil {
		t.Fatalf("expected error on gallery-dl AuthRequired tuple, got nil")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("AuthRequired")) || !bytes.Contains([]byte(err.Error()), []byte("zen")) {
		t.Errorf("unexpected error message: %v", err)
	}

	// 2) 64-bit Twitter Snowflake tweet_id must not lose precision via float64.
	payload := `[
		[3, "https://pbs.twimg.com/media/abc?format=jpg&name=orig", {
			"tweet_id": 1864123456789012345,
			"num": 1,
			"extension": "jpg",
			"content": "Exact snowflake ID",
			"author": {"name": "artist"}
		}],
		[3, "https://video.twimg.com/tweet_video/clip.mp4", {
			"tweet_id": 1864123456789012347,
			"num": 1,
			"extension": "mp4",
			"type": "animated_gif",
			"content": "Loop clip",
			"author": {"name": "artist"}
		}]
	]`
	entries, errs := parseGalleryDLOutput([]byte(payload), store.PlatformTwitter, "https://x.com/artist/media")
	if len(errs) != 0 || len(entries) != 2 {
		t.Fatalf("entries=%d errs=%v, want 2 entries and 0 errs", len(entries), errs)
	}
	if entries[0].SourceItemID != "1864123456789012345_1" {
		t.Errorf("SourceItemID = %q, want 1864123456789012345_1", entries[0].SourceItemID)
	}
	if entries[0].SourceURL != "https://x.com/artist/status/1864123456789012345" {
		t.Errorf("SourceURL = %q", entries[0].SourceURL)
	}
	if entries[1].MediaType != store.MediaVideo {
		t.Errorf("animated_gif MediaType = %q, want video", entries[1].MediaType)
	}
}

func TestZenProfileCookieResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	zenDir := filepath.Join(home, ".zen")
	realProfile := filepath.Join(zenDir, "abc123.Default (release)")
	emptyProfile := filepath.Join(zenDir, "old999.Default Profile")
	if err := os.MkdirAll(realProfile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyProfile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realProfile, "cookies.sqlite"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	profilesINI := "[Profile0]\nName=Default (release)\nPath=abc123.Default (release)\n\n[InstallABCD]\nDefault=abc123.Default (release)\n\n[Profile1]\nName=Default Profile\nPath=old999.Default Profile\nDefault=1\n" +
		"\n[Profile2]\nName=Work\nPath=1.big\n\n[Profile3]\nName=work\nPath=2.small\n" +
		"\n[Profile4]\nName=Moved\nPath=3.gone\n\n[Profile5]\nName=Moved\nPath=abc123.Default (release)\n\n[Profile6]\nName=Moved\nPath=4.gone\n"
	if err := os.WriteFile(filepath.Join(zenDir, "profiles.ini"), []byte(profilesINI), 0o600); err != nil {
		t.Fatal(err)
	}

	autoRes := ResolveCookies(config.Config{CookiesFromBrowser: "auto"}, store.Source{})
	if autoRes.GalleryArg != "zen:"+realProfile {
		t.Errorf("auto GalleryArg = %q, want %q", autoRes.GalleryArg, "zen:"+realProfile)
	}
	if autoRes.YTDLPArg != "firefox:"+realProfile {
		t.Errorf("auto YTDLPArg = %q, want %q", autoRes.YTDLPArg, "firefox:"+realProfile)
	}

	noneRes := ResolveCookies(config.Config{CookiesFromBrowser: "auto"}, store.Source{CookiesFromBrowser: "none"})
	if noneRes.Active() {
		t.Errorf("per-source none override should disable cookies, got %+v", noneRes)
	}

	// A named profile is never replaced by another one, whose account would be
	// used without a word.
	for spec, want := range map[string]string{
		"zen":                        realProfile,
		"zen:default profile":        emptyProfile,
		"zen:old999.Default Profile": emptyProfile,
		"zen:" + emptyProfile:        emptyProfile,
		"zen:typo":                   filepath.Join(zenDir, "typo"),
		"zen:Work":                   filepath.Join(zenDir, "1.big"),
		"zen:work":                   filepath.Join(zenDir, "2.small"),
		"zen:WORK":                   filepath.Join(zenDir, "WORK"), // could be either
		"zen:moved":                  realProfile,
	} {
		got := ResolveCookies(config.Config{}, store.Source{CookiesFromBrowser: spec})
		if got.GalleryArg != "zen:"+want || got.YTDLPArg != "firefox:"+want {
			t.Errorf("%s = %+v, want the profile in %s", spec, got, want)
		}
	}
	for dir, missing := range map[string]bool{realProfile: false, realProfile + "::Work": false, zenDir: false, emptyProfile: true} {
		if err := ResolveCookies(config.Config{CookiesFromBrowser: "zen:" + dir}, store.Source{}).missingProfile(); (err != nil) != missing {
			t.Errorf("cookies from %s: %v", dir, err)
		}
	}
}

// Zen moved its profiles, and other programs create the old folder too.
func TestZenProfileInBothFolders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	now := time.Now()
	folders := []string{filepath.Join(home, ".zen"), filepath.Join(home, ".config", "zen")}
	for i, root := range folders {
		for _, name := range []string{"main", "work"} {
			dir := filepath.Join(root, name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cookies.sqlite"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ini := "[Profile0]\nName=Main\nPath=main\nDefault=1\n\n[Profile1]\nName=At work\nPath=work\n"
		if err := os.WriteFile(filepath.Join(root, "profiles.ini"), []byte(ini), 0o600); err != nil {
			t.Fatal(err)
		}
		// This one was used last, but the default counts.
		if err := os.Chtimes(filepath.Join(root, "work", "cookies.sqlite"), now, now.Add(time.Duration(i-3)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for _, used := range folders {
		for _, root := range folders {
			changed := now.Add(-2 * time.Hour)
			if root == used {
				changed = now.Add(-time.Hour)
			}
			if err := os.Chtimes(filepath.Join(root, "main", "cookies.sqlite"), changed, changed); err != nil {
				t.Fatal(err)
			}
		}
		for spec, want := range map[string]string{
			"auto":        filepath.Join(used, "main"),
			"zen":         filepath.Join(used, "main"),
			"zen:main":    filepath.Join(used, "main"),
			"zen:Main":    filepath.Join(used, "main"),
			"zen:At work": filepath.Join(folders[1], "work"),
		} {
			if got := ResolveCookies(config.Config{CookiesFromBrowser: spec}, store.Source{}); got.GalleryArg != "zen:"+want {
				t.Errorf("%s = %s, want the profile in %s", spec, got.GalleryArg, want)
			}
		}
	}

	// One folder can have the name for its own and the other as what Zen shows.
	side := filepath.Join(folders[0], "At work")
	if err := os.Mkdir(side, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(side, "cookies.sqlite"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for age, want := range map[time.Duration]string{0: side, time.Hour: filepath.Join(folders[1], "work")} {
		if err := os.Chtimes(filepath.Join(side, "cookies.sqlite"), now, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		got := ResolveCookies(config.Config{CookiesFromBrowser: "zen:At work::Personal"}, store.Source{})
		if got.GalleryArg != "zen:"+want+"::Personal" || got.YTDLPArg != "firefox:"+want+"::Personal" || got.missingProfile() != nil {
			t.Errorf("last used %v ago: %+v, want the profile in %s", age, got, want)
		}
	}

	for _, root := range folders {
		if err := os.Remove(filepath.Join(root, "profiles.ini")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(side); err != nil {
		t.Fatal(err)
	}
	if got := ResolveCookies(config.Config{CookiesFromBrowser: "auto"}, store.Source{}); got.GalleryArg != "zen:"+filepath.Join(folders[1], "work") {
		t.Errorf("without a list of profiles, auto = %s", got.GalleryArg)
	}
}

func makePatternImage(w, h, variant int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		fy := float64(y) / float64(h)
		for x := range w {
			fx := float64(x) / float64(w)
			var v float64
			if variant == 0 {
				if fx < 0.45 && fy < 0.5 {
					v = 230.0 - fx*200.0
				} else if fx >= 0.45 && fx < 0.72 {
					v = 20.0 + fy*190.0
				} else {
					v = 210.0 - fy*160.0 + fx*40.0
				}
			} else {
				v = 220.0*fx*(1.0-fy) + 180.0*fy*(1.0-fx)
				if (int(fx*6)+int(fy*7))%3 == 0 {
					v = 255.0 - v
				}
			}
			b := uint8(max(0.0, min(255.0, v)))
			img.SetRGBA(x, y, color.RGBA{R: b, G: b, B: b, A: 255})
		}
	}
	return img
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, img image.Image, q int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCrossPlatformDeduplicationBackfillAndReplace(t *testing.T) {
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

	lowResJPG := encodeJPEG(t, makePatternImage(180, 120, 0), 70)
	highResPNG := encodePNG(t, makePatternImage(360, 240, 0))
	rejectedOrigPNG := encodePNG(t, makePatternImage(320, 200, 1))
	rejectedCrossJPG := encodeJPEG(t, makePatternImage(160, 100, 1), 75)

	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(lowResJPG)
		case "/higher.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(highResPNG)
		case "/rejected_repost.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(rejectedCrossJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer assetSrv.Close()

	gdlStub := filepath.Join(tmp, "fake-gdl-dedup.sh")
	gdlScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '[[3, "%s/exact.jpg", {"tweet_id": "9001", "num": 1, "extension": "jpg", "content": "Exact byte copy", "author": {"name": "artist"}, "date": "2026-12-01 10:00:00"}], [3, "%s/higher.png", {"tweet_id": "9002", "num": 1, "extension": "png", "content": "Higher res crosspost", "author": {"name": "artist"}, "date": "2026-12-01 10:05:00"}], [3, "%s/rejected_repost.jpg", {"tweet_id": "9003", "num": 1, "extension": "jpg", "content": "Rejected crosspost", "author": {"name": "artist"}, "date": "2026-12-01 10:10:00"}]]\n'
`, assetSrv.URL, assetSrv.URL, assetSrv.URL)
	if err := os.WriteFile(gdlStub, []byte(gdlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		MediaDir:           mediaDir,
		Workers:            2,
		GalleryDLBin:       gdlStub,
		CookiesFromBrowser: "none",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger)
	mgr.Start(ctx)
	defer mgr.Stop()

	cat, err := st.CreateCategory(ctx, "Favorites", "#22c55e")
	if err != nil {
		t.Fatal(err)
	}
	creator, err := st.CreateCreator(ctx, "Artist", "", []int64{cat.ID})
	if err != nil {
		t.Fatal(err)
	}

	// 1) Seed a legacy approved library item with NO fingerprints yet.
	origRel := "library/artist/instagram/image/orig.jpg"
	origAbs, err := media.ResolveContained(mediaDir, origRel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(origAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origAbs, lowResJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	orig, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformInstagram,
		SourceItemID: "ig_orig_1",
		SourceURL:    "https://www.instagram.com/p/orig1/",
		CanonicalURL: "https://www.instagram.com/p/orig1/",
		Title:        "Original Low-Res",
		MediaType:    store.MediaImage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, orig.ID, origRel, origRel, 180, 120, 0, int64(len(lowResJPG)), "image/jpeg", "", "", []int64{cat.ID}, true); err != nil {
		t.Fatal(err)
	}

	// 2) Backfill fingerprints via EnqueueIndexLibrary.
	idxJobID, err := mgr.EnqueueIndexLibrary(ctx)
	if err != nil || idxJobID <= 0 {
		t.Fatalf("EnqueueIndexLibrary = %d, %v", idxJobID, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == idxJobID && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	indexedOrig, err := st.GetItem(ctx, orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if indexedOrig.ContentSHA256 == "" || !strings.HasPrefix(indexedOrig.PHash, "i:") {
		t.Fatalf("backfill did not populate fingerprints: sha=%q phash=%q", indexedOrig.ContentSHA256, indexedOrig.PHash)
	}

	// 3) Seed and reject a distinct image so its hash lives in rejected_sources.
	rejPath := filepath.Join(tmp, "rej_orig.png")
	if err := os.WriteFile(rejPath, rejectedOrigPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	rejSHA, rejPHash, err := media.ComputeFingerprint(ctx, "", rejPath, store.MediaImage, 0)
	if err != nil {
		t.Fatal(err)
	}
	rejPending, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:     creator.ID,
		Platform:      store.PlatformInstagram,
		SourceItemID:  "ig_rej_1",
		SourceURL:     "https://www.instagram.com/p/rej1/",
		CanonicalURL:  "https://www.instagram.com/p/rej1/",
		Title:         "Unwanted Promo",
		MediaType:     store.MediaImage,
		ContentSHA256: rejSHA,
		PHash:         rejPHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.RejectItem(ctx, rejPending.ID); err != nil {
		t.Fatalf("RejectItem: %v", err)
	}

	// 4) Pull Twitter source with exact dup, higher-res perceptual dup, and rejected perceptual dup.
	twSrc, err := st.CreateSource(ctx, store.Source{
		CreatorID:     creator.ID,
		Platform:      store.PlatformTwitter,
		Label:         "@artist",
		InputURL:      "https://x.com/artist",
		IncludeImages: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pullJobID, err := mgr.EnqueuePullSource(ctx, twSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == pullJobID && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})

	// Exact SHA-256 copy (9001_1) must be auto-skipped and tombstoned, leaving only 2 pending items.
	pending, total, err := st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || total != 2 {
		t.Fatalf("pending items = %d (err=%v), want 2 (exact dup auto-skipped)", total, err)
	}
	isRej, _, err := st.IsRejectedOrTracked(ctx, store.PlatformTwitter, "9001_1", "https://x.com/artist/status/9001", "https://x.com/artist/status/9001")
	if err != nil || !isRej {
		t.Fatalf("exact duplicate must be tombstoned in rejected_sources: isRej=%v err=%v", isRej, err)
	}

	byID := make(map[string]store.Item)
	for _, it := range pending {
		byID[it.SourceItemID] = it
	}

	higher, ok := byID["9002_1"]
	if !ok {
		t.Fatalf("higher-res perceptual duplicate 9002_1 not queued")
	}
	if higher.DupOfItemID != orig.ID || higher.DupScore < 88 {
		t.Fatalf("9002_1 duplicate flag wrong: dupOf=%d score=%d", higher.DupOfItemID, higher.DupScore)
	}

	rejMatch, ok := byID["9003_1"]
	if !ok {
		t.Fatalf("rejected perceptual duplicate 9003_1 not queued")
	}
	if rejMatch.DupOfRejectedID == 0 {
		t.Fatalf("9003_1 should be flagged against rejected source")
	}

	// 5) Replace existing low-res library copy with higher-res Twitter copy.
	pairs, _, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{})
	if err != nil {
		t.Fatal(err)
	}
	pair := pairs[slices.IndexFunc(pairs, func(p store.DuplicatePair) bool { return p.RightItemID == higher.ID })]
	if _, err := mgr.ResolveDuplicatePair(ctx, pair.ID, "keep_right", pair.State()); err != nil {
		t.Fatalf("keep the higher resolution: %v", err)
	}
	replaced, err := st.GetItem(ctx, higher.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Status != store.StatusApproved || replaced.Width != 360 || replaced.Height != 240 {
		t.Fatalf("replacement item wrong: status=%q dims=%dx%d", replaced.Status, replaced.Width, replaced.Height)
	}
	if replaced.DupOfItemID != 0 {
		t.Errorf("approved replacement should have dup_of_item_id cleared, got %d", replaced.DupOfItemID)
	}
	if len(replaced.Categories) != 1 || replaced.Categories[0].ID != cat.ID {
		t.Errorf("replacement should inherit Favorites category, got %+v", replaced.Categories)
	}
	if _, err := st.GetItem(ctx, orig.ID); err != store.ErrNotFound {
		t.Errorf("old item %d should have been deleted, err=%v", orig.ID, err)
	}
	if _, err := os.Stat(origAbs); !os.IsNotExist(err) {
		t.Errorf("old library file %s should have been deleted", origAbs)
	}
	// Old link tombstoned without visual hash.
	oldRejs, err := st.ListRejected(ctx, "Original Low-Res", 10)
	if err != nil || len(oldRejs) != 1 {
		t.Fatalf("expected replaced item tombstone in rejected_sources, got %+v err=%v", oldRejs, err)
	}
	if oldRejs[0].PHash != "" || oldRejs[0].ContentSHA256 != "" {
		t.Errorf("replaced item tombstone must not store visual hashes: sha=%q phash=%q", oldRejs[0].ContentSHA256, oldRejs[0].PHash)
	}
}

func TestGalleryDLStreamingFallbacksAndAudioFilter(t *testing.T) {
	tmp := t.TempDir()

	// 1) Silent output.jsonl=true AuthRequired -> fast --resolve-json --range 1 probe surfaces error.
	silentAuthStub := filepath.Join(tmp, "gdl-silent-auth.sh")
	silentScript := `#!/bin/sh
set -eu
for arg in "$@"; do
  if [ "$arg" = "--resolve-json" ]; then
    printf '[[-1, {"error": "AuthRequired", "message": "login needed"}]]\n'
    exit 0
  fi
done
# output.jsonl=true swallows exception and exits 0 with empty stdout
exit 0
`
	if err := os.WriteFile(silentAuthStub, []byte(silentScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{GalleryDLBin: silentAuthStub, CookiesFromBrowser: "none"}
	src := store.Source{Platform: store.PlatformInstagram, InputURL: "https://www.instagram.com/demo/"}
	_, err := DiscoverGalleryDL(t.Context(), cfg, src, PullTarget{URL: "https://www.instagram.com/demo/posts/"})
	if err == nil || !strings.Contains(err.Error(), "AuthRequired") {
		t.Fatalf("expected AuthRequired from probe fallback, got err=%v", err)
	}

	// 2) Message.Queue [6, ...] triggers --resolve-json fallback, and audio-only .m4a stickers are skipped.
	queueStub := filepath.Join(tmp, "gdl-queue-fallback.sh")
	queueScript := `#!/bin/sh
set -eu
for arg in "$@"; do
  if [ "$arg" = "--resolve-json" ]; then
    printf '[[3, "https://cdn.example.com/audio.m4a", {"post_shortcode": "AUD1", "num": 1, "extension": "m4a"}], [3, "https://cdn.example.com/photo.jpg", {"post_shortcode": "PIC1", "num": 1, "extension": "jpg", "pinned": true}]]\n'
    exit 0
  fi
done
printf '[6, "https://www.instagram.com/demo/posts/", {}]\n'
`
	if err := os.WriteFile(queueStub, []byte(queueScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.GalleryDLBin = queueStub
	entries, err := DiscoverGalleryDL(t.Context(), cfg, src, PullTarget{URL: "https://www.instagram.com/demo/"})
	if err != nil {
		t.Fatalf("queue fallback failed: %v", err)
	}
	if len(entries) != 1 || entries[0].SourceItemID != "PIC1_1" || entries[0].PostKey != "PIC1" || !entries[0].Pinned {
		t.Fatalf("unexpected entries from queue fallback: %+v", entries)
	}
}

func TestStreamingIncrementalEarlyStopAndFullRescan(t *testing.T) {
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

	// Serve distinct patterned images per path so deduplication does not collapse distinct posts.
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var seed byte
		for i := range len(r.URL.Path) {
			seed += r.URL.Path[i]
		}
		img := image.NewRGBA(image.Rect(0, 0, 32, 32))
		for y := range 32 {
			for x := range 32 {
				v := byte((int(seed)*37 + x*7 + y*13) % 256)
				img.SetRGBA(x, y, color.RGBA{R: v, G: byte(255 - v), B: seed, A: 255})
			}
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(encodePNG(t, img))
	}))
	defer assetSrv.Close()

	modeFile := filepath.Join(tmp, "mode.txt")
	if err := os.WriteFile(modeFile, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Streaming JSONL gallery-dl stub.
	gdlStub := filepath.Join(tmp, "fake-gdl-stream.sh")
	gdlScript := fmt.Sprintf(`#!/bin/sh
set -eu
mode=$(cat %q)
emit() {
  printf '[3, "%s/%s.png", {"post_shortcode": "%s", "num": %s, "extension": "png", "description": "%s", "pinned": %s}]\n' "$1" "$2" "$3" "$4" "$5"
}
if [ "$mode" = "initial" ]; then
  emit pin1 PIN1 1 "Pinned old post" true
  emit car1_1 CAR1 1 "Carousel slide 1" false
  emit car1_2 CAR1 2 "Carousel slide 2" false
  emit car1_3 CAR1 3 "Carousel slide 3" false
  emit p1 P1 1 "Post one" false
  emit p2 P2 1 "Post two" false
  exit 0
fi
if [ "$mode" = "incremental" ]; then
  emit pin1 PIN1 1 "Pinned old post" true
  emit new1 NEW1 1 "Brand new post" false
  emit car1_1 CAR1 1 "Carousel slide 1" false
  emit car1_2 CAR1 2 "Carousel slide 2" false
  emit car1_3 CAR1 3 "Carousel slide 3" false
  emit p1 P1 1 "Post one" false
  emit p2 P2 1 "Post two" false
  exec sleep 20
fi
# full rescan mode (no sleep, reaches DEEP1)
emit pin1 PIN1 1 "Pinned old post" true
emit new1 NEW1 1 "Brand new post" false
emit car1_1 CAR1 1 "Carousel slide 1" false
emit car1_2 CAR1 2 "Carousel slide 2" false
emit car1_3 CAR1 3 "Carousel slide 3" false
emit p1 P1 1 "Post one" false
emit p2 P2 1 "Post two" false
emit old_deep DEEP1 1 "Deep historical post" false
`, modeFile, assetSrv.URL, "%s", "%s", "%s", "%s", "%s")
	if err := os.WriteFile(gdlStub, []byte(gdlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		MediaDir:           mediaDir,
		Workers:            2,
		GalleryDLBin:       gdlStub,
		CookiesFromBrowser: "none",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger)
	mgr.incrementalStopPosts = 3 // CAR1 (1 post across 3 slides) + P1 (2) + P2 (3) -> stop!
	mgr.Start(ctx)
	defer mgr.Stop()

	creator, err := st.CreateCreator(ctx, "IGCreator", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	igSrc, err := st.CreateSource(ctx, store.Source{
		CreatorID:     creator.ID,
		Platform:      store.PlatformInstagram,
		Label:         "@igcreator",
		InputURL:      "https://www.instagram.com/igcreator/",
		IncludeImages: true,
		IncludeVideos: false,
		IncludeShorts: false,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1) Initial pull (full, never pulled before).
	j1, err := mgr.EnqueuePullSource(ctx, igSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j1 && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	_, total, err := st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || total != 6 {
		t.Fatalf("after initial pull: pending = %d (err=%v), want 6", total, err)
	}

	// 2) Incremental repeat pull: must ingest NEW1, ignore pinned PIN1, count CAR1's 3 slides as 1 post,
	// and stop cleanly at P2 BEFORE the 20s sleep / DEEP1.
	if err := os.WriteFile(modeFile, []byte("incremental"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	j2, err := mgr.EnqueuePullSource(ctx, igSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var incJob store.Job
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j2 && j.Status == store.JobCompleted {
				incJob = j
				return true
			}
		}
		return false
	})
	if time.Since(start) >= 5*time.Second {
		t.Fatalf("incremental pull did not stop early (took %s)", time.Since(start))
	}
	if !strings.Contains(incJob.Message, "caught up") {
		t.Errorf("expected '(caught up)' in incremental job message, got %q", incJob.Message)
	}
	items, total, err := st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || total != 7 {
		t.Fatalf("after incremental pull: pending = %d (err=%v), want 7", total, err)
	}
	for _, it := range items {
		if it.SourceItemID == "DEEP1_1" {
			t.Fatalf("DEEP1_1 should not have been reached during incremental pull")
		}
	}

	// 3) Explicit Full Rescan must bypass early-stop and pick up DEEP1.
	if err := os.WriteFile(modeFile, []byte("full"), 0o644); err != nil {
		t.Fatal(err)
	}
	j3, err := mgr.EnqueuePullSourceFull(ctx, igSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j3 && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	_, total, err = st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || total != 8 {
		t.Fatalf("after full rescan: pending = %d (err=%v), want 8 (including DEEP1_1)", total, err)
	}
}

func TestLibraryDuplicateAndSimilarityScanAndResolution(t *testing.T) {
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

	cfg := config.Config{MediaDir: mediaDir, Workers: 2}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger)
	mgr.Start(ctx)
	defer mgr.Stop()

	catA, _ := st.CreateCategory(ctx, "CatA", "#22c55e")
	catB, _ := st.CreateCategory(ctx, "CatB", "#2f7cf6")
	creator, err := st.CreateCreator(ctx, "LibArtist", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	addApproved := func(id, sha, phash string, w, h int, cats []int64) store.Item {
		t.Helper()
		rel := "library/libartist/youtube/image/" + id + ".png"
		abs, _ := media.ResolveContained(mediaDir, rel)
		_ = os.MkdirAll(filepath.Dir(abs), 0o755)
		_ = os.WriteFile(abs, []byte("img-"+id), 0o644)
		it, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
			CreatorID:    creator.ID,
			Platform:     store.PlatformYouTube,
			SourceItemID: id,
			SourceURL:    "https://example.com/" + id,
			CanonicalURL: "https://example.com/" + id,
			Title:        "Title " + id,
			MediaType:    store.MediaImage,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkItemApproved(ctx, it.ID, rel, rel, w, h, 0, 100, "image/png", sha, phash, cats, true); err != nil {
			t.Fatal(err)
		}
		loaded, _ := st.GetItem(ctx, it.ID)
		return loaded
	}

	// Pair 1: near-duplicate in library (2 bits diff) — low res vs high res.
	lowRes := addApproved("dup_low", "sha-low", "i:0000000000000000", 640, 360, []int64{catA.ID})
	highRes := addApproved("dup_high", "sha-high", "i:0000000000000003", 1920, 1080, []int64{catB.ID})
	// Pair 2: visually similar in library (11 bits diff — only found in similar mode).
	simA := addApproved("sim_a", "sha-sa", "i:ffff0000ffff0000", 1080, 1080, nil)
	simB := addApproved("sim_b", "sha-sb", "i:ffff0000ffff07ff", 1080, 1080, nil)

	// 1) Strict library scan finds ONLY (lowRes, highRes), not (simA, simB).
	j1, err := mgr.EnqueueScanDuplicates(ctx, false)
	if err != nil || j1 <= 0 {
		t.Fatalf("EnqueueScanDuplicates(strict) = %d, %v", j1, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j1 && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	pairs, total, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{Scope: "library"})
	if err != nil || total != 1 {
		t.Fatalf("strict scan library pairs = %d (err=%v), want 1", total, err)
	}
	if pairs[0].LeftItemID != lowRes.ID || pairs[0].RightItemID != highRes.ID || pairs[0].MatchKind != store.DupMatchDuplicate {
		t.Fatalf("unexpected strict pair: %+v", pairs[0])
	}

	// 2) Keep Right (highRes) -> deletes lowRes, merges CatA into highRes, tombstones lowRes URL without visual hash.
	if _, err := mgr.ResolveDuplicatePair(ctx, pairs[0].ID, "keep_right", pairs[0].State()); err != nil {
		t.Fatalf("ResolveDuplicatePair(keep_right): %v", err)
	}
	if _, err := st.GetItem(ctx, lowRes.ID); err != store.ErrNotFound {
		t.Errorf("lowRes should be removed after keep_right, err=%v", err)
	}
	keptHigh, err := st.GetItem(ctx, highRes.ID)
	if err != nil || len(keptHigh.Categories) != 2 {
		t.Errorf("highRes should inherit CatA + keep CatB (2 cats), got %+v err=%v", keptHigh.Categories, err)
	}

	// 3) Similar library scan finds (simA, simB) as match_kind='similar'.
	j2, err := mgr.EnqueueScanDuplicates(ctx, true)
	if err != nil || j2 <= 0 {
		t.Fatalf("EnqueueScanDuplicates(similar) = %d, %v", j2, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j2 && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	simPairs, simTotal, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{MatchKind: store.DupMatchSimilar})
	if err != nil || simTotal != 1 || simPairs[0].LeftItemID != simA.ID || simPairs[0].RightItemID != simB.ID {
		t.Fatalf("similar scan pairs = %+v (total=%d err=%v)", simPairs, simTotal, err)
	}

	// 4) Keep Both dismisses (simA, simB) permanently — re-running similar scan must NOT reopen it!
	if _, err := mgr.ResolveDuplicatePair(ctx, simPairs[0].ID, "keep_both", simPairs[0].State()); err != nil {
		t.Fatalf("ResolveDuplicatePair(keep_both): %v", err)
	}
	j3, err := mgr.EnqueueScanDuplicates(ctx, true)
	if err != nil || j3 <= 0 {
		t.Fatalf("second similar scan = %d, %v", j3, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		jobs, _ := st.ListJobs(ctx, 10)
		for _, j := range jobs {
			if j.ID == j3 && j.Status == store.JobCompleted {
				return true
			}
		}
		return false
	})
	_, afterRescanTotal, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{})
	if err != nil || afterRescanTotal != 0 {
		t.Fatalf("kept_both pair reopened after rescan: open pairs = %d (err=%v)", afterRescanTotal, err)
	}
}

func TestRejectedPreviewZeroDiskAndDirectApprove(t *testing.T) {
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

	pngBytes := encodePNG(t, makePatternImage(64, 64, 0))

	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live1.png", "/fresh2.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/expired2.png":
			http.Error(w, "expired signature", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer assetSrv.Close()

	// gallery-dl stub resolves both carousel slides in one call when slide 2's stored URL is expired.
	gdlStub := filepath.Join(tmp, "fake-gdl-preview.sh")
	gdlScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '[3, "%s/live1.png", {"post_shortcode": "CAR9", "num": 1, "extension": "png", "display_url": "%s/live1.png"}]\n'
printf '[3, "%s/fresh2.png", {"post_shortcode": "CAR9", "num": 2, "extension": "png", "display_url": "%s/fresh2.png"}]\n'
`, assetSrv.URL, assetSrv.URL, assetSrv.URL, assetSrv.URL)
	if err := os.WriteFile(gdlStub, []byte(gdlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		MediaDir:           mediaDir,
		Workers:            2,
		GalleryDLBin:       gdlStub,
		CookiesFromBrowser: "none",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, cfg, logger)
	mgr.Start(ctx)
	defer mgr.Stop()

	creator, err := st.CreateCreator(ctx, "IGCreator", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	it1, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:      creator.ID,
		Platform:       store.PlatformInstagram,
		SourceItemID:   "CAR9_1",
		SourceURL:      "https://www.instagram.com/p/CAR9/",
		CanonicalURL:   "https://www.instagram.com/p/CAR9/",
		Title:          "Slide One",
		MediaType:      store.MediaImage,
		RemoteMediaURL: assetSrv.URL + "/live1.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	it2, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:      creator.ID,
		Platform:       store.PlatformInstagram,
		SourceItemID:   "CAR9_2",
		SourceURL:      "https://www.instagram.com/p/CAR9/",
		CanonicalURL:   "https://www.instagram.com/p/CAR9/#2",
		Title:          "Slide Two (expired stored CDN)",
		MediaType:      store.MediaImage,
		RemoteMediaURL: assetSrv.URL + "/expired2.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.RejectItem(ctx, it1.ID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RejectItem(ctx, it2.ID); err != nil {
		t.Fatal(err)
	}

	rejs, totalRej, err := st.ListRejectedFiltered(ctx, store.RejectedFilter{Platform: store.PlatformInstagram, MediaType: store.MediaImage})
	if err != nil || totalRej != 2 {
		t.Fatalf("ListRejectedFiltered = %d err=%v, want 2", totalRej, err)
	}
	var rej1, rej2 store.RejectedSource
	for _, r := range rejs {
		if r.SourceItemID == "CAR9_1" {
			rej1 = r
		} else {
			rej2 = r
		}
	}

	// 1) Slide 1 streams directly from live RemoteMediaURL with zero files created on disk.
	data1, ct1, err := mgr.FetchRejectedPreview(ctx, rej1.ID)
	if err != nil || ct1 != "image/png" || len(data1) != len(pngBytes) {
		t.Fatalf("FetchRejectedPreview(slide1): ct=%q len=%d err=%v", ct1, len(data1), err)
	}

	// 2) Slide 2 falls back to single-post gallery-dl resolution on 403 and streams fresh PNG with zero files on disk.
	data2, ct2, err := mgr.FetchRejectedPreview(ctx, rej2.ID)
	if err != nil || ct2 != "image/png" || len(data2) != len(pngBytes) {
		t.Fatalf("FetchRejectedPreview(slide2): ct=%q len=%d err=%v", ct2, len(data2), err)
	}

	// Confirm ZERO media files were saved anywhere under staging/, library/, or thumbs/ while previewing.
	for _, sub := range []string{"staging", "library", "thumbs"} {
		entries, err := os.ReadDir(filepath.Join(mediaDir, sub))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("previewing rejected items must not write files to %s/, found %d entries", sub, len(entries))
		}
	}

	// 3) Approve slide 2 directly from Rejected -> unblocks tombstone, uses fresh cached CDN URL,
	// downloads straight to /library as approved (never sitting pending in /queue).
	if _, err := mgr.ApproveRejectedSource(ctx, rej2.ID, nil, false); err != nil {
		t.Fatalf("ApproveRejectedSource: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		it, err := st.GetItem(ctx, it2.ID)
		return err == nil && it.Status == store.StatusApproved && it.LibraryPath != ""
	})
	if _, err := st.GetRejectedSource(ctx, rej2.ID); err != store.ErrNotFound {
		t.Errorf("approved rejected source should be removed from rejected_sources, err=%v", err)
	}
	_, pendingCount, err := st.ListItems(ctx, store.ItemFilter{Statuses: []string{store.StatusPending}})
	if err != nil || pendingCount != 0 {
		t.Errorf("approving from rejected should not leave items in pending queue, got %d (err=%v)", pendingCount, err)
	}

	// 4) UTF-8 rune-safe truncation must never split multi-byte Japanese characters.
	jp := "問題！わたしは何を聞いているでしょうか？これ聞くとクラス1のマドンナになれるらしい"
	tr := truncateText(jp, 20)
	if !strings.HasSuffix(tr, "...") || strings.ContainsRune(tr, '\uFFFD') {
		t.Errorf("truncateText corrupted UTF-8: %q", tr)
	}
}
