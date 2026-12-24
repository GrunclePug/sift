package ingest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// Tools that are given a post's address must fetch the item's own file, not
// whichever file of the post is the largest.
func TestEachItemGetsItsOwnFile(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler()) // every link has expired
	defer site.Close()
	mgr, _ := reviewSetup(t, `n=all
while [ $# -gt 0 ]; do
  case $1 in
  --playlist-items) n=$2 ;;
  --dump-json) json=1 ;;
  -o) dir=${2%/*} ;;
  esac
  shift
done
if [ -n "$json" ]; then
  echo '{"url":"https://cdn.test/yt-'$n'.mp4"}'
else
  printf "yt-dlp $n" > "$dir/file.mp4"
fi
`, "")
	mgr.cfg.GalleryDLBin = filepath.Join(t.TempDir(), "gallery-dl")
	writeTool(t, mgr.cfg.GalleryDLBin, `n=all
while [ $# -gt 0 ]; do
  case $1 in
  *--dump-json*) exit ;;
  --filter) n=${2##* } ;;
  -D) dir=$2 ;;
  esac
  shift
done
printf "gallery-dl $n" > "$dir/file.jpg"
printf "gallery-dl $n" > "$dir/file.mp4"
[ -n "$IMAGES" ] && rm "$dir/file.mp4"
exit 0
`)

	const insta, tweet, tube = "https://www.instagram.com/p/CAR/", "https://x.com/demo/status/1", "https://www.youtube.com/watch?v=abc"
	for _, c := range []struct {
		name, platform, mediaType, post, number, link string
		file, plays                                   string
	}{
		{"Instagram video 1", store.PlatformInstagram, store.MediaVideo, insta, "", "ytdl:" + insta + "1.mp4", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"Instagram video 2", store.PlatformInstagram, store.MediaVideo, insta, "#2", "ytdl:" + insta + "2.mp4", "yt-dlp 2", "https://cdn.test/yt-2.mp4"},
		{"Instagram picture 2", store.PlatformInstagram, store.MediaImage, insta, "#2", site.URL + "/2.jpg", "gallery-dl 2", ""},
		{"Instagram story 3", store.PlatformInstagram, store.MediaVideo, "https://www.instagram.com/stories/demo/", "#3", site.URL + "/3.mp4", "gallery-dl 3", ""},
		{"X video 1", store.PlatformTwitter, store.MediaVideo, tweet, "", site.URL + "/1.mp4", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"X video 2", store.PlatformTwitter, store.MediaVideo, tweet, "#2", site.URL + "/2.mp4", "gallery-dl 2", ""},
		{"X link to YouTube", store.PlatformTwitter, store.MediaVideo, tweet + "2", "#2", "ytdl:" + tube, "yt-dlp all", "https://cdn.test/yt-all.mp4"},
		{"YouTube", store.PlatformYouTube, store.MediaVideo, tube, "", tube, "yt-dlp all", "https://cdn.test/yt-all.mp4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.mediaType == store.MediaImage {
				t.Setenv("IMAGES", "1")
			}
			entry := DiscoveredEntry{
				Platform: c.platform, SourceItemID: "CAR_9", MediaType: c.mediaType, SourceURL: c.post, CanonicalURL: c.post + c.number, RemoteMediaURL: c.link,
			}
			src := store.Source{Platform: c.platform, CreatorSlug: "demo"}
			check := func(how, path string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s: %v", how, err)
				} else if got, err := os.ReadFile(path); err != nil || string(got) != c.file {
					t.Errorf("%s got %q (%v), want %q", how, got, err, c.file)
				}
			}

			path, _, err := mgr.downloadApprovedMedia(t.Context(), src, entry.item(), t.TempDir())
			check("approving", path, err)

			var staged string
			if c.mediaType == store.MediaImage {
				staged, _, err = mgr.stageImage(t.Context(), src, entry)
			} else {
				staged, _, _, err = mgr.stageVideo(t.Context(), src, entry)
			}
			path, _ = media.ResolveContained(mgr.cfg.MediaDir, staged)
			check("staging", path, err)
		})
		if c.mediaType == store.MediaImage {
			continue
		}
		item := store.UpsertItemInput{
			CreatorID: 1, Platform: c.platform, SourceItemID: c.name, SourceURL: c.post, CanonicalURL: c.post + c.number, MediaType: c.mediaType, RemoteMediaURL: c.link,
		}
		added, _, err := mgr.store.InsertPendingItem(t.Context(), item)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := mgr.ResolveStream(t.Context(), added.ID)
		if stream.Video.URL != c.plays || (c.plays == "") != errors.Is(err, errLinkExpired) {
			t.Errorf("%s plays %q (%v), want %q", c.name, stream.Video.URL, err, c.plays)
		}
	}
}

// A download may take as long as it needs, as long as something arrives.
func TestDownloadStall(t *testing.T) {
	defer func(old time.Duration) { downloadStall = old }(downloadStall)
	downloadStall = 200 * time.Millisecond
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/silent" {
			<-r.Context().Done()
			return
		}
		for range 8 {
			_, _ = io.WriteString(w, "part ")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
		if r.URL.Path == "/stalls" {
			<-r.Context().Done()
		}
	}))
	defer site.Close()
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	if _, err := DownloadDirect(t.Context(), site.URL+"/slow", dst, "", maxVideoBytes); err != nil {
		t.Errorf("a slow download failed: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != strings.Repeat("part ", 8) {
		t.Errorf("downloaded %q", got)
	}
	for _, path := range []string{"/silent", "/stalls"} {
		if _, err := DownloadDirect(t.Context(), site.URL+path, dst, "", maxVideoBytes); !errors.Is(err, errStalled) {
			t.Errorf("%s = %v, want errStalled", path, err)
		}
	}
}

func stagedItem(t *testing.T, mgr *Manager, add func(store.UpsertItemInput) store.Item, id string) (store.Item, string) {
	t.Helper()
	rel := "staging/" + id + ".mp4"
	path := filepath.Join(mgr.cfg.MediaDir, rel)
	if err := os.WriteFile(path, []byte("clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	return add(store.UpsertItemInput{
		SourceItemID: id, SourceURL: "https://www.instagram.com/p/" + id + "/", MediaType: store.MediaVideo, StagedPath: rel,
	}), path
}

func libraryFiles(t *testing.T, mgr *Manager) []string {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(filepath.Join(mgr.cfg.MediaDir, "library"), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// An approval that can't be recorded must leave the file where the item says it
// is, and nothing in the library.
func TestApprovalOfRemovedItem(t *testing.T) {
	mgr, add := reviewSetup(t, "", "")
	for name, remove := range map[string]func(id int64) error{
		"rejected": func(id int64) error { _, err := mgr.store.RejectItem(t.Context(), id); return err },
		"deleted":  func(id int64) error { _, err := mgr.store.DeleteItem(t.Context(), id); return err },
	} {
		item, path := stagedItem(t, mgr, add, name)
		if err := remove(item.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.finalizeLocalFile(t.Context(), item, path, "", nil, false); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("approving a %s item = %v, want ErrNotFound", name, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the file of a %s item did not go back: %v", name, err)
		}
	}
	if left := libraryFiles(t, mgr); len(left) > 0 {
		t.Errorf("left in the library: %v", left)
	}
}

// Leaving the page or stopping sift while a file is being examined must not
// separate the file from its item.
func TestInterruptedApproval(t *testing.T) {
	mgr, add := reviewSetup(t, "", "exec sleep 10")
	item, path := stagedItem(t, mgr, add, "clip")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := mgr.ApproveItem(ctx, item.ID, nil, false); err == nil {
		t.Fatal("the approval was not interrupted")
	}
	if _, err := os.Stat(path); err != nil || len(libraryFiles(t, mgr)) > 0 {
		t.Errorf("the staged file: %v, library: %v", err, libraryFiles(t, mgr))
	}
}

func TestApproveWithDeletedCategory(t *testing.T) {
	mgr, add := reviewSetup(t, "", "")
	kept, err := mgr.store.CreateCategory(t.Context(), "Kept", "")
	if err != nil {
		t.Fatal(err)
	}
	gone, err := mgr.store.CreateCategory(t.Context(), "Gone", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.store.DeleteCategory(t.Context(), gone.ID); err != nil {
		t.Fatal(err)
	}
	item, _ := stagedItem(t, mgr, add, "clip")
	item, err = mgr.ApproveItem(t.Context(), item.ID, []int64{gone.ID, kept.ID}, true)
	if err != nil || item.Status != store.StatusApproved || mgr.LocalFile(item) == "" {
		t.Fatalf("approve = %q %v, file %q", item.Status, err, mgr.LocalFile(item))
	}
	if len(item.Categories) != 1 || item.Categories[0].ID != kept.ID {
		t.Errorf("categories = %+v, want the one that still exists", item.Categories)
	}
}

// Both pulls would save the post to the same path. The second one then took it
// for a copy of the first and deleted that path.
func TestSamePostInTwoPulls(t *testing.T) {
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		_, _ = w.Write(encodePNG(t, makePatternImage(32, 32, 1)))
	}))
	defer site.Close()
	mgr, _ := reviewSetup(t, "", "")
	src := store.Source{CreatorID: 1, CreatorSlug: "demo", Platform: store.PlatformInstagram, IncludeImages: true}
	entry := DiscoveredEntry{
		Platform: src.Platform, SourceItemID: "P_1", SourceURL: "https://www.instagram.com/p/P/", CanonicalURL: "https://www.instagram.com/p/P/",
		MediaType: store.MediaImage, RemoteMediaURL: site.URL + "/1.png",
	}
	first := make(chan error)
	go func() {
		_, err := mgr.ingestDiscovered(t.Context(), src, entry)
		first <- err
	}()
	<-arrived
	second := make(chan ingestResult)
	go func() {
		res, _ := mgr.ingestDiscovered(t.Context(), src, entry)
		second <- res
	}()
	select {
	case res := <-second:
		if !res.skipped {
			t.Errorf("the second pull = %+v, want it to skip the post", res)
		}
		close(release)
	case <-arrived:
		t.Error("the second pull downloads the post too")
		close(release)
		<-second
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	items, _, err := mgr.store.ListItems(t.Context(), store.ItemFilter{})
	if err != nil || len(items) != 1 || mgr.LocalFile(items[0]) == "" {
		t.Errorf("items = %+v, %v", items, err)
	}
	if rejected, _, err := mgr.store.IsRejectedOrTracked(t.Context(), src.Platform, "P_1", "", ""); err != nil || rejected {
		t.Errorf("the post is on the rejected list (%v)", err)
	}
}
