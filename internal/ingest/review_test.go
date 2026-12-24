package ingest

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// reviewSetup opens a library whose external tools are the given scripts.
func reviewSetup(t *testing.T, ytdlp, ffprobe string) (*Manager, func(store.UpsertItemInput) store.Item) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{MediaDir: filepath.Join(dir, "media"), CookiesFromBrowser: "none", Workers: 1}
	for name, tool := range map[string]struct {
		script string
		bin    *string
	}{"yt-dlp": {ytdlp, &cfg.YTDLPBin}, "ffprobe": {ffprobe, &cfg.FFprobeBin}} {
		*tool.bin = filepath.Join(dir, name)
		if err := os.WriteFile(*tool.bin, []byte("#!/bin/sh\n"+tool.script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := media.EnsureLayout(cfg.MediaDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	creator, err := st.CreateCreator(t.Context(), "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return mgr, func(in store.UpsertItemInput) store.Item {
		t.Helper()
		in.CreatorID, in.Platform = creator.ID, store.PlatformInstagram
		if in.CanonicalURL == "" {
			in.CanonicalURL = in.SourceURL
		}
		item, _, err := st.InsertPendingItem(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
}

// Rejecting an item while its approval finishes must not delete the approved
// file.
func TestRejectQueuedDuringApproval(t *testing.T) {
	ctx := t.Context()
	gate := filepath.Join(t.TempDir(), "gate")
	mgr, add := reviewSetup(t, "", `: > "`+gate+`.reached"
while [ ! -e "`+gate+`" ]; do sleep 0.02; done
`)
	staged := filepath.Join(mgr.cfg.MediaDir, "staging", "new.mp4")
	if err := os.WriteFile(staged, []byte("clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	item := add(store.UpsertItemInput{SourceItemID: "new", SourceURL: "https://example.test/new", MediaType: store.MediaVideo, StagedPath: "staging/new.mp4"})

	approved := make(chan error, 1)
	go func() {
		_, err := mgr.ApproveItem(ctx, item.ID, nil, false)
		approved <- err
	}()
	waitUntil(t, 5*time.Second, func() bool {
		_, err := os.Stat(gate + ".reached")
		return err == nil
	})
	if err := mgr.RejectQueued(ctx, item.ID); !errors.Is(err, ErrDecided) {
		t.Errorf("reject during the approval = %v, want ErrDecided", err)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	if err := mgr.RejectQueued(ctx, item.ID); !errors.Is(err, ErrDecided) {
		t.Errorf("reject after the approval = %v, want ErrDecided", err)
	}
	item, err := mgr.store.GetItem(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Status != store.StatusApproved || mgr.LocalFile(item) == "" {
		t.Errorf("item is %s with file %q, want it approved and on disk", item.Status, mgr.LocalFile(item))
	}
}

func TestResolveStreamExpiredLink(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live.mp4" || r.Header.Get("Referer") == "" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("clip"))
	}))
	defer site.Close()
	mgr, add := reviewSetup(t, `echo '{"url":"https://cdn.test/fresh.mp4"}'`, "")
	for name, want := range map[string]string{
		"live":    site.URL + "/live.mp4",
		"expired": "https://cdn.test/fresh.mp4",
	} {
		item := add(store.UpsertItemInput{
			SourceItemID: name, SourceURL: "https://example.test/" + name,
			RemoteMediaURL: site.URL + "/" + name + ".mp4", MediaType: store.MediaVideo,
		})
		stream, err := mgr.ResolveStream(t.Context(), item.ID)
		if err != nil || stream.Video.URL != want {
			t.Errorf("%s link plays from %q (%v), want %q", name, stream.Video.URL, err, want)
		}
	}
}

// The address of a post with several files leads to its first, so a later one
// with an expired link has to be looked up by its own ID.
func TestExpiredLinkOfLaterFile(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/expired.mp4" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	defer site.Close()
	mgr, add := reviewSetup(t, `echo '{"url":"https://cdn.test/first.mp4"}'
for arg; do case $arg in */tmp/*) echo first > "$(dirname "$arg")/first.mp4";; esac; done
`, "")
	mgr.cfg.GalleryDLBin = filepath.Join(t.TempDir(), "gallery-dl")
	item := add(store.UpsertItemInput{
		SourceItemID: "CAR_2", SourceURL: "https://www.instagram.com/p/CAR/", CanonicalURL: "https://www.instagram.com/p/CAR/#2",
		RemoteMediaURL: site.URL + "/expired.mp4", MediaType: store.MediaVideo,
	})
	resolve := func(script string) (string, string, error, error) {
		t.Helper()
		if err := os.WriteFile(mgr.cfg.GalleryDLBin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		stream, streamErr := mgr.ResolveStream(t.Context(), item.ID)
		dir := filepath.Join(t.TempDir(), "tmp", "approve")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		file, _, fileErr := mgr.downloadApprovedMedia(t.Context(), mgr.itemSource(t.Context(), item), item, dir)
		content, _ := os.ReadFile(file)
		return stream.Video.URL, string(content), streamErr, fileErr
	}

	var post string
	for _, n := range []string{"1", "2", "3"} {
		post += `echo '[3, "` + site.URL + `/fresh` + n + `.mp4", {"post_shortcode": "CAR", "num": ` + n + `, "extension": "mp4"}]'` + "\n"
	}
	played, saved, streamErr, fileErr := resolve(post)
	if streamErr != nil || played != site.URL+"/fresh2.mp4" {
		t.Errorf("plays %q (%v), want the second file", played, streamErr)
	}
	if fileErr != nil || saved != "/fresh2.mp4" {
		t.Errorf("saved %q (%v), want the second file", saved, fileErr)
	}
	played, saved, streamErr, fileErr = resolve("exit 1\n")
	if !errors.Is(streamErr, errLinkExpired) || !errors.Is(fileErr, errLinkExpired) {
		t.Errorf("without a new link it plays %q (%v) and saves %q (%v), want errLinkExpired", played, streamErr, saved, fileErr)
	}
}
