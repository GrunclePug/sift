package ingest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/store"
)

// shows makes the page have these videos, from top to bottom, for which yt-dlp has
// no ID. Each is the path of its file, and the parameters are others every time.
// yt-dlp doesn't call the only video of a page a list.
func (r *pullRig) shows(page string, paths ...string) {
	r.t.Helper()
	r.visits++
	var out strings.Builder
	for i, path := range paths {
		link := fmt.Sprintf("https://cdn%d.a.test/%s?visit=%[1]d", r.visits, path)
		playlist := fmt.Sprintf(`,"playlist_webpage_url":"%s","playlist_index":%d`, page, i+1)
		if len(paths) == 1 {
			playlist = ""
		}
		meta := fmt.Sprintf(`{"id":"%s-%d","title":"%s","extractor_key":"HTML5MediaEmbed","ext":"mp4","extension":null,"url":"%s","webpage_url":"%s"%s}`,
			page[strings.LastIndex(page, "/")+1:], i+1, nameOf(path), link, page, playlist)
		if page == clipsPage {
			meta = `[3, "ytdl:` + link + `", ` + meta + `]`
		}
		fmt.Fprintln(&out, meta)
	}
	listing := filepath.Join(r.t.TempDir(), "listing")
	if err := os.WriteFile(listing, []byte(out.String()), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.t.Setenv("LISTING", listing)
}

// showsLater is what the page has after it was listed once.
func (r *pullRig) showsLater(page string, paths ...string) {
	r.t.Helper()
	first := os.Getenv("LISTING")
	r.shows(page, paths...)
	if err := os.Rename(os.Getenv("LISTING"), first+".later"); err != nil {
		r.t.Fatal(err)
	}
	r.t.Setenv("LISTING", first)
}

func nameOf(path string) string {
	name, _, _ := strings.Cut(path[strings.LastIndex(path, "/")+1:], ".")
	return name
}

// titles returns the items that aren't in before, by their title.
func (r *pullRig) titles(before map[string]store.Item) map[string]store.Item {
	r.t.Helper()
	items, _, err := r.st.ListItems(r.t.Context(), store.ItemFilter{})
	if err != nil {
		r.t.Fatal(err)
	}
	byTitle := map[string]store.Item{}
	for _, item := range items {
		if _, ok := before[item.Title]; !ok {
			byTitle[item.Title] = item
		}
	}
	return byTitle
}

// adds pulls a source and checks the titles of the videos that this queues.
func (r *pullRig) adds(source int64, want ...string) {
	r.t.Helper()
	before := r.titles(nil)
	id, err := r.mgr.EnqueuePullSource(r.t.Context(), source)
	if err != nil {
		r.t.Fatal(err)
	}
	r.src.ID = source
	job, _ := r.finish(id)
	var got []string
	for title := range r.titles(before) {
		got = append(got, title)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || job.Discovered != len(want) || job.ErrorMessage != "" {
		r.t.Fatalf("the pull queued %v, want %v: %s (%s)", got, want, job.Message, job.ErrorMessage)
	}
}

// saves adds what the page has now, as this version does or as 0.11.7 did, which
// only knew the position of these videos.
func (r *pullRig) saves(release string, source int64, want ...string) {
	r.t.Helper()
	if release == "now" {
		r.adds(source, want...)
		return
	}
	src, err := r.st.GetSource(r.t.Context(), source)
	if err != nil {
		r.t.Fatal(err)
	}
	listing, err := os.ReadFile(os.Getenv("LISTING"))
	if err != nil {
		r.t.Fatal(err)
	}
	for line := range strings.Lines(string(listing)) {
		var entry DiscoveredEntry
		if line[0] == '{' {
			entry, _ = parseYTDLPLine([]byte(line), store.PlatformGeneric, PullTarget{})
		} else {
			entry, _ = decodeGalleryDLEvent([]byte(line), store.PlatformGeneric, "", "")
		}
		entry.Files = nil
		if res, err := r.mgr.ingestDiscovered(r.t.Context(), src, entry); err != nil || !res.added {
			r.t.Fatalf("saving %s: %+v, %v", entry.Title, res, err)
		}
	}
}

func (r *pullRig) rejects(title string) int64 {
	r.t.Helper()
	if err := r.mgr.RejectItem(r.t.Context(), r.titles(nil)[title].ID); err != nil {
		r.t.Fatal(err)
	}
	return r.rejected()[title].ID
}

func (r *pullRig) plays(item store.Item, want string) {
	r.t.Helper()
	stream, err := r.mgr.ResolveStream(r.t.Context(), item.ID)
	if err != nil || stream.Video.URL != "https://cdn.a.test/"+want {
		r.t.Errorf("playing %s = %q, %v", item.Title, stream.Video.URL, err)
	}
}

// pagesOf are the source and the page that each tool lists.
var pagesOf = map[string]struct {
	source int64
	page   string
}{"yt-dlp": {2, showsPage}, "gallery-dl": {3, clipsPage}}

// videosWithoutID has a and b in the queue, and c rejected.
func videosWithoutID(t *testing.T, tool, release string) (r *pullRig, rejected int64) {
	t.Helper()
	r = pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	page := pagesOf[tool]
	r.shows(page.page, "v/a.mp4", "v/b.mp4", "v/c.mp4")
	r.saves(release, page.source, "a", "b", "c")
	rejected = r.rejects("c")
	r.shows(page.page, "v/a.mp4", "v/b.mp4", "v/c.mp4")
	r.adds(page.source)
	return r, rejected
}

// A new video of a page is queued wherever it is, also if yt-dlp has no ID for any
// of them. The others don't come back, and every item gets its own video.
func TestNewVideoWithoutID(t *testing.T) {
	for tool, page := range pagesOf {
		for _, release := range []string{"0.11.7", "now"} {
			for _, order := range []string{"new a b c", "c new a b", "b c new a"} {
				t.Run(tool+", "+release+", "+order, func(t *testing.T) {
					r, rejected := videosWithoutID(t, tool, release)
					var paths []string
					for _, name := range strings.Fields(order) {
						paths = append(paths, "v/"+name+".mp4")
					}
					r.shows(page.page, paths...)
					r.adds(page.source, "new")
					r.shows(page.page, paths...)
					r.adds(page.source)
					items := r.titles(nil)
					for _, name := range []string{"new", "a"} {
						r.plays(items[name], name)
						r.gets(r.approve(items[name]), "video "+name)
					}
					r.restores(rejected, "video c")
					r.adds(page.source)
				})
			}
		}
	}
}

// If the file isn't on the page anymore, the item doesn't get another one.
func TestVideoWithoutIDGone(t *testing.T) {
	for tool, page := range pagesOf {
		for _, release := range []string{"0.11.7", "now"} {
			for _, left := range [][]string{{"v/b.mp4", "v/new.mp4"}, {"v/new.mp4"}} {
				t.Run(fmt.Sprintf("%s, %s, %v", tool, release, left), func(t *testing.T) {
					r, rejected := videosWithoutID(t, tool, release)
					r.shows(page.page, left...)
					if _, err := r.mgr.ResolveStream(t.Context(), r.titles(nil)["a"].ID); !errors.Is(err, errVideoGone) {
						t.Errorf("playing = %v", err)
					}
					if item := r.downloaded(r.approve(r.titles(nil)["a"])); !strings.Contains(item.ErrorMessage, errVideoGone.Error()) {
						t.Errorf("a is %s (%s)", item.Status, item.ErrorMessage)
					}
					restored, err := r.mgr.ApproveRejectedSource(t.Context(), rejected, nil, false)
					if err != nil {
						t.Fatal(err)
					}
					if item := r.downloaded(restored); !strings.Contains(item.ErrorMessage, errVideoGone.Error()) {
						t.Errorf("c is %s (%s)", item.Status, item.ErrorMessage)
					}
					if release == "now" || len(left) > 1 || tool == "gallery-dl" {
						r.adds(page.source, "new") // 0.11.7 gave the first video of a page the ID that an only one has
					}
				})
			}
		}
	}
}

// 0.11.7 saved the address of the file. If that expired, the new link is the page,
// where the player would get the first video.
func TestVideoWithoutIDExpired(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	r.shows(clipsPage, "v/a.mp4", "v/b.mp4")
	r.saves("0.11.7", pagesOf["gallery-dl"].source)
	writeTool(t, r.mgr.cfg.YTDLPBin, `for page; do :; done
case $page in https://cdn*) echo "HTTP Error 403: Forbidden" >&2; exit 1 ;; esac
`+videosByID)
	if stream, err := r.mgr.ResolveStream(t.Context(), r.titles(nil)["b"].ID); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("playing = %+v, %v", stream, err)
	}
}

// Most pages have one video, which has the address of the page. It is still known
// when others are added, and once it is alone again.
func TestOnlyVideoWithoutID(t *testing.T) {
	for tool, page := range pagesOf {
		for _, release := range []string{"0.11.7", "now"} {
			for _, reject := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, %v", tool, release, reject), func(t *testing.T) {
					r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
					r.shows(page.page, "v/a.mp4")
					r.saves(release, page.source, "a")
					item, rejected := r.titles(nil)["a"], int64(0)
					if reject {
						rejected = r.rejects("a")
					}
					r.adds(page.source)
					r.shows(page.page, "v/new.mp4", "v/a.mp4")
					r.adds(page.source, "new")
					r.adds(page.source)
					r.shows(page.page, "v/new2.mp4", "v/new.mp4", "v/a.mp4")
					r.adds(page.source, "new2")
					r.plays(r.titles(nil)["new"], "new")
					if reject {
						r.restores(rejected, "video a")
					} else {
						r.gets(r.approve(item), "video a")
					}
					r.shows(page.page, "v/new.mp4")
					r.adds(page.source)
					r.gets(r.approve(r.titles(nil)["new"]), "video new")
				})
			}
		}
	}

	// The site can move its file, or give it another path with every visit.
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	r.shows(showsPage, "x1/a.mp4")
	r.adds(2, "a")
	r.shows(showsPage, "x2/moved.mp4")
	r.adds(2)
	r.gets(r.approve(r.titles(nil)["a"]), "video moved")
}

// A pull stops after a number of known posts, but not in the middle of a page. So
// after an update, all of its videos learn their files from the first pull.
func TestManyVideosWithoutID(t *testing.T) {
	for tool, page := range pagesOf {
		t.Run(tool, func(t *testing.T) {
			r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources; UPDATE sources SET last_pulled_at = '2026-12-01 00:00:00', last_error = ''")
			var paths []string
			for i := range 20 {
				paths = append(paths, fmt.Sprintf("v/v%d.mp4", i+1))
			}
			r.shows(page.page, paths...)
			r.saves("0.11.7", page.source)
			rejected := r.rejects("v16")
			r.adds(page.source)
			r.shows(page.page, paths[1:]...)
			r.adds(page.source)
			r.shows(page.page, slices.Concat([]string{"v/new.mp4"}, paths)...)
			r.adds(page.source, "new")
			r.restores(rejected, "video v16")
			r.plays(r.titles(nil)["v20"], "v20")
		})
	}
}

// Where the address of a file says nothing about the video, the position does, as
// it did for all of these until 0.11.7. The page doesn't change here.
func TestVideosWithoutFile(t *testing.T) {
	expiry := func(visit int) string {
		return strconv.FormatInt(time.Now().Add(time.Duration(visit)*time.Hour).Unix(), 10)
	}
	for name, paths := range map[string]func(visit int) []string{
		"expire":     func(n int) []string { return []string{"s1/" + expiry(n) + "/a.mp4", "s2/" + expiry(n) + "/b.mp4"} },
		"other path": func(int) []string { return []string{"VISIT/a.mp4", "VISIT/b.mp4"} },
		"parameters": func(int) []string { return []string{"get.mp4?id=1&", "get.mp4?id=2&"} },
	} {
		for tool, page := range pagesOf {
			for _, release := range []string{"0.11.7", "now"} {
				t.Run(name+", "+tool+", "+release, func(t *testing.T) {
					r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
					pull := func(visit int, added int) {
						t.Helper()
						r.shows(page.page, paths(visit)...)
						r.src.ID = page.source
						id, err := r.mgr.EnqueuePullSourceFull(t.Context(), page.source)
						if err != nil {
							t.Fatal(err)
						}
						if job, _ := r.finish(id); job.Discovered != added || job.ErrorMessage != "" {
							t.Fatalf("visit %d: %s (%s), want %d queued", visit, job.Message, job.ErrorMessage, added)
						}
					}
					if release == "now" {
						pull(1, 2)
					} else {
						r.shows(page.page, paths(1)...)
						r.saves(release, page.source)
					}
					pull(2, 0)
					items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Sort: "id"})
					if err != nil || len(items) != 2 {
						t.Fatalf("items = %+v, %v", items, err)
					}
					if err := r.mgr.RejectItem(t.Context(), items[1].ID); err != nil {
						t.Fatal(err)
					}
					pull(3, 0)
					if name != "parameters" { // where the stand-in calls both the same
						r.plays(items[0], "a")
						r.gets(r.approve(items[0]), "video a")
						r.restores(r.rejected()["b"].ID, "video b")
					}
				})
			}
		}
	}
}

// A site can add other sizes of a video after it was queued. One of them is what
// yt-dlp takes then.
func TestVideoWithOtherSizes(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	r.shows(showsPage, "a/a480.mp4", "b/b480.mp4")
	r.adds(2, "a480", "b480")
	listing, err := os.ReadFile(os.Getenv("LISTING"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for line := range strings.Lines(string(listing)) {
		name := "a"
		if strings.Contains(line, "b480") {
			name = "b"
		}
		small := `"url":"https://cdn1.a.test/` + name + "/" + name + `480.mp4?visit=1"`
		large := `"url":"https://cdn1.a.test/` + name + "/" + name + `1080.mp4"`
		out.WriteString(strings.Replace(line, small, large+`,"formats":[{`+small+`},{`+large+`}]`, 1))
	}
	if err := os.WriteFile(os.Getenv("LISTING"), []byte(out.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	r.adds(2)
	r.gets(r.approve(r.titles(nil)["b480"]), "video b1080")
}

// The library of 0.11.1 has such videos of two pages. They learn their files from
// the first pull, also those that were rejected on arrival.
func TestUpgradeVideosWithoutID(t *testing.T) {
	r := upgraded(t, release0111)
	writeTool(t, r.mgr.cfg.YTDLPBin, videosByID)
	const page = "https://a.test/pair?s=9"
	pull := func(want int, names ...string) {
		t.Helper()
		var lines []string
		for i, name := range names {
			lines = append(lines, fmt.Sprintf(`{"id":"pair-%d","title":"New %s","extractor_key":"HTML5MediaEmbed","url":"https://cdn.a.test/v/%[2]s.mp4","webpage_url":"%[3]s","playlist_index":%[1]d,"playlist_webpage_url":"%[3]s"}`, i+1, name, page))
		}
		listing := filepath.Join(t.TempDir(), "listing")
		if err := os.WriteFile(listing, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("LISTING", listing)
		r.src.ID = 3
		id, err := r.mgr.EnqueuePullSourceFull(t.Context(), r.src.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job, _ := r.finish(id); job.Discovered != want || job.ErrorMessage != "" {
			t.Fatalf("pulling %v: %s (%s), want %d queued", names, job.Message, job.ErrorMessage, want)
		}
	}
	pull(0, "p1", "p2", "p3")
	pull(1, "p0", "p1", "p2", "p3")
	pull(0, "p0", "p1", "p2", "p3")
	r.restores(r.rejected()["Pair 2"].ID, "video p2")
	items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Query: "Pair 3"})
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	r.gets(r.approve(items[0]), "video p3")
}

// Some extractors name a video after its position, as if that were its ID.
func TestVideosNumberedByExtractor(t *testing.T) {
	const page = "https://www.tagesschau.de/clips"
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: page})
	list := func(names ...string) string {
		var out strings.Builder
		index := 0
		for i, name := range names {
			for _, ext := range []string{"mp4", "mp3"} { // of which there is one item
				index++
				fmt.Fprintf(&out, `echo '{"id":"clips-%d","title":"%s","ext":"%s","extractor_key":"Tagesschau","url":"https://cdn.test/%[2]s.%[3]s","webpage_url":"%[4]s","playlist_webpage_url":"%[4]s","playlist_id":"clips","playlist_index":%[5]d}'`+"\n", i+1, name, ext, page, index)
			}
		}
		return out.String()
	}
	for _, id := range []string{"tagesschau clips-1", "tagesschau clips-2"} { // as 0.11.7 saved them
		number := id[len(id)-1:]
		canonical := map[string]string{"1": page, "2": page + "#3"}[number]
		if _, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
			CreatorID: r.src.CreatorID, SourceID: r.src.ID, Platform: store.PlatformGeneric, SourceItemID: id, SourceURL: page, CanonicalURL: canonical,
			RemoteMediaURL: pageLink(page, "id", "clips-"+number), MediaType: store.MediaVideo, SharesAddress: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		names []string
		want  int
	}{{[]string{"a", "b"}, 0}, {[]string{"new", "a", "b"}, 1}, {[]string{"new", "a", "b"}, 0}, {[]string{"b", "newer", "a"}, 1}} {
		if job, _ := r.pull(list(c.names...)); job.Discovered != c.want || job.ErrorMessage != "" {
			t.Errorf("pull %d: %s (%s), want %d queued", i+1, job.Message, job.ErrorMessage, c.want)
		}
	}
	if alone, _ := parseYTDLPLine([]byte(`{"id":"video-102143","extractor_key":"Tagesschau","webpage_url":"https://www.tagesschau.de/video-102143.html"}`), store.PlatformGeneric, PullTarget{}); alone.SourceItemID != "tagesschau video-102143" {
		t.Errorf("the only video of a page has the ID %s", alone.SourceItemID)
	}
}

// The item of another source can be a link to the page, which has to stay one.
func TestVideoWithoutIDOfAnotherSource(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	src, err := r.st.GetSource(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	link, _ := parseYTDLPLine([]byte(`{"_type":"url","id":"shows","title":"link","extractor_key":"Generic","url":"`+showsPage+`","webpage_url":"`+showsPage+`","playlist_webpage_url":"https://a.test/feed","playlist_index":3}`), store.PlatformGeneric, PullTarget{})
	if len(link.Files) > 0 {
		t.Errorf("a link has the files %q", link.Files)
	}
	if res, err := r.mgr.ingestDiscovered(t.Context(), src, link); err != nil || !res.added {
		t.Fatalf("link: %+v, %v", res, err)
	}
	r.shows(showsPage, "v/a.mp4", "v/b.mp4")
	r.adds(2, "b") // the link stands for the first one
	r.shows(showsPage, "v/new.mp4", "v/a.mp4", "v/b.mp4")
	r.adds(2, "new")
	if res, err := r.mgr.ingestDiscovered(t.Context(), src, link); err != nil || !res.alreadyTracked {
		t.Errorf("link again: %+v, %v", res, err)
	}
	r.gets(r.approve(r.titles(nil)["link"]), "video a")

	// It isn't queued if the videos of the page were there first.
	for _, release := range []string{"0.11.7", "now"} {
		r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
		r.shows(showsPage, "v/a.mp4", "v/b.mp4")
		r.saves(release, 2, "a", "b")
		r.rejects("a")
		r.adds(2)
		if res, err := r.mgr.ingestDiscovered(t.Context(), src, link); err != nil || !res.alreadyTracked {
			t.Errorf("link to videos of %s: %+v, %v", release, res, err)
		}
	}
}

func TestStagedVideoWithoutID(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources; UPDATE sources SET stage_videos = 1")
	for _, page := range pagesOf {
		r.shows(page.page, "v/new.mp4", "v/a.mp4")
		before := r.titles(nil)
		id, err := r.mgr.EnqueuePullSourceFull(t.Context(), page.source)
		if err != nil {
			t.Fatal(err)
		}
		r.src.ID = page.source
		r.finish(id)
		if len(before) > 0 {
			continue // the same files, which are rejected as copies
		}
		items := r.titles(nil)
		for _, name := range []string{"new", "a"} {
			if got, err := os.ReadFile(r.mgr.LocalFile(items[name])); err != nil || string(got) != "video "+name {
				t.Errorf("staged %q for %s, %v", got, name, err)
			}
		}
	}
	for title, rej := range r.rejected() {
		if want := pageLink(rej.SourceURL, "file", fileKey("https://cdn.a.test/v/"+title+".mp4")); rej.RemoteMediaURL != want {
			t.Errorf("the copy of %s has the link %s, want %s", title, rej.RemoteMediaURL, want)
		}
	}
}

// The only video of a page can have the ID that another one had there.
func TestPreviewOfOnlyVideo(t *testing.T) {
	r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
	r.shows(showsPage, "v/a.mp4")
	r.adds(2, "a")
	rejected := r.rejects("a")
	r.shows(showsPage, "v/new.mp4", "v/a.mp4")
	r.adds(2, "new")
	r.shows(showsPage, "v/new.mp4")
	listing, err := os.ReadFile(os.Getenv("LISTING"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("LISTING"), []byte(strings.Replace(string(listing), `"ext"`, `"thumbnail":"https://cdn.a.test/new.jpg","ext"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	rej, err := r.st.GetRejectedSource(t.Context(), rejected)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.mgr.resolvePostPreviews(t.Context(), rej); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok {
		t.Errorf("the preview is of %s", got.ThumbURL)
	}
	restored, err := r.mgr.ApproveRejectedSource(t.Context(), rejected, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if item := r.downloaded(restored); !strings.Contains(item.ErrorMessage, errVideoGone.Error()) {
		t.Errorf("a is %s (%s)", item.Status, item.ErrorMessage)
	}
}

func TestPreviewOfVideoWithoutID(t *testing.T) {
	for tool, page := range pagesOf {
		for _, c := range []struct {
			release string
			paths   []string
			want    string // the file that the preview of c is of
		}{
			{"now", []string{"v/new.mp4", "v/c.mp4"}, "v/c.mp4"},
			{"0.11.7", []string{"v/new.mp4", "v/c.mp4"}, "v/c.mp4"},
			{"now", []string{"v/a.mp4", "v/b.mp4", "v/new.mp4"}, ""},
			{"now", []string{"v/new.mp4"}, ""},
			{"now", []string{"v/c.mp4"}, "v/c.mp4"},
		} {
			t.Run(fmt.Sprintf("%s, %+v", tool, c), func(t *testing.T) {
				r, rejected := videosWithoutID(t, tool, c.release)
				r.shows(page.page, c.paths...)
				listing, err := os.ReadFile(os.Getenv("LISTING"))
				if err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				for line := range strings.Lines(string(listing)) {
					_, path, _ := strings.Cut(line, ".a.test/v/")
					path, _, _ = strings.Cut(path, "?")
					out.WriteString(strings.Replace(line, `"ext"`, `"thumbnail":"https://cdn.a.test/v/`+path+`","ext"`, 1))
				}
				if err := os.WriteFile(os.Getenv("LISTING"), []byte(out.String()), 0o600); err != nil {
					t.Fatal(err)
				}
				rej, err := r.st.GetRejectedSource(t.Context(), rejected)
				if err != nil {
					t.Fatal(err)
				}
				if err := r.mgr.resolvePostPreviews(t.Context(), rej); err != nil {
					t.Fatal(err)
				}
				got, _ := r.mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID)
				if strings.TrimPrefix(got.ThumbURL, "https://cdn.a.test/") != c.want {
					t.Errorf("the preview is of %q, want %q", got.ThumbURL, c.want)
				}
			})
		}
	}
}

// What yt-dlp says about a video has the addresses of its file in several places.
func TestVideoFiles(t *testing.T) {
	soon := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	for _, c := range []struct {
		name, line string
		want       []string
	}{
		{"file", `{"url":"https://cdn.test/a.mp4?t=1#x","formats":[{"url":"https://cdn.test/small/a.mp4"},{"url":"https://cdn.test/a.mp4?t=1#x"}]}`,
			[]string{"https://cdn.test/a.mp4?t=1", "https://cdn.test/small/a.mp4"}},
		{"stream", `{"url":"https://cdn.test/a/720.m3u8","manifest_url":"https://cdn.test/a/all.m3u8"}`,
			[]string{"https://cdn.test/a/all.m3u8", "https://cdn.test/a/720.m3u8"}},
		{"picture and sound", `{"requested_formats":[{"url":"https://cdn.test/v.mp4"},{"url":"https://cdn.test/s.m4a"}]}`,
			[]string{"https://cdn.test/v.mp4", "https://cdn.test/s.m4a"}},
		{"link", `{"_type":"url","url":"https://a.test/p","webpage_url":"https://a.test/p"}`, nil},
		{"no file", `{"url":"rtmp://cdn.test/a"}`, nil},
		{"no path", `{"url":"https://cdn.test/?id=1"}`, nil},
		{"expires", `{"url":"https://cdn.test/` + soon + `/a.mp4"}`, nil},
		{"one size expires", `{"url":"https://cdn.test/a.mp4","formats":[{"url":"https://cdn.test/exp=` + soon + `~hmac=5f/a.mp4"}]}`, nil},
		{"time and hash", `{"url":"https://cdn.test/202612241530/0123456789abcdef0123456789abcdef/a.mp4"}`, nil},
		{"hash and time", `{"url":"https://cdn.test/v/0123456789abcdef0123456789abcdef/6b2f1a07/a.mp4"}`, nil},
		{"list with a number as its ID", `{"playlist_id":7,"url":"https://cdn.test/a.mp4"}`, []string{"https://cdn.test/a.mp4"}},
		{"hash and date", `{"url":"https://cdn.test/v/0123456789abcdef0123456789abcdef/20261224/a.mp4"}`, []string{"https://cdn.test/v/0123456789abcdef0123456789abcdef/20261224/a.mp4"}},
		{"date", `{"url":"https://cdn.test/1500000000/a.mp4"}`, []string{"https://cdn.test/1500000000/a.mp4"}},
		{"numbers", `{"url":"https://cdn.test/9999999999/` + soon + `0/99999999999999999999.mp4"}`, []string{"https://cdn.test/9999999999/" + soon + "0/99999999999999999999.mp4"}},
	} {
		entry, ok := parseYTDLPLine([]byte(strings.Replace(c.line, "{", `{"id":"p","extractor_key":"Generic",`, 1)), store.PlatformGeneric, PullTarget{})
		if !ok || !slices.Equal(entry.Files, c.want) {
			t.Errorf("%s: %q, want %q", c.name, entry.Files, c.want)
		}
	}
}

// A site can make other addresses for every visit, which a second listing shows.
func TestLastingFiles(t *testing.T) {
	video := func(name string) DiscoveredEntry {
		return DiscoveredEntry{Files: []string{"https://cdn.test/" + name + "/large.mp4", "https://cdn.test/" + name + "/small.mp4"}}
	}
	small := video("a")
	slices.Reverse(small.Files)
	both, all, none := []DiscoveredEntry{video("a"), video("b")}, []bool{true, true}, []bool{false, false}
	for name, c := range map[string]struct {
		later []DiscoveredEntry
		want  []bool
	}{
		"same":                    {both, all},
		"other order":             {[]DiscoveredEntry{video("b"), video("a")}, all},
		"other server":            {[]DiscoveredEntry{{Files: []string{"https://cdn2.test/a/large.mp4?t=1"}}, video("b")}, all},
		"new one":                 {[]DiscoveredEntry{video("new"), video("a"), video("b")}, all},
		"one is missing":          {[]DiscoveredEntry{video("b")}, all},
		"others":                  {[]DiscoveredEntry{video("a2"), video("b2")}, none},
		"others, and one missing": {[]DiscoveredEntry{video("a2")}, none},
		"one is another":          {[]DiscoveredEntry{video("a"), video("b2")}, []bool{true, false}},
		"one has no file":         {[]DiscoveredEntry{video("a"), {}}, all},
	} {
		page := []DiscoveredEntry{video("a"), video("b")}
		if got := lastingFiles(page, c.later); !slices.Equal(got, c.want) || !slices.Equal(page[0].Files, video("a").Files) {
			t.Errorf("%s: %v, want %v, files %q", name, got, c.want, page[0].Files)
		}
	}
	page := []DiscoveredEntry{video("a")}
	if got := lastingFiles(page, []DiscoveredEntry{{Files: []string{small.Files[0], "https://cdn.test/a/other.mp4"}}}); !got[0] || !slices.Equal(page[0].Files, small.Files) {
		t.Errorf("one size: %v, files %q, want %q", got, page[0].Files, small.Files)
	}
}

// The second listing of a page can lack videos, or have others.
func TestSecondListing(t *testing.T) {
	for tool, page := range pagesOf {
		for _, release := range []string{"0.11.7", "now"} {
			t.Run(tool+", "+release, func(t *testing.T) {
				r, rejected := videosWithoutID(t, tool, release)
				first := []string{"v/a.mp4", "v/b.mp4", "v/c.mp4"}
				for _, later := range [][]string{{"v/a.mp4", "v/b.mp4"}, {"v/b.mp4", "v/c.mp4"}, {"v/c.mp4"}, {"v/x.mp4", "v/y.mp4", "v/z.mp4"}, {"v/x.mp4", "v/c.mp4"}} {
					r.shows(page.page, first...)
					r.showsLater(page.page, later...)
					r.adds(page.source)
				}
				r.shows(page.page, "v/new.mp4", "v/a.mp4", "v/b.mp4", "v/c.mp4")
				r.showsLater(page.page, first...)
				r.adds(page.source, "new")
				r.shows(page.page, "v/new.mp4", "v/a.mp4", "v/b.mp4", "v/c.mp4")
				r.gets(r.approve(r.titles(nil)["new"]), "video new")
				r.gets(r.approve(r.titles(nil)["a"]), "video a")
				r.restores(rejected, "video c")
			})
		}

		// Without one, nothing is saved, as the addresses may not last.
		t.Run(tool+", none", func(t *testing.T) {
			r := pagesFrom(t, "0.11.2", "DELETE FROM items; DELETE FROM rejected_sources")
			for _, want := range []int{0, 2, 0} {
				r.shows(page.page, "v/a.mp4", "v/b.mp4")
				if want == 0 {
					r.showsLater(page.page)
				}
				id, err := r.mgr.EnqueuePullSource(t.Context(), page.source)
				if err != nil {
					t.Fatal(err)
				}
				r.src.ID = page.source
				job, _ := r.finish(id)
				if failed := strings.Contains(job.ErrorMessage, "again: "+errNoMedia.Error()); job.Discovered != want || failed != (want == 0) {
					t.Errorf("%s (%s), want %d queued", job.Message, job.ErrorMessage, want)
				}
			}
		})
	}
}
