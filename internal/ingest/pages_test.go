package ingest

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/store"
)

// videosByID is a yt-dlp that lists $LISTING, and otherwise takes the videos that
// --playlist-items and --match-filters leave of it. It names the video in the file
// it downloads and in the address to play. The ID of the list is the last part of
// its address. With --no-playlist, only $LEAD is there, if that is set. Any other
// page is a single video, which has no number. A video with the address of a file
// is named after that. VISIT in the listing is something else every time.
// $LISTING.later replaces the listing after the first time.
const videosByID = `for page; do :; done
filters=\|
while [ $# -gt 0 ]; do
  case $1 in
  --flat-playlist) flat=1 ;;
  --playlist-items) n=${2##*,} ;; # 1,2 is for a list of one, which there is none of here
  --match-filters) filters="$filters$2|" ;;
  --no-playlist) lead=$LEAD ;;
  -o) dir=${2%/*} ;;
  esac
  shift
done
if [ -n "$flat" ]; then
  sed "s/VISIT/$$/g"';s/^\[3, "[^"]*", \(.*\)\]$/\1/' "$LISTING"
  [ ! -e "$LISTING.later" ] || mv "$LISTING.later" "$LISTING"
  exit
fi
found() {
  if [ -n "$dir" ]; then printf "video $1" > "$dir/file.mp4"; else echo '{"url":"https://cdn.a.test/'$1'"}'; fi
}
if ! grep -q "webpage_url\":\"$page\"" "$LISTING"; then
  id=${page##*/} id=${id%.*}
  case $filters in \| | *"|id=\"$id\"|"* | *'|!playlist_index|'*) found "$id" ;; esac
  exit
fi
while read -r line; do
  id=${line#*\"id\":\"} id=${id%%\"*} name=$id
  case $line in *'"url":"'*) name=${line#*\"url\":\"} name=${name%%\?*} name=${name%%\"*} name=${name##*/} name=${name%.*} ;; esac
  case $line in
  *playlist_index*) i=${line##*playlist_index\":} i=${i%%[!0-9]*} only= ;;
  *) i=$n only='!playlist_index' ;;
  esac
  [ -n "$lead" ] && if [ "$id" = "$lead" ]; then i=$n only=none; else continue; fi
  [ "$i" = "$n" ] || continue
  case $filters in
  \| | *"|id=\"$id\"|"* | *"|playlist_index=$i|"* | *"|playlist_index=$i & id=\"$id\"|"* | *"|${only:-playlist_id=\"${page##*/}\"}|"*) found "$name" ;;
  esac
done < "$LISTING"
`

const (
	showsPage = "https://a.test/shows" // which yt-dlp lists
	clipsPage = "https://a.test/clips" // which gallery-dl lists
)

// lists makes the page have these videos of its own, from top to bottom.
func (r *pullRig) lists(page string, ids ...string) {
	r.t.Helper()
	var out strings.Builder
	for i, id := range ids {
		meta := fmt.Sprintf(`{"id":"%s","title":"%[1]s","extractor_key":"%s","ext":"mp4","extension":null,"webpage_url":"%s","playlist_webpage_url":"%[3]s","playlist_index":%d}`,
			id, strings.TrimPrefix(page, "https://a.test/"), page, i+1)
		if page == clipsPage {
			meta = `[3, "ytdl:https://cdn.a.test/` + id + `.mp4", ` + meta + `]`
		}
		fmt.Fprintln(&out, meta)
	}
	path := filepath.Join(r.t.TempDir(), "listing")
	if err := os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.t.Setenv("LISTING", path)
}

// queues pulls a source and checks which videos that adds to the queue.
func (r *pullRig) queues(source int64, want ...string) {
	r.t.Helper()
	before := r.byID()
	id, err := r.mgr.EnqueuePullSourceFull(r.t.Context(), source)
	if err != nil {
		r.t.Fatal(err)
	}
	r.src.ID = source
	job, _ := r.finish(id)
	var got []string
	for id, item := range r.byID() {
		if _, ok := before[id]; !ok && item.Status == store.StatusPending {
			got = append(got, id)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || job.Discovered != len(want) || job.ErrorMessage != "" {
		r.t.Fatalf("the pull queued %v, want %v: %s (%s)", got, want, job.Message, job.ErrorMessage)
	}
}

// byID returns the items by the ID they have on their site.
func (r *pullRig) byID() map[string]store.Item {
	r.t.Helper()
	items, _, err := r.st.ListItems(r.t.Context(), store.ItemFilter{})
	if err != nil {
		r.t.Fatal(err)
	}
	byID := map[string]store.Item{}
	for _, item := range items {
		byID[item.SourceItemID[strings.LastIndex(item.SourceItemID, " ")+1:]] = item
	}
	return byID
}

// rejection returns what a video was rejected as.
func (r *pullRig) rejection(id string) int64 {
	r.t.Helper()
	for _, rej := range r.rejected() {
		if rej.SourceItemID[strings.LastIndex(rej.SourceItemID, " ")+1:] == id {
			return rej.ID
		}
	}
	r.t.Fatalf("%s isn't rejected", id)
	return 0
}

func (r *pullRig) approve(item store.Item) store.Item {
	r.t.Helper()
	if _, err := r.mgr.ApproveItem(r.t.Context(), item.ID, nil, false); err != nil {
		r.t.Fatal(err)
	}
	return item
}

// edit runs SQL on the open library.
func (r *pullRig) edit(query string) {
	r.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(filepath.Dir(r.mgr.cfg.MediaDir), "sift.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = db.ExecContext(r.t.Context(), query)
	if err := errors.Join(err, db.Close()); err != nil {
		r.t.Fatal(err)
	}
}

// pagesFrom opens a library with s1 in the queue, s2 approved and s3 rejected, as
// that release saved them from showsPage, and c1 rejected from clipsPage. The
// sources are 2 and 3.
func pagesFrom(t *testing.T, release string, edits ...string) *pullRig {
	t.Helper()
	pages, err := os.ReadFile(release0112 + "pages.sql")
	if err != nil {
		t.Fatal(err)
	}
	edits = append([]string{string(pages)}, edits...)
	if release != "0.11.2" {
		edits = append(edits, "DELETE FROM items WHERE source_id > 1; DELETE FROM rejected_sources WHERE source_id > 1")
	}
	r := upgraded(t, release0112, edits...)
	writeTool(t, r.mgr.cfg.YTDLPBin, videosByID)
	if release == "0.11.2" {
		return r
	}

	if release == "0.11.5" {
		// It saved the address of the page as the link.
		r.edit(`CREATE TRIGGER v0115 AFTER INSERT ON items WHEN new.remote_media_url LIKE '%#id=%'
			BEGIN UPDATE items SET remote_media_url = source_url WHERE id = new.id; END`)
		defer r.edit("DROP TRIGGER v0115")
	}
	reject := func(id string) {
		t.Helper()
		if err := r.mgr.RejectItem(t.Context(), r.byID()[id].ID); err != nil {
			t.Fatal(err)
		}
	}
	r.lists(showsPage, "s1", "s2", "s3")
	r.queues(2, "s1", "s2", "s3")
	r.gets(r.approve(r.byID()["s2"]), "video s2")
	reject("s3")
	r.lists(clipsPage, "c1")
	r.queues(3, "c1")
	reject("c1")
	return r
}

var releases = []string{"0.11.2", "0.11.5", "now"}

// A new video of a page is queued wherever it is, though it then has the address
// that another one was saved or rejected with. Those don't come back, and every
// item gets its own video.
func TestNewVideoOnPage(t *testing.T) {
	for _, release := range releases {
		// The new one is where s1, s2 or s3 was.
		for _, order := range []string{"new s1 s2 s3", "s3 new s1", "s2 s3 new s1"} {
			t.Run(release+", "+order, func(t *testing.T) {
				r := pagesFrom(t, release)
				r.lists(showsPage, strings.Fields(order)...)
				r.queues(2, "new")
				r.queues(2)

				items := r.byID()
				for _, id := range []string{"new", "s1"} {
					stream, err := r.mgr.ResolveStream(t.Context(), items[id].ID)
					if want := "https://cdn.a.test/" + id; err != nil || stream.Video.URL != want {
						t.Errorf("playing %s = %q, %v", id, stream.Video.URL, err)
					}
					r.gets(r.approve(items[id]), "video "+id)
				}
				r.restores(r.rejection("s3"), "video s3")
				r.queues(2)
			})
		}

		t.Run(release+", gallery-dl", func(t *testing.T) {
			r := pagesFrom(t, release)
			r.lists(clipsPage, "new", "c1")
			r.queues(3, "new")
			r.lists(clipsPage, "new", "c0", "c1")
			r.queues(3, "c0")
			r.queues(3)
			items := r.byID()
			for _, id := range []string{"new", "c0"} {
				r.gets(r.approve(items[id]), "video "+id)
			}
		})
	}
}

// If the page doesn't have an item's video anymore, the item doesn't get another
// one, also if its place is taken.
func TestVideoGoneFromPage(t *testing.T) {
	for _, release := range releases {
		for _, order := range []string{"s2", "new s2", "s2 new new2"} {
			t.Run(release+", "+order, func(t *testing.T) {
				r := pagesFrom(t, release)
				r.lists(showsPage, strings.Fields(order)...)
				item := r.byID()["s1"]
				if _, err := r.mgr.ResolveStream(t.Context(), item.ID); !errors.Is(err, errVideoGone) {
					t.Errorf("playing = %v", err)
				}
				restored, err := r.mgr.ApproveRejectedSource(t.Context(), r.rejection("s3"), nil, false)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range []store.Item{r.approve(item), restored} {
					if item = r.downloaded(item); item.Status != store.StatusFailed || !strings.Contains(item.ErrorMessage, errVideoGone.Error()) {
						t.Errorf("%s is %s (%s)", item.SourceItemID, item.Status, item.ErrorMessage)
					}
				}
			})
		}
	}
}

// Only a video of a page's own that has an ID of its site is marked. All that
// others have to go by is their address.
func TestVideosOfPage(t *testing.T) {
	const page = `"webpage_url":"https://a.test/shows","playlist_webpage_url":"https://a.test/shows","playlist_index":2`
	for _, c := range []struct{ name, line, id, link string }{
		{"video of a page", `{"id":"s 2","extractor_key":"Shows",` + page + `}`, "s 2", "ytdl:https://a.test/shows#id=s+2"},
		{"no ID of the site", `{"id":"shows-2","extractor_key":"HTML5MediaEmbed",` + page + `}`, "", "https://a.test/shows"},
		{"link", `{"id":"2","extractor_key":"Shows","webpage_url":"https://a.test/v/2","playlist_webpage_url":"https://a.test/shows","playlist_index":2}`, "", "https://a.test/v/2"},
		{"single video", `{"id":"2","extractor_key":"Shows","webpage_url":"https://a.test/shows"}`, "", "https://a.test/shows"},
		{"gallery-dl, file", `[3, "ytdl:https://cdn.a.test/2.mp4", {"id":"2","category":"ytdl","extractor_key":"Shows",` + page + `}]`, "2", "ytdl:https://cdn.a.test/2.mp4"},
		{"gallery-dl, page", `[3, "ytdl:https://a.test/shows", {"id":"2","category":"ytdl","extractor_key":"Shows",` + page + `}]`, "2", "ytdl:https://a.test/shows#id=2"},
		{"gallery-dl, no ID of the site", `[3, "ytdl:https://a.test/shows", {"id":"shows","category":"ytdl","extractor_key":"Generic",` + page + `}]`, "", "ytdl:https://a.test/shows"},
		{"gallery-dl, its own", `[3, "https://cdn.a.test/2.mp4", {"id":"2","num":2,"category":"art","extension":"mp4","post_url":"https://a.test/shows"}]`, "", "https://cdn.a.test/2.mp4"},
	} {
		var entry DiscoveredEntry
		var ok bool
		if c.line[0] == '{' {
			entry, ok = parseYTDLPLine([]byte(c.line), store.PlatformGeneric, PullTarget{URL: showsPage})
		} else {
			entry, ok = decodeGalleryDLEvent([]byte(c.line), store.PlatformGeneric, showsPage, "")
		}
		if !ok || entry.VideoID != c.id || entry.RemoteMediaURL != c.link {
			t.Errorf("%s: ID %q, link %q, want %q and %q", c.name, entry.VideoID, entry.RemoteMediaURL, c.id, c.link)
		}
	}
}

// What an item was saved with tells how sure sift can be of its video.
func TestVideoToOpen(t *testing.T) {
	const page = showsPage
	hash := addressHash(page)
	hash2 := addressHash(page + "#2")
	for _, c := range []struct {
		name, id, canonical, link string
		source                    string // the address of the item's source, "" if it was deleted
		other                     string // the address of another item, of that source unless it says otherwise
		want                      pageVideo
	}{
		{"marked", "shows s1", page + "#2", pageLink(page, "id", "s1"), "", "", pageVideo{page: page, number: 2, ids: []string{"s1"}}},
		{"marked, with an odd address", "shows s 1", page + "#id=4", pageLink(page+"#id=4", "id", "s 1"), "", "", pageVideo{page: page + "#id=4", number: 1, ids: []string{"s 1"}}},
		{"link in a feed", "shows s1", page, page, "https://a.test/feed", "https://a.test/other", pageVideo{page: page, number: 1}},
		{"first of a page", "shows s1", page, page, page, "", pageVideo{page: page, number: 1, ids: []string{"shows s1", "s1"}}},
		{"first of a page with others", "s1", page, page, "https://a.test/feed", page + "#2", pageVideo{page: page, number: 1, ids: []string{"s1"}, isPost: true}},
		{"link to a page of another source", "s1", page, page, "https://a.test/feed", "other source " + page + "#2", pageVideo{page: page, number: 1}},
		{"another of a page", "s2", page + "#2", page, "https://a.test/feed", "", pageVideo{page: page, number: 2, ids: []string{"s2"}}},
		{"without its source", "s1", page, page, "", "", pageVideo{page: page, number: 1, ids: []string{"s1"}, isPost: true, alone: true}},
		{"ID in the address", "shows", page, page, "", "", pageVideo{page: page, number: 1}},
		{"only a name", hash2 + "-shows-2", page + "#2", page, page, "", pageVideo{page: page, number: 2, name: "shows-2"}},
		{"name that can change", hash + "-get?t=1", page, page, page, "", pageVideo{page: page, number: 1}},
		{"no name", hash2, page + "#2", page, page, "", pageVideo{page: page, number: 2}},
		{"gallery-dl's number", "art 7_2", page + "#2", "ytdl:" + page, page, "", pageVideo{page: page, number: 2, alone: true}},
		{"gallery-dl's number, without an ID", "https://a.test/shows_2", page + "#2", "ytdl:" + page, "", "", pageVideo{page: page, number: 2, alone: true}},
		{"yt-dlp's number, with others on the page", "shows 7_2", page + "#2", "ytdl:" + page, page, page, pageVideo{page: page, number: 2}},
		{"stream that another post has too", "art 7_2", "https://cdn.a.test/c.m3u8#2", "ytdl:https://cdn.a.test/c.m3u8", "", "https://cdn.a.test/c.m3u8", pageVideo{page: "https://cdn.a.test/c.m3u8", number: 2, alone: true}},
		{"ID with another number", "art 7_1", page + "#2", "ytdl:" + page, page, "", pageVideo{page: page, number: 2, ids: []string{"art 7_1", "7_1"}}},
		{"yt-dlp's ID with a number", "shows 7_2", page + "#2", page, page, "", pageVideo{page: page, number: 2, ids: []string{"shows 7_2", "7_2"}}},
		{"file with gallery-dl's number", "art 7_2", "https://cdn.a.test/c.mp4#2", "ytdl:https://cdn.a.test/c.mp4", page, "", pageVideo{page: "https://cdn.a.test/c.mp4", number: 2, alone: true, referrer: "https://a.test/"}},
		{"number that two files have", "art 7_2#" + fileKey(page), page + "#2", "ytdl:" + page, page, "", pageVideo{page: page, number: 2, ids: []string{"art 7_2#" + fileKey(page), "7_2#" + fileKey(page)}, alone: true}},
		{"page that is called like a file", page + ".mp4#2", page + ".mp4#2", "ytdl:" + page + ".mp4", page + ".mp4", "", pageVideo{page: page + ".mp4", number: 2, referrer: "https://a.test/"}},
		{"file without a post", "art 55", "https://cdn.a.test/c.mp4", "https://cdn.a.test/c.mp4", "", "", pageVideo{page: "https://cdn.a.test/c.mp4", number: 1}},
		{"file", "clips c2", page + "#2", "ytdl:https://cdn.a.test/c2.mp4", page, "", pageVideo{page: "https://cdn.a.test/c2.mp4", number: 1, referrer: "https://a.test/"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/feed"})
			if c.source == "" {
				r.src.ID = 0
			}
			add := func(id, canonical, link string) store.Item {
				source := strings.TrimSuffix(canonical, "#2")
				item, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
					CreatorID: r.src.CreatorID, SourceID: r.src.ID, Platform: store.PlatformGeneric, SourceItemID: id, SourceURL: source, CanonicalURL: canonical,
					RemoteMediaURL: link, MediaType: store.MediaVideo, SharesAddress: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				return item
			}
			item := add(c.id, c.canonical, c.link)
			if other, ok := strings.CutPrefix(c.other, "other source "); ok {
				r.src.ID = 0
				add("other", other, page)
			} else if other != "" {
				add("other", other, page)
			}
			got, ok, err := r.mgr.videoToOpen(t.Context(), store.Source{InputURL: c.source}, item)
			if err != nil || !ok || !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v (%v, %v), want %+v", got, ok, err, c.want)
			}
		})
	}
}

// yt-dlp takes a video if any of the filters fits. With --no-playlist, it doesn't
// open the list of some pages.
func TestPickVideo(t *testing.T) {
	for _, c := range []struct {
		video pageVideo
		alone bool     // whether a video that is part of a list is taken by itself
		want  []string // the filters
	}{
		{pageVideo{number: 1}, true, nil},
		{pageVideo{number: 1, referrer: "https://a.test/"}, true, nil},
		{pageVideo{number: 2}, false, []string{"playlist_index=2"}},
		{pageVideo{number: 2, alone: true}, false, []string{"playlist_index=2", "playlist_count=1", "!playlist_index"}},
		{pageVideo{number: 1, ids: []string{"s1"}}, false, []string{`id="s1"`}},
		{pageVideo{number: 2, ids: []string{"shows s2", "s2"}}, false, []string{`id="shows s2"`, `id="s2"`}},
		{pageVideo{number: 1, ids: []string{"s1"}, isPost: true}, true, []string{`id="s1"`, `playlist_id="s1"`}},
		{pageVideo{number: 1, ids: []string{"s1"}, isPost: true, alone: true}, true, []string{`id="s1"`, `playlist_id="s1"`, "!playlist_index"}},
		{pageVideo{number: 1, ids: []string{`a&b "x"`}}, false, []string{`id="a\&b \"x\""`}},
		{pageVideo{number: 1, name: "shows-1"}, false, []string{`playlist_index=1 & id="shows-1"`, `playlist_index=1 & id="shows-1-"`, "!playlist_index"}},
		{pageVideo{number: 2, name: "shows-2"}, false, []string{`playlist_index=2 & id="shows-2"`, `playlist_index=2 & id="shows-2-"`}},
	} {
		var want []string
		if c.video.referrer != "" {
			want = append(want, "--add-headers", "Referer:"+c.video.referrer)
		}
		for _, filter := range c.want {
			want = append(want, "--match-filters", filter)
		}
		items := strconv.Itoa(c.video.number)
		if slices.Contains(c.want, "playlist_count=1") {
			items = "1," + items
		}
		want = append(want, "--playlist-items", items)
		if c.alone {
			want = append(want, "--no-playlist")
		}
		if got := c.video.pick(); !slices.Equal(got, want) {
			t.Errorf("%+v: %q, want %q", c.video, got, want)
		}
	}
}

// A post that a feed links to can have several videos. Its item has the ID of the
// link, which none of them has, and gets the first one. That stays so when the
// feed was pulled once, without a source, and when the post is pulled itself.
func TestLinkToSeveralVideos(t *testing.T) {
	for _, edit := range []string{"", "UPDATE items SET source_id = NULL; DELETE FROM sources"} {
		for _, id := range []string{"shows", "7"} { // what the feed calls the post
			for _, alsoPost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%q, %s, %v", edit, id, alsoPost), func(t *testing.T) {
					r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/feed"})
					if job, _ := r.pull(`echo '{"id":"` + id + `","extractor_key":"Shows","webpage_url":"` + showsPage + `","playlist_webpage_url":"https://a.test/feed","playlist_index":2}'`); job.Discovered != 1 {
						t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
					}
					item := r.byID()[id]
					writeTool(t, r.tool, strings.ReplaceAll(videosByID, "${page##*/}\\\"", id+"\\\""))
					r.lists(showsPage, "x1", "x2")
					if alsoPost {
						post, err := r.st.CreateSource(t.Context(), store.Source{CreatorID: r.src.CreatorID, Platform: store.PlatformGeneric, InputURL: showsPage, IncludeVideos: true, Enabled: true})
						if err != nil {
							t.Fatal(err)
						}
						r.queues(post.ID, "x1", "x2")
					}
					if edit != "" {
						r.edit(edit)
					}
					r.gets(r.approve(item), "video x1")
				})
			}
		}
	}
}

// gallery-dl numbers the files of a post. Where it gives no address of the post,
// each has its own, and its number isn't a position there.
func TestVideosWithoutPost(t *testing.T) {
	// Older versions saved these items in the same way.
	files := []string{"ytdl:https://cdn.test/1.m3u8?t=5", "ytdl:https://cdn.test/2.m3u8?t=5", "ytdl:https://cdn.test/3.mp4", "https://cdn.test/play/4"}
	var lines []string
	for i, link := range files {
		lines = append(lines, fmt.Sprintf(`[3, %q, {"title": "File %d", "category": "art", "id": 7, "num": %[2]d, "extension": "mp4"}]`, link, i+1))
	}
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged %v", staged), func(t *testing.T) {
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://art.test/ann", Extractor: store.ExtractorGalleryDL, StageVideos: staged})
			r.mgr.cfg.YTDLPBin = filepath.Join(t.TempDir(), "yt-dlp")
			writeTool(t, r.mgr.cfg.YTDLPBin, videosByID)
			r.lists(showsPage)
			for i, want := range []int{len(files), 0} {
				if job, _ := r.pull(listing(lines...)); job.Discovered != want || job.ErrorMessage != "" {
					t.Fatalf("pull %d: %s (%s), want %d queued", i+1, job.Message, job.ErrorMessage, want)
				}
			}
			items := r.byID()
			if err := r.mgr.RejectItem(t.Context(), items["7_3"].ID); err != nil {
				t.Fatal(err)
			}
			if job, _ := r.pull(listing(lines...)); job.Discovered != 0 {
				t.Errorf("queued %d after rejecting one", job.Discovered)
			}
			items["7_3"] = r.restores(r.rejection("7_3"), "video 3")
			for i := range files {
				number := strconv.Itoa(i + 1)
				item := items["7_"+number]
				if r.mgr.LocalFile(item) == "" {
					stream, err := r.mgr.ResolveStream(t.Context(), item.ID)
					if want := "https://cdn.a.test/" + number; err != nil || stream.Video.URL != want {
						t.Errorf("playing %s = %q, %v", number, stream.Video.URL, err)
					}
				}
				if item.Status != store.StatusApproved {
					r.approve(item)
				}
				r.gets(item, "video "+number)
			}
		})
	}
}

// 0.11.5 and older didn't mark the videos that gallery-dl found on a page through
// yt-dlp. If their IDs end in their number, they go by their position while there are
// several.
func TestNumberedVideosOfPage(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/feed", Extractor: store.ExtractorGalleryDL})
	r.mgr.cfg.YTDLPBin = filepath.Join(t.TempDir(), "yt-dlp")
	writeTool(t, r.mgr.cfg.YTDLPBin, videosByID)
	r.lists(showsPage, "7_1", "7_2")
	item, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
		CreatorID: r.src.CreatorID, SourceID: r.src.ID, Platform: store.PlatformGeneric, SourceItemID: "shows 7_2", MediaType: store.MediaVideo,
		SourceURL: showsPage, CanonicalURL: showsPage + "#2", RemoteMediaURL: "ytdl:" + showsPage,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.gets(r.approve(item), "video 7_2")
}

// If neither the source of a link nor its post says that it is one, it could be a
// video that is gone. It still gets the only one there.
func TestLinkWithoutSource(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/feed"})
	r.pull(`echo '{"id":"7","extractor_key":"Shows","webpage_url":"` + showsPage + `","playlist_webpage_url":"https://a.test/feed","playlist_index":1}'`)
	r.edit("UPDATE items SET source_id = NULL; DELETE FROM sources")
	writeTool(t, r.tool, videosByID)
	item := r.byID()["7"]
	r.lists(showsPage, "x1", "x2")
	if _, err := r.mgr.ResolveStream(t.Context(), item.ID); !errors.Is(err, errVideoGone) {
		t.Errorf("playing one of several = %v", err)
	}
	r.lists(showsPage, "x1")
	r.gets(r.approve(item), "video x1")
}

// Some pages only open their lead video if they aren't opened as a list.
func TestLeadVideoOfPage(t *testing.T) {
	for _, edit := range []string{"", "UPDATE items SET source_id = NULL; UPDATE rejected_sources SET source_id = NULL; DELETE FROM sources"} {
		for _, order := range []string{"new s1 s2 s3", "s1 new s2 s3"} {
			r := pagesFrom(t, "0.11.2", edit)
			t.Setenv("LEAD", "new")
			r.lists(showsPage, strings.Fields(order)...)
			r.gets(r.approve(r.byID()["s1"]), "video s1")
			r.restores(r.rejection("s3"), "video s3")
		}
	}
}

// If the page can't be listed, nothing says that the video is gone.
func TestPageOfVideoFails(t *testing.T) {
	r := pagesFrom(t, "now")
	r.lists(showsPage, "new")
	writeTool(t, r.mgr.cfg.YTDLPBin, "case \"$*\" in *--flat-playlist*) echo 'ERROR: log in first' >&2; exit 1 ;; esac\n"+videosByID)
	if _, err := r.mgr.ResolveStream(t.Context(), r.byID()["s1"].ID); err == nil || errors.Is(err, errVideoGone) || !strings.Contains(err.Error(), "log in first") {
		t.Errorf("playing = %v", err)
	}
}

// gallery-dl, which is asked next, can fail for another reason. That isn't why.
func TestVideoGoneAndGalleryDLFails(t *testing.T) {
	r := pagesFrom(t, "now")
	r.edit("UPDATE sources SET extractor = 'gallery-dl'")
	r.lists(showsPage, "new")
	writeTool(t, r.mgr.cfg.GalleryDLBin, "echo 'Unsupported URL' >&2; exit 64\n")
	if item := r.downloaded(r.approve(r.byID()["s1"])); !strings.Contains(item.ErrorMessage, errVideoGone.Error()) {
		t.Errorf("s1 is %s (%s)", item.Status, item.ErrorMessage)
	}
}

// A video that is staged on arrival is the one the item is about.
func TestStagedVideoOfPage(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "UPDATE sources SET stage_videos = 1")
	r.lists(showsPage, "new", "s1", "s2", "s3")
	r.queues(2, "new")
	item := r.byID()["new"]
	if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || string(got) != "video new" {
		t.Errorf("staged %q, %v", got, err)
	}
	r.gets(r.approve(item), "video new")
}

// The preview of a rejected video that is gone isn't that of the one in its place.
// That of a link is what the link leads to.
func TestPreviewOfVideoOfPage(t *testing.T) {
	const playlist = `,"playlist_webpage_url":"%s","playlist_index":1`
	const link = `UPDATE items SET source_id = 1 WHERE source_item_id LIKE '%s1';
		UPDATE rejected_sources SET source_id = 1 WHERE source_item_id LIKE '%s1';
		UPDATE sources SET extractor = 'auto' WHERE id = 1`
	const noSource = `UPDATE items SET source_id = NULL WHERE source_item_id LIKE '%s1';
		UPDATE rejected_sources SET source_id = NULL WHERE source_item_id LIKE '%s1'`
	const renamed = `UPDATE items SET source_item_id = 'old ' || substr(source_item_id, -2) WHERE source_item_id LIKE '%c1' OR source_item_id LIKE '%s1';
		UPDATE rejected_sources SET source_item_id = 'old ' || substr(source_item_id, -2) WHERE source_item_id LIKE '%c1' OR source_item_id LIKE '%s1'`
	const noSources = "UPDATE items SET source_id = NULL; UPDATE rejected_sources SET source_id = NULL"
	noID := "DELETE FROM items; UPDATE rejected_sources SET source_item_id = '" + addressHash(showsPage) + "-shows-1' WHERE source_item_id LIKE '%s1'"
	for _, release := range releases {
		for _, c := range []struct {
			name, page, rejected, listed string
			single                       bool // whether the page is that of one video by now
			edit                         string
			want                         bool
		}{
			{"still there", clipsPage, "c1", "c1", false, "", true},
			{"site renamed", clipsPage, "c1", "c1", false, renamed, true},
			{"another", clipsPage, "c1", "new", false, "", false},
			{"another, alone", clipsPage, "c1", "new", true, "", false},
			{"another", showsPage, "s1", "new", false, "", false},
			{"another, alone", showsPage, "s1", "new", true, "", false},
			{"another, alone, without any source", showsPage, "s1", "new", true, noSources, false},
			{"alone, site renamed", showsPage, "s1", "s1", true, renamed, true},
			{"link", showsPage, "s1", "x1", false, link, true},
			{"without its source", showsPage, "s1", "x1", false, noSource, true},
			{"without an ID", showsPage, "shows-1", "new", false, noID, false},
		} {
			if c.edit != "" && release == "now" {
				continue // these are for what older versions saved
			}
			t.Run(release+", "+c.page+", "+c.name, func(t *testing.T) {
				r := pagesFrom(t, release)
				if c.page == showsPage {
					if err := r.mgr.RejectItem(t.Context(), r.byID()["s1"].ID); err != nil {
						t.Fatal(err)
					}
				}
				if c.edit != "" {
					r.edit(c.edit)
				}
				r.lists(c.page, c.listed)
				listing, err := os.ReadFile(os.Getenv("LISTING"))
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(listing), `"ext"`, `"thumbnail":"https://cdn.a.test/1.jpg","ext"`, 1)
				if c.single {
					edited = strings.Replace(edited, fmt.Sprintf(playlist, c.page), "", 1)
				}
				if err := os.WriteFile(os.Getenv("LISTING"), []byte(edited), 0o600); err != nil {
					t.Fatal(err)
				}
				for _, rej := range r.rejected() {
					if !strings.HasSuffix(rej.SourceItemID, c.rejected) {
						continue
					}
					if err := r.mgr.resolvePostPreviews(t.Context(), rej); err != nil {
						t.Fatal(err)
					}
					if got, ok := r.mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok != c.want {
						t.Errorf("the preview is %+v", got)
					}
				}
			})
		}
	}
}

// Videos on one page can be from several sites, and some have no ID.
func TestNewVideoOfAnotherSite(t *testing.T) {
	line := func(id, extractor string, i int) string {
		return fmt.Sprintf(`{"id":"%s","title":"%[1]s","extractor_key":"%s","webpage_url":"%s","playlist_webpage_url":"%[3]s","playlist_index":%d}`, id, extractor, showsPage, i)
	}
	echo := func(lines ...string) string { return "echo '" + strings.Join(lines, "\n") + "'\n" }
	for _, saved := range []string{"Shows", "HTML5MediaEmbed"} {
		r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: showsPage})
		if job, _ := r.pull(echo(line("a1", saved, 1), line("a2", saved, 2))); job.Discovered != 2 {
			t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
		}
		r.pull(echo(line("new", "Other", 1), line("a1", saved, 2), line("a2", saved, 3)))
		if !r.tracked("other new") {
			t.Errorf("the new video above those of %s is hidden", saved)
		}
	}
}
