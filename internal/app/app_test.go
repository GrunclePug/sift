package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// A closed viewer takes sift down with it, so what was running must go on when
// sift starts again.
func TestInterruptedWork(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	ytdlp := filepath.Join(dir, "yt-dlp")
	// Downloads hang until "online" exists.
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  [ "$1" = -o ] && out=$2
  shift
done
[ -e "` + dir + `/online" ] || exec sleep 60
printf clip > "$(dirname "$out")/clip.mp4"
`
	if err := os.WriteFile(ytdlp, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Addr: "127.0.0.1:0", DBPath: filepath.Join(dir, "sift.db"), MediaDir: filepath.Join(dir, "media"),
		Workers: 2, YTDLPBin: ytdlp, GalleryDLBin: "false", CookiesFromBrowser: "none",
	}
	open := func() *App {
		t.Helper()
		return must[*App](t)(Open(ctx, cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil))))
	}
	shut := func(a *App) {
		t.Helper()
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := a.Close(closeCtx); err != nil {
			t.Fatal(err)
		}
	}
	status := func(a *App, id int64) string {
		t.Helper()
		return must[store.Item](t)(a.Store.GetItem(ctx, id)).Status
	}
	runningJobs := func(a *App, want int) {
		t.Helper()
		for range 200 {
			running := 0
			for _, job := range must[[]store.Job](t)(a.Store.ListActiveJobs(ctx)) {
				if job.Status == store.JobRunning {
					running++
				}
			}
			if running == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("never saw %d running jobs", want)
	}

	a := open()
	creator := must[store.Creator](t)(a.Store.CreateCreator(ctx, "Demo", "", nil))
	source := func(label string) store.Source {
		src := must[store.Source](t)(a.Store.CreateSource(ctx, store.Source{
			CreatorID: creator.ID, Platform: store.PlatformYouTube, Label: label,
			InputURL: "https://www.youtube.com/" + label, IncludeVideos: true, Enabled: true,
		}))
		if err := a.Store.MarkSourcePulled(ctx, src, ""); err != nil {
			t.Fatal(err)
		}
		return src
	}
	cut, idle := source("@cut"), source("@idle")
	if err := a.Store.MarkSourcePulled(ctx, cut, "an error of the pull before"); err != nil {
		t.Fatal(err)
	}
	item, _, err := a.Store.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID: creator.ID, SourceID: cut.ID, Platform: store.PlatformYouTube, SourceItemID: "clip",
		SourceURL: "https://www.youtube.com/watch?v=clip", MediaType: store.MediaVideo,
	})
	if err != nil {
		t.Fatal(err)
	}
	must[int64](t)(a.Manager.EnqueuePullSource(ctx, cut.ID))
	must[store.Item](t)(a.Manager.ApproveItem(ctx, item.ID, nil, false))
	runningJobs(a, 2)
	shut(a)

	if err := os.WriteFile(filepath.Join(dir, "online"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	a = open()
	defer shut(a)
	for range 200 {
		if status(a, item.ID) != store.StatusDownloading {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := status(a, item.ID); got != store.StatusApproved {
		t.Errorf("the interrupted download is %q, want it finished", got)
	}
	if src := must[store.Source](t)(a.Store.GetSource(ctx, cut.ID)); src.LastError != store.PullInterrupted {
		t.Errorf("the interrupted source has error %q", src.LastError)
	}
	if src := must[store.Source](t)(a.Store.GetSource(ctx, idle.ID)); src.LastError != "" {
		t.Errorf("a source that was not being pulled has error %q", src.LastError)
	}
}

// A sift that was killed leaves its work folders behind.
func TestLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "media", "tmp")
	leftover, other := filepath.Join(tmp, "sift-approve-1", "clip.mp4.part"), filepath.Join(tmp, "sift-export.zip")
	if err := os.MkdirAll(filepath.Dir(leftover), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{leftover, other} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := must[*App](t)(Open(t.Context(), config.Config{
		Addr: "127.0.0.1:0", DBPath: filepath.Join(dir, "sift.db"), MediaDir: filepath.Join(dir, "media"),
		Workers: 1, YTDLPBin: "false", GalleryDLBin: "false", CookiesFromBrowser: "none",
	}, "test", slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer func() { _ = a.Close(t.Context()) }()
	if _, err := os.Stat(filepath.Dir(leftover)); !os.IsNotExist(err) {
		t.Errorf("the leftover folder is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a file that isn't sift's is gone: %v", err)
	}
}
