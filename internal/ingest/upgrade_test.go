package ingest

import (
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// numberedVideos is a yt-dlp that lists $LISTING and downloads files that say
// which video of which page they are.
const numberedVideos = `for page; do :; done
while [ $# -gt 0 ]; do
  case $1 in
  --playlist-items) n=$2 ;;
  --dump-json) exec cat "$LISTING" ;;
  -o) dir=${2%/*} ;;
  esac
  shift
done
printf "video $n of $page" > "$dir/file.mp4"
`

const (
	// release0111 is a database of sift 0.11.1, with the listings it was made from.
	release0111 = "testdata/v0.11.1/"
	// release0112 is a database of sift 0.11.2, with its media folder.
	release0112 = "testdata/v0.11.2/"
)

// upgraded opens a copy of the library of a release. gallery-dl downloads
// "picture <address>" or, for a file of a post, "file <number> of <address>". The edits
// are SQL to run before the upgrade.
func upgraded(t *testing.T, release string, edits ...string) *pullRig {
	t.Helper()
	dir := t.TempDir()
	dump, err := os.ReadFile(release + "sift.sql")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sift.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), string(dump)+strings.Join(edits, ";"))
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}

	r := &pullRig{t: t}
	if r.st, err = store.Open(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.st.Close() })
	cfg := config.Config{
		MediaDir: filepath.Join(dir, "media"), CookiesFromBrowser: "none", Workers: 1,
		YTDLPBin: filepath.Join(dir, "yt-dlp"), GalleryDLBin: filepath.Join(dir, "gallery-dl"), FFmpegBin: "missing", FFprobeBin: "missing",
	}
	if err := os.CopyFS(cfg.MediaDir, os.DirFS(release+"media")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := media.EnsureLayout(cfg.MediaDir); err != nil {
		t.Fatal(err)
	}
	writeTool(t, cfg.YTDLPBin, numberedVideos)
	writeTool(t, cfg.GalleryDLBin, `for page; do :; done
file=${page%%\?*} file=${file##*/} file=${file%.*}
while [ $# -gt 0 ]; do
  case $1 in
  --filter) case $2 in "str("*"== '$file'") ;; *) n=${2#*== } n=${n%% *} ;; esac ;;
  -D) dir=$2 ;;
  esac
  shift
done
if [ -z "$dir" ]; then
  sed "s/VISIT/$$/g" "$LISTING"
  [ ! -e "$LISTING.later" ] || mv "$LISTING.later" "$LISTING"
  exit
fi
case $page in
*.jpg* | *.png) printf "${n:+file $n of }picture $page" > "$dir/file.jpg" ;;
*) printf "file $n of $page" > "$dir/file.mp4" ;;
esac
`)
	r.mgr = NewManager(r.st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.mgr.Start(t.Context())
	t.Cleanup(r.mgr.Stop)
	return r
}

func (r *pullRig) rejected() map[string]store.RejectedSource {
	r.t.Helper()
	list, _, err := r.st.ListRejectedFiltered(r.t.Context(), store.RejectedFilter{})
	if err != nil {
		r.t.Fatal(err)
	}
	byTitle := map[string]store.RejectedSource{}
	for _, rej := range list {
		byTitle[stripAutoRejectPrefix(rej.Title)] = rej
	}
	return byTitle
}

// Items saved with an address that lacked parameters are recognized, and what
// was taken for them is found.
func TestUpgradeFrom0111(t *testing.T) {
	r := upgraded(t, release0111)
	items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ id, address string }
	saved := map[string]key{}
	for _, item := range items {
		saved[item.Title] = key{item.SourceItemID, item.CanonicalURL}
	}
	for title, rej := range r.rejected() {
		saved[title] = key{rej.SourceItemID, rej.CanonicalURL}
	}

	// Everything in the listings has the ID and the address it would get now.
	hidden := []string{"Photo 2", "Video 2", "Video without a number"}
	listings := []string{"old", "list", "copies", "album", "x", "same"} // of sources 1 to 6
	for _, name := range listings {
		lines, err := os.ReadFile(release0111 + name + ".jsonl")
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(lines)) {
			var entry DiscoveredEntry
			var ok bool
			switch {
			case line[0] == '{':
				entry, ok = parseYTDLPLine([]byte(line), store.PlatformGeneric, PullTarget{})
			case name == "x":
				entry, ok = decodeGalleryDLEvent([]byte(line), store.PlatformTwitter, "", "")
			default:
				entry, ok = decodeGalleryDLEvent([]byte(line), store.PlatformGeneric, "", "")
			}
			if !ok {
				t.Fatalf("not read: %s", line)
			}
			got, isSaved := saved[entry.Title]
			if isSaved == slices.Contains(hidden, entry.Title) {
				t.Errorf("%s: saved is %v", entry.Title, isSaved)
			}
			want := key{entry.SourceItemID, entry.CanonicalURL}
			if old := entry.oldIDs(); len(old) > 0 { // see TestUpgradeSites
				want.id = old[0]
			}
			if name == "old" { // 0.7.0 made other IDs, so those are only known by their address
				want.id = got.id
			}
			if isSaved && got != want {
				t.Errorf("%s is %+v, want %+v", entry.Title, got, want)
			}
		}
	}

	for i, want := range [][]string{hidden, nil} {
		before, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for n, name := range listings {
			listing, err := filepath.Abs(release0111 + name + ".jsonl")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LISTING", listing)
			r.src.ID = int64(n + 1)
			id, err := r.mgr.EnqueuePullSourceFull(t.Context(), r.src.ID)
			if err != nil {
				t.Fatal(err)
			}
			if job, _ := r.finish(id); job.Status != store.JobCompleted || job.ErrorMessage != "" {
				t.Errorf("pulling %s: %s (%s)", name, job.Message, job.ErrorMessage)
			}
		}
		after, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var added []string
		for _, item := range after {
			if !slices.ContainsFunc(before, func(old store.Item) bool { return old.ID == item.ID }) {
				added = append(added, item.Title)
			}
		}
		slices.Sort(added)
		if !slices.Equal(added, want) {
			t.Errorf("pull %d added %q, want %q", i+1, added, want)
		}
	}
}

// A source goes on with the address it had, also when it is saved again. What it
// found there would come back under another address.
func TestUpgradeSourceAddress(t *testing.T) {
	r := upgraded(t, release0111)
	src, err := r.st.GetSource(t.Context(), 7) // typed as a.test/search?s=cats&t=5
	if err != nil {
		t.Fatal(err)
	}
	if err := SetSourceInput(&src, src.Label); err != nil || src.InputURL != "https://a.test/search" {
		t.Errorf("the source lists %s (%v)", src.InputURL, err)
	}
}

// Outside sift, SQLite leaves what refers to a deleted row as it is. That must
// not keep sift from starting.
func TestUpgradeWithoutSource(t *testing.T) {
	if got := len(upgraded(t, release0111, "DELETE FROM sources WHERE id = 2").rejected()); got != 6 {
		t.Errorf("%d items are rejected, want 6", got)
	}
}

// What was rejected before the upgrade can be restored, even after the creator
// was deleted and added again, which only leaves the rejected list.
func TestUpgradeRestores(t *testing.T) {
	const clips, pair = "https://a.test/clips/?si=x&page=2#top", "https://a.test/pair?s=9"
	want := map[string]string{
		"Clip 2":  "video 2 of " + clips,
		"Pair 2":  "video 2 of " + pair, // the rest was rejected on arrival
		"Same 2":  "picture https://c.test/a/2.jpg?s=2",
		"Same 4":  "file 2 of https://c.test/post/8",
		"Photo 1": "picture https://b.test/photo.jpg?s=1",
	}
	t.Run("renamed creator", func(t *testing.T) {
		r := upgraded(t, release0111)
		if err := r.st.UpdateCreator(t.Context(), 1, "Renamed", "", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.st.CreateCreator(t.Context(), "Other", "", nil); err != nil {
			t.Fatal(err)
		}
		rejected := r.rejected()
		for title, file := range want {
			if item := r.restores(rejected[title].ID, file); item.CreatorName != "Renamed" {
				t.Errorf("%s went to %s", title, item.CreatorName)
			}
		}
		// 0.11.1 restored this one without its link, which failed.
		items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Query: "Pair 3"})
		if err != nil || len(items) != 1 || items[0].Status != store.StatusFailed {
			t.Fatalf("items = %+v, %v", items, err)
		}
		if _, err := r.mgr.ApproveItem(t.Context(), items[0].ID, nil, false); err != nil {
			t.Fatal(err)
		}
		r.gets(items[0], "video 3 of "+pair)
	})
	t.Run("new creator", func(t *testing.T) {
		r := upgraded(t, release0111)
		if err := r.mgr.DeleteCreator(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Other", "Demo"} {
			if _, err := r.st.CreateCreator(t.Context(), name, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		rejected := r.rejected()
		for title, file := range want {
			if item := r.restores(rejected[title].ID, file); item.CreatorName != "Demo" {
				t.Errorf("%s went to %s", title, item.CreatorName)
			}
		}
	})
}

// Items of a queue keep the files they have, also under their old names. An item
// whose file was replaced by another one's, or is a web page, gets its own.
func TestUpgradeFrom0112(t *testing.T) {
	r := upgraded(t, release0112)
	list := func() map[string]store.Item {
		t.Helper()
		items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
		if err != nil {
			t.Fatal(err)
		}
		byTitle := map[string]store.Item{}
		for _, item := range items {
			byTitle[item.Title] = item
		}
		return byTitle
	}
	ownFile := func(item store.Item) {
		t.Helper()
		if sum, err := media.FileSHA256(r.mgr.LocalFile(item)); err != nil || sum != item.ContentSHA256 {
			t.Errorf("%s (%s) has the file %s: %v", item.Title, item.Status, sum, err)
		}
	}

	items := list()
	for _, title := range []string{"Two", "Alone", "Short", "Kept"} {
		ownFile(items[title])
	}
	if file := r.mgr.LocalFile(items["One"]); file != "" {
		t.Errorf("One has the file of Two: %s", file)
	}
	if one, two := r.mgr.ThumbFile(items["Clip 1"]), r.mgr.ThumbFile(items["Clip 2"]); one != "" || two == "" {
		t.Errorf("the thumbnails of the clips are %q and %q, want only the second one's", one, two)
	}

	kept := items["Kept"].LibraryPath
	for _, title := range []string{"One", "Two", "Alone", "Short", "Page"} {
		if _, err := r.mgr.ApproveItem(t.Context(), items[title].ID, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	r.gets(items["One"], "picture "+items["One"].SourceURL)
	r.gets(items["Page"], "file 1 of picture "+items["Page"].SourceURL)
	items = list()
	for _, title := range []string{"Two", "Alone", "Short", "Kept"} {
		if ownFile(items[title]); items[title].Status != store.StatusApproved {
			t.Errorf("%s is %s", title, items[title].Status)
		}
	}
	if items["Kept"].LibraryPath != kept {
		t.Errorf("a file of the library went from %s to %s", kept, items["Kept"].LibraryPath)
	}
	if left := filesIn(t, r.mgr, "staging"); len(left) > 0 {
		t.Errorf("left in staging: %v", left)
	}
}

// Files that items of the library share stay until the last one is gone.
func TestUpgradeSharedLibraryFile(t *testing.T) {
	r := upgraded(t, release0112,
		`UPDATE items SET (status, library_path, thumb_path, staged_path) =
			(SELECT status, library_path, thumb_path, '' FROM items WHERE title = 'Kept') WHERE title = 'Short'`,
		`UPDATE items SET status = 'approved', library_path = 'library/clip.mp4' WHERE title = 'Clip 1'`)
	items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Sort: "id"})
	if err != nil {
		t.Fatal(err)
	}
	find := func(title string) store.Item {
		return items[slices.IndexFunc(items, func(item store.Item) bool { return item.Title == title })]
	}
	file, thumb := r.mgr.LocalFile(find("Kept")), r.mgr.ThumbFile(find("Clip 1"))
	if file == "" || r.mgr.LocalFile(find("Short")) != file || thumb == "" || r.mgr.ThumbFile(find("Clip 2")) != thumb {
		t.Fatalf("the upgrade changed what the library has: %+v", items)
	}
	for _, step := range []struct {
		remove, file string
		stays        bool
	}{
		{"Short", file, true}, {"Kept", file, false},
		{"Clip 2", thumb, true}, {"Clip 1", thumb, false},
	} {
		if err := r.mgr.RejectItem(t.Context(), find(step.remove).ID); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(step.file); (err == nil) != step.stays {
			t.Errorf("after %s was removed: %v, want the file to stay: %v", step.remove, err, step.stays)
		}
	}
}

// restores restores a rejected item and checks the file it gets.
func (r *pullRig) restores(rejectedID int64, want string) store.Item {
	r.t.Helper()
	item, err := r.mgr.ApproveRejectedSource(r.t.Context(), rejectedID, nil, false)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.gets(item, want)
}

// downloaded waits for the download of an item, which can fail.
func (r *pullRig) downloaded(item store.Item) store.Item {
	r.t.Helper()
	waitUntil(r.t, 5*time.Second, func() bool {
		var err error
		if item, err = r.st.GetItem(r.t.Context(), item.ID); err != nil {
			r.t.Fatal(err)
		}
		return item.Status != store.StatusDownloading
	})
	return item
}

// gets waits for the download of an item and checks its file.
func (r *pullRig) gets(item store.Item, want string) store.Item {
	r.t.Helper()
	item = r.downloaded(item)
	if item.Status != store.StatusApproved {
		r.t.Errorf("%s is %s (%s)", item.Title, item.Status, item.ErrorMessage)
	} else if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || string(got) != want {
		r.t.Errorf("%s got %q (%v), want %q", item.Title, got, err, want)
	}
	return item
}

// On a site that sift doesn't know, any parameter can tell two videos apart.
func TestVideosApartByParameter(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/list"})
	const listing = `echo '{"id":"watch","extractor_key":"Generic","webpage_url":"https://a.test/watch?s=1"}'
echo '{"id":"watch","extractor_key":"Generic","webpage_url":"https://a.test/watch?s=2&utm_source=feed"}'
`
	for i, want := range []int{2, 0} {
		if job, _ := r.pull(listing); job.Discovered != want {
			t.Errorf("pull %d: %s, want %d queued", i+1, job.Message, want)
		}
	}
}

// A copy rejected on arrival leaves no item. Its rejection has to know all it
// takes to download that video again, with the account of its source.
func TestRestoreCopyRejectedOnArrival(t *testing.T) {
	cookies := filepath.Join(t.TempDir(), "cookies.txt")
	if err := os.WriteFile(cookies, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := newPullRig(t, store.Source{
		Platform: store.PlatformGeneric, InputURL: "https://a.test/list", StageVideos: true, CookiesFile: cookies,
	})
	const same = `case "$*" in
*--dump-json*)
  for n in 1 2; do
    echo '{"id":"clips-'$n'","title":"Clip '$n'","extractor_key":"HTML5MediaEmbed","webpage_url":"https://a.test/clips?t=5","playlist_index":'$n',"playlist_webpage_url":"https://a.test/clips?t=5"}'
  done
  exit ;;
esac
while [ "$1" != -o ]; do shift; done
echo same > "${2%/*}/file.mp4"
`
	if job, _ := r.pull(same); job.Discovered != 1 || job.Skipped != 1 {
		t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
	}
	rejected, err := r.st.ListRejected(t.Context(), "", 0)
	if err != nil || len(rejected) != 1 {
		t.Fatalf("rejected = %+v, %v", rejected, err)
	}

	// Its creator can have another name by now, and not be the only one.
	if err := r.st.UpdateCreator(t.Context(), r.src.CreatorID, "Renamed", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.CreateCreator(t.Context(), "Other", "", nil); err != nil {
		t.Fatal(err)
	}
	writeTool(t, r.tool, `case "$*" in *"--cookies `+cookies+`"*) ;; *) echo "log in first"; exit 1 ;; esac
`+numberedVideos)
	if item := r.restores(rejected[0].ID, "video 2 of https://a.test/clips?t=5"); item.CreatorID != r.src.CreatorID || item.Title != "Clip 2" {
		t.Errorf("restored as %+v", item)
	}
}

// The source can be deleted while it is pulled.
func TestRejectWithoutSource(t *testing.T) {
	r := youtubeRig(t)
	rej := store.RejectedSource{Platform: store.PlatformGeneric, SourceItemID: "a", CreatorID: r.src.CreatorID, SourceID: r.src.ID, CreatorName: "old name"}
	if err := r.st.DeleteSource(t.Context(), r.src.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.st.RecordRejectedSource(t.Context(), rej); err != nil {
		t.Fatal(err)
	}
	if got := r.rejected()[""]; got.CreatorID != r.src.CreatorID || got.SourceID != 0 {
		t.Errorf("rejected = %+v", got)
	}
}

// upgradedSites opens the library of 0.11.2 with posts of several sites added.
func upgradedSites(t *testing.T, edits ...string) *pullRig {
	t.Helper()
	sites, err := os.ReadFile(release0112 + "sites.sql")
	if err != nil {
		t.Fatal(err)
	}
	return upgraded(t, release0112, append([]string{string(sites)}, edits...)...)
}

// The IDs of 0.11.2 lacked the site. What it saved or rejected is recognized if
// the post is from the same site, and keeps its ID, which its file is named after.
func TestUpgradeSites(t *testing.T) {
	feed := store.Source{ID: 2, CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://a.test/feed"}
	link := store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://vimeo.com/12345"} // pasted by hand
	gallery := store.Source{ID: 3, CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://gallery.test/gallery", Extractor: store.ExtractorGalleryDL}
	gone := store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://gone.test/gone", Extractor: store.ExtractorGalleryDL}
	other := store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://other.test/list", Extractor: store.ExtractorGalleryDL}
	const noLinks = "UPDATE items SET source_url = '', canonical_url = ''; UPDATE rejected_sources SET source_url = '', canonical_url = '';"
	const onlyRejected = "DELETE FROM items WHERE status = 'rejected';" // as with a deleted creator
	const noExtension = `UPDATE items SET source_url = 'https://cdn1.files.test/' || id, canonical_url = 'https://cdn1.files.test/' || id, remote_media_url = 'https://cdn1.files.test/' || id WHERE media_type = 'image';
		UPDATE rejected_sources SET source_url = 'https://cdn1.files.test/' || id, canonical_url = 'https://cdn1.files.test/' || id, remote_media_url = 'https://cdn1.files.test/' || id WHERE media_type = 'image';`
	const noSources = "DELETE FROM sources; UPDATE items SET source_id = NULL; UPDATE rejected_sources SET source_id = NULL;"

	for _, c := range []struct {
		name, edit string
		src        store.Source
		line       string
		known      bool
	}{
		{"embedded player", "", feed, `{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, true},
		{"short link", "", feed, `{"id":"x8abc","extractor_key":"Dailymotion","webpage_url":"https://www.dailymotion.com/video/x8abc"}`, true},
		{"mobile page", "", feed, `{"id":"900","extractor_key":"TwitchVod","webpage_url":"https://www.twitch.tv/videos/900"}`, true},
		{"no page", "", feed, `{"id":"7","extractor_key":"WSJ","webpage_url":"https://www.wsj.com/video/7"}`, true},
		{"in the library", "", feed, `{"id":"321","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/321"}`, true},
		{"video on another site", "", feed, `{"id":"12345","extractor_key":"Other","webpage_url":"https://other.test/v/12345"}`, false},
		{"rejected on another site", "", feed, `{"id":"7","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/7"}`, false},
		{"without its source", noSources, link, `{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, true},
		{"video without a link", noLinks, store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://www.a.test/feed?page=2"},
			`{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, true},
		{"video without a link, elsewhere", noLinks, store.Source{CreatorID: 1, Platform: store.PlatformGeneric, InputURL: "https://b.test/feed"},
			`{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, false},
		{"rejected, without the item", onlyRejected, feed, `{"id":"x8abc","extractor_key":"Dailymotion","webpage_url":"https://www.dailymotion.com/video/x8abc"}`, true},
		{"rejected on another site, without the item", onlyRejected, feed, `{"id":"7","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/7"}`, false},
		{"with only the canonical link", "UPDATE items SET source_url = ''; UPDATE rejected_sources SET source_url = '';", link,
			`{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, true},
		{"rejected, with only the canonical link", onlyRejected + "UPDATE rejected_sources SET source_url = '';", link,
			`{"id":"x8abc","extractor_key":"Dailymotion","webpage_url":"https://www.dailymotion.com/video/x8abc"}`, true},
		{"no telling where from", noLinks + noSources, link, `{"id":"12345","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}`, false},

		// Without the address of the post, its source says which site it is from.
		{"file on another host", "", gallery, `[3, "https://new-cdn.test/9.jpg", {"category": "art", "id": 55, "num": 1, "extension": "jpg"}]`, true},
		{"rejected file on another host", "", gallery, `[3, "https://new-cdn.test/9.jpg", {"category": "art", "id": 55, "num": 2, "extension": "jpg"}]`, true},
		{"rejected file on another host, without the item", onlyRejected, gallery, `[3, "https://new-cdn.test/9.jpg", {"category": "art", "id": 55, "num": 2, "extension": "jpg"}]`, true},
		{"file without an extension", noExtension, gallery, `[3, "https://new-cdn.test/9", {"category": "art", "id": 55, "num": 1, "extension": "jpg"}]`, true},
		{"rejected file without an extension", noExtension + onlyRejected, gallery, `[3, "https://new-cdn.test/9", {"category": "art", "id": 55, "num": 2, "extension": "jpg"}]`, true},
		{"another file of the post", "", gallery, `[3, "https://cdn1.files.test/t1/58.mp4", {"category": "art", "id": 55, "num": 3, "extension": "mp4"}]`, false},
		{"post with another address", "", gallery, `[3, "https://new-cdn.test/9.mp4", {"category": "art", "post_url": "https://www.gallery.test/p/57", "id": 57, "num": 1, "extension": "mp4"}]`, true},
		{"file on another site", "", other, `[3, "https://cdn1.files.test/other/1.mp4", {"category": "other", "id": 55, "num": 1, "extension": "mp4"}]`, false},
		{"post on another site", "", other, `[3, "https://cdn.other.test/1.mp4", {"category": "other", "post_url": "https://other.test/57", "id": 57, "num": 1, "extension": "mp4"}]`, false},
		{"file without a link", noLinks, gallery, `[3, "https://cdn1.files.test/t2/55.jpg", {"category": "art", "id": 55, "num": 1, "extension": "jpg"}]`, true},

		// The source of these is deleted, and added again.
		{"file on another server", "", gone, `[3, "https://s12.gone.test/b/70.jpg", {"category": "old", "id": 70, "extension": "jpg"}]`, true},
		{"rejected file on another server", "", gone, `[3, "https://s12.gone.test/b/71.jpg", {"category": "old", "id": 71, "extension": "jpg"}]`, true},
		{"file of another deleted source", "", other, `[3, "https://s1.other.test/a/70.mp4", {"category": "other", "id": 70, "extension": "mp4"}]`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := upgradedSites(t, c.edit)
			var entry DiscoveredEntry
			var ok bool
			if c.line[0] == '{' {
				entry, ok = parseYTDLPLine([]byte(c.line), store.PlatformGeneric, PullTarget{URL: c.src.InputURL})
			} else {
				entry, ok = decodeGalleryDLEvent([]byte(c.line), store.PlatformGeneric, c.src.InputURL, "")
			}
			if !ok {
				t.Fatalf("not read: %s", c.line)
			}
			if entry.MediaType == store.MediaImage && !c.known {
				t.Fatal("this would download a picture")
			}
			for i, want := range []bool{c.known, true} {
				if res, err := r.mgr.ingestDiscovered(t.Context(), c.src, entry); err != nil || res.alreadyTracked != want || res.added == want {
					t.Errorf("pull %d: %+v (%v), want known = %v", i+1, res, err, want)
				}
			}
		})
	}

	t.Run("pulls", func(t *testing.T) {
		r := upgradedSites(t)
		// The site moved these since. "Kept" has no ID but its address.
		moved := filepath.Join(t.TempDir(), "listing")
		if err := os.WriteFile(moved, []byte(`[3, "http://files.test/77.png", {"title": "Short", "category": "walks", "id": 77, "num": 1, "extension": "png", "post_url": "https://www.a.test/p/77"}]
[3, "http://files.test/9.png", {"title": "Page", "category": "walks", "id": 9, "num": 1, "extension": "png"}]
[3, "http://a.test/galleries/2026/pictures-of-the-first-walk-through-the-old-town/kept.png", {"title": "Kept", "category": "walks", "extension": "png"}]
`), 0o600); err != nil {
			t.Fatal(err)
		}
		for id, listing := range map[int64]string{1: moved, 2: release0112 + "feed.jsonl", 3: release0112 + "gallery.jsonl"} {
			listing, err := filepath.Abs(listing)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LISTING", listing)
			r.src.ID = id
			job, err := r.mgr.EnqueuePullSourceFull(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if job, _ := r.finish(job); job.Discovered != 0 || job.Skipped < 3 || job.ErrorMessage != "" {
				t.Errorf("pulling %s: %s (%s)", listing, job.Message, job.ErrorMessage)
			}
		}

		// Files are named after the ID that the item has.
		items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, item := range items {
			if item.Title == "Short" {
				if item, err = r.mgr.ApproveItem(t.Context(), item.ID, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			files[item.Title] = item.LibraryPath
		}
		for title, want := range map[string]string{
			"Short":      "library/demo/generic/image/undated_77_1_Short.png",
			"In library": "library/demo/generic/video/undated_321_In_library.mp4",
			"Kept":       "library/demo/generic/image/undated_http_a.test_galleries_2026_pictures-of-the-first-walk-through-th_Kept.png",
		} {
			if files[title] != want {
				t.Errorf("%s is at %q, want %q", title, files[title], want)
			}
		}
	})
}

// An item with an ID of 0.11.2 still finds its own file at the address of its
// post, also when the site has a new link to it. Its preview is never one of
// another site's post with the same number.
func TestOldIDFindsItsFile(t *testing.T) {
	r := upgradedSites(t, `UPDATE items SET source_url = 'https://gallery.test/post/55', canonical_url = 'https://gallery.test/post/55#2' WHERE title = 'Picture 2';
		UPDATE rejected_sources SET source_url = 'https://gallery.test/post/55', canonical_url = 'https://gallery.test/post/55#2' WHERE title = 'Picture 2'`)
	listing := filepath.Join(t.TempDir(), "listing")
	if err := os.WriteFile(listing, []byte(`[3, "https://cdn9.files.test/1.jpg", {"category": "art", "id": 55, "num": 1, "extension": "jpg", "post_url": "https://gallery.test/post/55"}]
[3, "https://cdn9.files.test/2.jpg", {"category": "art", "id": 55, "num": 2, "extension": "jpg", "post_url": "https://gallery.test/post/55"}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LISTING", listing)
	rej := r.rejected()["Picture 2"]
	if err := r.mgr.resolvePostPreviews(t.Context(), rej); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID); !ok || got.RemoteMediaURL != "https://cdn9.files.test/2.jpg" {
		t.Errorf("preview = %+v", got)
	}
	if got, ok := r.mgr.getCachedPreview("https://other.test/post/55", rej.SourceItemID); ok {
		t.Errorf("another site's post has the preview %+v", got)
	}
	src, err := r.st.GetSource(t.Context(), 3)
	if err != nil {
		t.Fatal(err)
	}
	item := store.Item{Platform: rej.Platform, SourceItemID: rej.SourceItemID, SourceURL: rej.SourceURL, CanonicalURL: rej.CanonicalURL}
	for _, id := range []string{"55_2", "art 55_2"} {
		item.SourceItemID = id
		if got := r.mgr.freshMediaURL(t.Context(), src, item); got != "https://cdn9.files.test/2.jpg" {
			t.Errorf("new link of %s = %q", id, got)
		}
	}
}
