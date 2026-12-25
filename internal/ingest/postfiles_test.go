package ingest

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/store"
)

// fileSite serves a different file at every path, except for those with "gone".
func fileSite(t *testing.T) *httptest.Server {
	t.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "gone") {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, "\x00file %s", r.URL.Path)
	}))
	t.Cleanup(site.Close)
	return site
}

// listing makes a stand-in for gallery-dl list these files, and fail to download.
func listing(lines ...string) string {
	return "case \"$*\" in *--dump-json*) ;; *) exit 1 ;; esac\ncat <<'EOF'\n" + strings.Join(lines, "\n") + "\nEOF\n"
}

// allItems returns the items with these statuses by the path of their file.
func (r *pullRig) allItems(statuses ...string) map[string]store.Item {
	r.t.Helper()
	items, _, err := r.st.ListItems(r.t.Context(), store.ItemFilter{Statuses: statuses})
	if err != nil {
		r.t.Fatal(err)
	}
	byFile := map[string]store.Item{}
	for _, item := range items {
		byFile[item.RemoteMediaURL[strings.LastIndex(item.RemoteMediaURL, "/")+1:]] = item
	}
	return byFile
}

// gallery-dl gives the files of a post the same ID on these sites, without a
// number or with the same one. Each of them is an item, once.
func TestFilesWithOneID(t *testing.T) {
	site := fileSite(t)
	for name, post := range map[string][]string{
		"Skeb": { // numbered since gallery-dl 1.26.8
			`{"category": "skeb", "subcategory": "post", "post_id": 1000, "post_num": "7", "post_url": "https://skeb.jp/@ann/works/7", "file_id": 1, "num": 1, "extension": "jpg"}`,
			`{"category": "skeb", "subcategory": "post", "post_id": 1000, "post_num": "7", "post_url": "https://skeb.jp/@ann/works/7", "file_id": 2, "num": 2, "extension": "jpg"}`},
		"Skeb of older gallery-dl": {
			`{"category": "skeb", "subcategory": "post", "post_id": 1000, "post_num": "7", "post_url": "https://skeb.jp/@ann/works/7", "file_id": 1, "extension": "jpg"}`,
			`{"category": "skeb", "subcategory": "post", "post_id": 1000, "post_num": "7", "post_url": "https://skeb.jp/@ann/works/7", "file_id": 2, "extension": "mp4"}`,
			`{"category": "skeb", "subcategory": "post", "post_id": 1000, "post_num": "7", "post_url": "https://skeb.jp/@ann/works/7", "file_id": 3, "extension": "mp4"}`},
		"Pixiv Sketch": {
			`{"category": "pixiv", "subcategory": "sketch", "post_id": 7000, "id": 1, "extension": "jpg"}`,
			`{"category": "pixiv", "subcategory": "sketch", "post_id": 7000, "id": 2, "extension": "jpg"}`},
		"pholder": {
			`{"category": "pholder", "subcategory": "subreddit", "id": "t3_abc", "gallery_id": "x1", "extension": "jpg"}`,
			`{"category": "pholder", "subcategory": "subreddit", "id": "t3_abc", "gallery_id": "x2", "extension": "jpg"}`},
		"ArtStation challenge": {
			`{"category": "artstation", "subcategory": "challenge", "id": 300, "asset_id": 11, "extension": "jpg"}`,
			`{"category": "artstation", "subcategory": "challenge", "id": 300, "asset_id": 12, "extension": "jpg"}`},
		"Newgrounds": {
			`{"category": "newgrounds", "index": 987, "post_url": "https://www.newgrounds.com/art/view/ann/a", "num": 0, "extension": "jpg"}`,
			`{"category": "newgrounds", "index": 987, "post_url": "https://www.newgrounds.com/art/view/ann/a", "num": 1, "extension": "jpg"}`,
			`{"category": "newgrounds", "index": 987, "post_url": "https://www.newgrounds.com/art/view/ann/a", "num": 2, "extension": "jpg"}`},
		"Bilibili picture with its video": {
			`{"category": "bilibili", "subcategory": "article", "id": "900", "num": 2, "suffix": "", "extension": "jpg"}`,
			`{"category": "bilibili", "subcategory": "article", "id": "900", "num": 2, "suffix": "l", "extension": "mp4"}`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/list", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
			r.mgr.incrementalStopPosts = 100                          // so that a pull reaches every file
			r.mgr.cfg.YTDLPBin = filepath.Join(t.TempDir(), "yt-dlp") // which gets videos without a post
			writeTool(t, r.mgr.cfg.YTDLPBin, `for page; do :; done
while [ "$1" != -o ]; do shift; done
case $page in *.mp4*) page=${page%%\?*} && printf '\0file /files/%s' "${page##*/}" > "${2%/*}/file.mp4" ;; *) exit 1 ;; esac
`)
			ext := func(meta string) string { return meta[len(meta)-5 : len(meta)-2] }
			list := func(host, query string) []string {
				lines := []string{`[2, {}]`}
				for i, meta := range post {
					lines = append(lines, fmt.Sprintf(`[3, "%s/files/%d.%s%s", %s]`, host, i+1, ext(meta), query, meta))
				}
				at := len(lines)
				if name == "pholder" {
					at = 2 // which doesn't list the pictures of a gallery in a row
				}
				return slices.Insert(lines, at, `[3, "`+host+`/files/other.jpg", {"category": "other", "id": 1, "extension": "jpg"}]`)
			}
			first := list(site.URL, "?abcd=1")
			if job, _ := r.pull(listing(first...)); job.Discovered != len(post)+1 || job.ErrorMessage != "" {
				t.Fatalf("first pull: %s (%s), want %d queued", job.Message, job.ErrorMessage, len(post)+1)
			}

			// Each one gets its own file, and one is rejected.
			for i, meta := range post {
				file := fmt.Sprintf("%d.%s", i+1, ext(meta))
				item, ok := r.allItems()[file+"?abcd=1"]
				if !ok {
					t.Fatalf("%s isn't queued", file)
				}
				if i == 0 {
					if err := r.mgr.RejectItem(t.Context(), item.ID); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if _, err := r.mgr.ApproveItem(t.Context(), item.ID, nil, false); err != nil {
					t.Fatal(err)
				}
				waitUntil(t, 5e9, func() bool {
					item, _ = r.st.GetItem(t.Context(), item.ID)
					return item.Status != store.StatusDownloading
				})
				if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || string(got) != "\x00file /files/"+file {
					t.Errorf("%s got %q (%v, %s)", file, got, err, item.ErrorMessage)
				}
			}

			// The site can move them, sort them anew, and lose one of them.
			moved := list(strings.Replace(site.URL, "127.0.0.1", "localhost", 1), "?abcd=2")
			turned := slices.Clone(moved)
			slices.Reverse(turned)
			for _, lines := range [][]string{first, moved, turned, slices.Delete(slices.Clone(moved), 1, 2), slices.Delete(slices.Clone(moved), 2, 3)} {
				// A copy that is recognized by its content is rejected on arrival.
				job, _ := r.pull(listing(lines...))
				rejected, err := r.st.ListRejected(t.Context(), "", 0)
				if err != nil {
					t.Fatal(err)
				}
				if job.Discovered != 0 || job.ErrorMessage != "" || len(rejected) != 1 {
					t.Errorf("%s (%s) from:\n%s", job.Message, job.ErrorMessage, strings.Join(lines, "\n"))
				}
			}
		})
	}
}

// Until 0.11.6, only the first file of such a post was queued, with the ID of the
// post. It stays known, and the others are queued now. The items are from 0.11.2.
func TestUpgradeFilesWithOneID(t *testing.T) {
	const site = "UPDATE items SET source_item_id = 'old ' || source_item_id WHERE source_id IS NULL; UPDATE rejected_sources SET source_item_id = 'old ' || source_item_id WHERE source_id IS NULL;"
	const post = `UPDATE items SET source_url = 'https://gone.test/p/' || source_item_id, canonical_url = 'https://gone.test/p/' || source_item_id WHERE source_id IS NULL;
		UPDATE rejected_sources SET source_url = 'https://gone.test/p/' || source_item_id, canonical_url = 'https://gone.test/p/' || source_item_id WHERE source_id IS NULL;`
	const elsewhere = "UPDATE items SET source_id = 3 WHERE source_id IS NULL; UPDATE rejected_sources SET source_id = 3 WHERE source_id IS NULL;"
	const onlyRejected = "DELETE FROM items WHERE status = 'rejected';"
	const noLink = "UPDATE items SET remote_media_url = '' WHERE source_id IS NULL; UPDATE rejected_sources SET remote_media_url = '' WHERE source_id IS NULL;"
	for name, edit := range map[string]string{
		"0.11.2": "", "0.11.5": site, "with a post": post, "0.11.5 with a post": post + site, "without the rejected items": post + site + onlyRejected,
		"0.11.5 by another source": site + elsewhere,
		"without a link":           noLink, "without a link and the rejected items": noLink + onlyRejected,
	} {
		t.Run(name, func(t *testing.T) {
			r := upgradedSites(t, edit)
			before := len(r.allItems())
			src := store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://gone.test/gone", Extractor: store.ExtractorGalleryDL}
			pull := func(files ...string) (added int) {
				t.Helper()
				var lines []string
				for _, file := range files {
					id := file[:2]
					address := ""
					if strings.Contains(edit, post) {
						address = `, "post_url": "https://gone.test/p/` + id + `"`
					}
					lines = append(lines, fmt.Sprintf(`[3, "https://s2.gone.test/a/%s?t=5", {"title": %[1]q, "category": "old", "id": %[2]s, "extension": %[3]q, "thumbnail": "http://127.0.0.1:1/%[1]s.jpg"%[4]s}]`, file, id, file[len(file)-3:], address))
				}
				writeTool(t, r.mgr.cfg.GalleryDLBin, listing(lines...))
				if err := StreamGalleryDL(t.Context(), r.mgr.cfg, src, PullTarget{URL: src.InputURL}, func(e DiscoveredEntry) error {
					res, err := r.mgr.ingestDiscovered(t.Context(), src, e)
					if res.added {
						added++
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return added
			}
			// 70.jpg is pending and 71.jpg rejected. Videos aren't downloaded yet.
			if added := pull("70.jpg", "71.jpg"); added != 0 {
				t.Errorf("queued %d of the saved files", added)
			}
			files := []string{"70new.mp4", "70.jpg", "70b.mp4", "71.jpg", "71b.mp4"}
			for i, want := range []int{3, 0} {
				if added := pull(files...); added != want {
					t.Errorf("pull %d: queued %d, want %d", i+1, added, want)
				}
			}
			after := r.allItems()
			if len(after) != before+3 || after["70new.mp4?t=5"].ID == 0 || after["70b.mp4?t=5"].ID == 0 || after["71b.mp4?t=5"].ID == 0 {
				t.Errorf("items = %q", slices.Sorted(maps.Keys(after)))
			}

			// What has the old ID finds its own file at the post, not the first.
			if !strings.Contains(edit, post) {
				return
			}
			pending := after["70.jpg"]
			if got := r.mgr.freshMediaURL(t.Context(), src, pending); got != "https://s2.gone.test/a/70.jpg?t=5" {
				t.Errorf("new link of %s = %q", pending.SourceItemID, got)
			}
			rej := r.rejected()["Gone 2"]
			rej.SourceID = 3 // any that uses gallery-dl
			if err := r.mgr.resolvePostPreviews(t.Context(), rej); err != nil {
				t.Fatal(err)
			}
			if got, _ := r.mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID); got.RemoteMediaURL != "https://s2.gone.test/a/71.jpg?t=5" {
				t.Errorf("preview of %s = %+v", rej.SourceItemID, got)
			}
		})
	}
}

// Without a number, only its address tells which file of the post to download.
func TestFileWithoutNumber(t *testing.T) {
	entry, _ := decodeGalleryDLEvent([]byte(`[3, "https://cdn.test/gone.mp4", {"category": "skeb", "post_id": 5, "post_url": "https://skeb.jp/@ann/works/7", "extension": "mp4"}]`), store.PlatformGeneric, "", "")
	entry = entry.withFile(entry.RemoteMediaURL)
	if want := entry.SourceURL + "#" + entry.File; entry.CanonicalURL != want || fileNumber(entry.item()) != 0 {
		t.Errorf("address = %s, want %s", entry.CanonicalURL, want)
	}
	alone, _ := decodeGalleryDLEvent([]byte(`[3, "ytdl:https://cdn.test/a.m3u8", {"category": "art", "id": 5}]`), store.PlatformGeneric, "", "")
	if alone = alone.withFile(alone.RemoteMediaURL); alone.CanonicalURL != "https://cdn.test/a.m3u8" || fileNumber(alone.item()) != 1 {
		t.Errorf("the address of a file became %s", alone.CanonicalURL)
	}
	mgr, _ := reviewSetup(t, `while [ "$1" != -o ]; do shift; done; echo any > "${2%/*}/file.mp4"`, "")
	mgr.cfg.GalleryDLBin = filepath.Join(t.TempDir(), "gallery-dl")
	writeTool(t, mgr.cfg.GalleryDLBin, `while [ "$1" != -D ]; do shift; done
case $4 in
*"== ['gone.mp4']" | *"== 0"*) ;;
*"== ['here.mp4']") echo here > "$2/a.mp4" ;;
*) echo "gallery-dl takes any file"; exit 1 ;;
esac`)
	src := store.Source{Platform: store.PlatformGeneric, Extractor: store.ExtractorGalleryDL}
	for _, link := range []string{entry.RemoteMediaURL, "ytdl:" + entry.SourceURL} {
		entry.RemoteMediaURL = link
		if _, err := mgr.downloadFromPost(t.Context(), src, entry.item(), t.TempDir()); !errors.Is(err, errLinkExpired) {
			t.Errorf("downloading %s = %v, want errLinkExpired", link, err)
		}
	}
	entry.SourceItemID, entry.RemoteMediaURL = "skeb 5", "https://cdn.test/here.mp4?t=1"
	file, err := mgr.downloadFromPost(t.Context(), src, entry.withFile(entry.RemoteMediaURL).item(), t.TempDir())
	if err != nil || filepath.Base(file.Path) != "a.mp4" {
		t.Errorf("downloading the file that the post has = %+v, %v", file, err)
	}
}

// Pixiv has no address of the work, only those of its pages, and gallery-dl takes
// each for the whole work.
func TestPagesOfOneWork(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden) // as it isn't the site that asks
	}))
	defer site.Close()
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://pixiv.test/users/1", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
	r.mgr.incrementalStopPosts = 100
	// gallery-dl lists the pages in $1, and saves those in $2 that pass the filter.
	tool := func(listed, saved string) string {
		return `path=img-original/img/2026/01/02/03/04/05/123_p
while [ $# -gt 0 ]; do
  case $1 in
  *--dump-json*) json=1 ;;
  *-metadata=sift_address | metadata-*=sift_address | skip=enumerate) options=$options. ;;
  --filter) filter=$2 ;;
  -D) dir=$2 ;;
  esac
  shift
done
if [ -n "$json" ]; then
  for n in ` + listed + `; do
    echo '[3, "` + site.URL + `/'$path$n'.jpg", {"category": "pixiv", "id": 123, "num": '$n', "extension": "jpg", "title": "page '$n'"}]'
  done
  exit
fi
[ "$options" = ... ] || exit 1
for n in ` + saved + `; do
  case $filter in "" | *"== '123_p$n'") printf "%0$((n+5))d" $n > "$dir/123_p$n.jpg" ;; esac
done
`
	}
	job, _ := r.pull(tool("0 1 2", "0 1 2"))
	if job.Discovered != 3 || job.ErrorMessage != "" {
		t.Errorf("pull: %s (%s)", job.Message, job.ErrorMessage)
	}
	for n, want := range []string{"00000", "000001", "0000002"} {
		item := r.allItems(store.StatusPending)[fmt.Sprintf("123_p%d.jpg", n)]
		if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || string(got) != want {
			t.Errorf("page %d has %q (%v), want %q", n, got, err, want)
		}
	}
	if rejected, err := r.st.ListRejected(t.Context(), "", 0); err != nil || len(rejected) > 0 {
		t.Errorf("rejected %+v (%v)", rejected, err)
	}

	// A page that gallery-dl doesn't get isn't replaced by another one.
	job, _ = r.pull(tool("0 1 2 3", "0 1 2"))
	if job.Discovered != 0 || !strings.Contains(job.ErrorMessage, errLinkExpired.Error()) || len(r.allItems()) != 3 {
		t.Errorf("pull without page 3: %s (%s), %d items", job.Message, job.ErrorMessage, len(r.allItems()))
	}
	if job, _ = r.pull(tool("0 1 2 3", "0 1 2 3")); job.Discovered != 1 || job.ErrorMessage != "" {
		t.Errorf("pull with page 3: %s (%s)", job.Message, job.ErrorMessage)
	}
}

func TestPostFiles(t *testing.T) {
	entry := func(id, file string) DiscoveredEntry {
		return DiscoveredEntry{Platform: store.PlatformGeneric, SourceItemID: id, RemoteMediaURL: "https://cdn.test/" + file}
	}
	broken := errors.New("broken")
	for _, c := range []struct {
		stopAt int
		err    error
		want   int // entries passed on
	}{{0, nil, 4}, {1, ErrStopDiscovery, 1}, {2, ErrStopDiscovery, 2}, {4, ErrStopDiscovery, 4}, {2, broken, 2}, {4, broken, 4}} {
		var got []string
		files := postFiles{onEntry: func(e DiscoveredEntry) error {
			if got = append(got, e.SourceItemID); len(got) == c.stopAt {
				return c.err
			}
			return nil
		}}
		var err error
		for _, e := range []DiscoveredEntry{entry("a", "1"), entry("b", "2"), entry("b", "3"), entry("c", "4")} {
			if err = files.add(e); err != nil {
				break
			}
		}
		// A listing that was stopped has nothing left to pass on.
		if last := files.flush(); err == nil {
			err = last
		} else if last != nil {
			t.Errorf("stopped at %d, and then %v", c.stopAt, last)
		}
		if !errors.Is(err, c.err) || len(got) != c.want {
			t.Errorf("stopped at %d: %q, %v", c.stopAt, got, err)
		}
	}

	// yt-dlp and TikTok give each video its own ID, but not always the same link.
	video := func(site, extractor, link string) DiscoveredEntry {
		return DiscoveredEntry{Platform: store.PlatformGeneric, Site: site, Extractor: extractor, SourceItemID: site + " 5", RemoteMediaURL: link}
	}
	for _, c := range []struct {
		files [2]DiscoveredEntry
		apart bool
	}{
		{[2]DiscoveredEntry{video("vimeo", "Vimeo", "ytdl:https://cdn.test/1"), video("vimeo", "Vimeo", "ytdl:https://cdn.test/2")}, false},
		{[2]DiscoveredEntry{video("tiktok", "", "https://cdn.test/1/5.mp4"), video("tiktok", "", "https://cdn.test/2/5.jpg")}, false},
		{[2]DiscoveredEntry{video("art", "", "ytdl:https://cdn.test/1.m3u8"), video("art", "", "ytdl:https://cdn.test/2.m3u8")}, true},
		{[2]DiscoveredEntry{video("art", "", "https://a.test/1.mp4?t=1"), video("art", "", "https://b.test/1.mp4?t=2")}, false},
	} {
		var ids []string
		files := postFiles{onEntry: func(e DiscoveredEntry) error { ids = append(ids, e.SourceItemID); return nil }}
		if err := errors.Join(files.add(c.files[0]), files.add(c.files[1]), files.flush()); err != nil || len(ids) != 2 || (ids[0] != ids[1]) != c.apart || strings.Contains(ids[0], "#") != c.apart {
			t.Errorf("IDs = %q (%v), want them apart: %v", ids, err, c.apart)
		}
	}
}

// A listing can have posts with several files and pages with several videos. What
// is new on top of either is queued, and nothing comes back.
func TestNewFileAndNewVideo(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/list", Extractor: store.ExtractorGalleryDL})
	r.mgr.incrementalStopPosts = 100
	list := func(files, videos []string) string {
		var lines []string
		for _, file := range files {
			lines = append(lines, fmt.Sprintf(`[3, "https://cdn.test/f/%s.mp4", {"title": %[1]q, "category": "art", "id": 5, "post_url": "https://art.test/5", "extension": "mp4"}]`, file))
		}
		for i, video := range videos {
			lines = append(lines, fmt.Sprintf(`[3, "ytdl:https://a.test/clips", {"title": %[1]q, "id": %[1]q, "category": "ytdl-bbc", "extractor_key": "BBC", "webpage_url": "https://a.test/clips", "playlist_webpage_url": "https://a.test/clips", "playlist_index": %d}]`, video, i+1))
		}
		return listing(lines...)
	}
	for i, c := range []struct {
		files, videos []string
		want          int
	}{
		{[]string{"f1", "f2"}, []string{"v1", "v2"}, 4},
		{[]string{"f1", "f2"}, []string{"v1", "v2"}, 0},
		{[]string{"f0", "f1", "f2"}, []string{"v0", "v1", "v2"}, 2},
		{[]string{"f0", "f1", "f2"}, []string{"v0", "v1", "v2"}, 0},
		{[]string{"f2"}, []string{"v2"}, 0},
	} {
		if job, _ := r.pull(list(c.files, c.videos)); job.Discovered != c.want || job.ErrorMessage != "" {
			t.Errorf("pull %d: %s (%s), want %d queued", i+1, job.Message, job.ErrorMessage, c.want)
		}
		if i > 0 {
			continue
		}
		items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Title == "f1" || item.Title == "v1" {
				if err := r.mgr.RejectItem(t.Context(), item.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
