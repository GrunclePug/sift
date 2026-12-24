package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

func TestDetectPlatform(t *testing.T) {
	for raw, want := range map[string]string{
		"https://x.com/demo":                            store.PlatformTwitter,
		"https://mobile.twitter.com/demo":               store.PlatformTwitter,
		"X.com/demo":                                    store.PlatformTwitter,
		"https://youtu.be/abc":                          store.PlatformYouTube,
		"https://music.youtube.com:443/watch":           store.PlatformYouTube,
		"instagram.com/demo":                            store.PlatformInstagram,
		"https://www.phoenix.com/clip":                  store.PlatformGeneric,
		"https://dropbox.com/s/clip.mp4":                store.PlatformGeneric,
		"https://site.test/?from=instagram.com":         store.PlatformGeneric,
		"https://x.com.site.test/demo":                  store.PlatformGeneric,
		"x.com/demo/status/1?ref_url=https://site.test": store.PlatformTwitter,
		"//x.com/demo":                                  store.PlatformTwitter,
		"@demo":                                         store.PlatformGeneric,
		"":                                              store.PlatformGeneric,
	} {
		if got := DetectPlatform(raw); got != want {
			t.Errorf("DetectPlatform(%q) = %s, want %s", raw, got, want)
		}
	}
}

func TestTwitterTargets(t *testing.T) {
	for link, want := range map[string]string{
		"https://x.com/demo":                      "https://x.com/demo/media",
		"https://x.com/demo?lang=en":              "https://x.com/demo/media",
		"https://x.com/demo/status/1":             "https://x.com/demo/status/1",
		"https://x.com/search?q=from%3Ademo+cats": "https://x.com/search?q=from%3Ademo+cats",
		"https://x.com/home":                      "https://x.com/home",
		"x.com/demo?from=https://site.test":       "https://x.com/demo/media",
		"//x.com/demo":                            "https://x.com/demo/media",
		"demo":                                    "https://x.com/demo/media",
	} {
		got := BuildPullTargets(store.Source{Platform: store.PlatformTwitter, InputURL: link})
		if len(got) != 1 || got[0].URL != want {
			t.Errorf("%s pulls %+v, want %s", link, got, want)
		}
	}
}

// gallery-dl goes on without an account when it doesn't find the profile's
// cookies.
func TestPullWithUnknownProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	const post = `echo '[3, "https://cdn.test/1.mp4", {"tweet_id": 1, "num": 1, "extension": "mp4"}]'`
	r := newPullRig(t, store.Source{Platform: store.PlatformTwitter, InputURL: "https://x.com/demo", CookiesFromBrowser: "zen:typo"})
	for _, profile := range []string{".zen/typo.default/cookies.sqlite", ".zen/typo/places.sqlite", ".zen/typo/cookies.sqlite"} {
		if err := os.MkdirAll(filepath.Join(home, filepath.Dir(profile)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, profile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		want := store.JobFailed
		if profile == ".zen/typo/cookies.sqlite" {
			want = store.JobCompleted
		}
		job, src := r.pull(post)
		if job.Status != want || (want == store.JobFailed) != strings.Contains(src.LastError, "typo") {
			t.Errorf("with %s, the pull is %s (%s, %q)", profile, job.Status, job.Message, src.LastError)
		}

		r.mgr.cfg.CookiesFromBrowser = "zen:typo"
		id, err := r.mgr.EnqueueSingleURL(t.Context(), 1, "https://x.com/demo/status/1", false)
		if err != nil {
			t.Fatal(err)
		}
		if job, _ := r.finish(id); job.Status != want {
			t.Errorf("with %s, the pull of one address is %s (%s)", profile, job.Status, job.Message)
		}
	}
}

// yt-dlp names videos of sites it doesn't know after the last part of their
// address, so different ones share an ID.
func TestSameNameOnOtherSites(t *testing.T) {
	parse := func(line string) DiscoveredEntry {
		t.Helper()
		entry, ok := parseYTDLPLine([]byte(line), store.PlatformGeneric, PullTarget{})
		if !ok {
			t.Fatalf("not read: %s", line)
		}
		return entry
	}
	entries := []DiscoveredEntry{
		parse(`{"id":"video","extractor_key":"Generic","webpage_url":"https://a.test/video.mp4"}`),
		parse(`{"id":"video","extractor_key":"Generic","webpage_url":"https://b.test/video.mp4"}`),
		parse(`{"id":"clips-1","extractor_key":"HTML5MediaEmbed","webpage_url":"https://a.test/clips","playlist_index":1,"playlist_webpage_url":"https://a.test/clips"}`),
		parse(`{"id":"clips-2","extractor_key":"HTML5MediaEmbed","webpage_url":"https://a.test/clips","playlist_index":2,"playlist_webpage_url":"https://a.test/clips"}`),
		parse(`{"extractor_key":"Generic","webpage_url":"https://a.test/post","playlist_index":2,"playlist_webpage_url":"https://a.test/feed"}`),
		parse(`{"extractor_key":"TedEmbed","url":"https://a.test/talk","playlist_index":2}`),
		parse(`{"extractor_key":"TedEmbed","webpage_url":"https://b.test/talk"}`),
	}
	mgr, _ := reviewSetup(t, "", "")
	for _, entry := range entries {
		if len(media.SafeFilename(entry.SourceItemID)) != len(entry.SourceItemID) {
			t.Errorf("file names cut the ID %s", entry.SourceItemID)
		}
		if res, err := mgr.ingestDiscovered(t.Context(), store.Source{CreatorID: 1}, entry); err != nil || !res.added {
			t.Errorf("%s was not added: %+v, %v", entry.CanonicalURL, res, err)
		}
	}
	if got := entries[3].CanonicalURL; got != "https://a.test/clips#2" {
		t.Errorf("second video of a page = %s", got)
	}
	if got := entries[4].CanonicalURL; got != "https://a.test/post" {
		t.Errorf("second link of a feed = %s", got)
	}

	if got := entries[5].CanonicalURL; got != "https://a.test/talk" {
		t.Errorf("link without a page = %s", got)
	}

}

// The ID of a post on a site that sift doesn't know names the site, as others
// can use the same number.
func TestSiteInID(t *testing.T) {
	for _, c := range []struct{ line, id string }{
		// The site is what yt-dlp calls it, on whichever host name it is found.
		{`{"id":"5","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/5"}`, "vimeo 5"},
		{`{"id":"5","extractor_key":"Vimeo","webpage_url":"https://player.vimeo.com/video/5"}`, "vimeo 5"},
		{`{"id":"5","extractor_key":"Dailymotion","webpage_url":"https://www.dailymotion.com/video/5"}`, "dailymotion 5"},
		{`{"id":"5","extractor_key":"JWPlatform","webpage_url":"jwplatform:5"}`, "jwplatform 5"},
		{`{"id":"5","extractor_key":"Youtube","webpage_url":"https://www.youtube-nocookie.com/embed/5"}`, "youtube 5"},
		{`{"id":"5","extractor_key":"TwitchClips","webpage_url":"https://clips.twitch.tv/5"}`, "twitchclips 5"},
		{`{"id":"5","extractor_key":"TwitchClips","webpage_url":"https://www.twitch.tv/a/clip/5"}`, "twitchclips 5"},
		{`{"id":"5","extractor_key":"PeerTube","webpage_url":"https://peer.test:8080/w/5"}`, "peertube 5"},
		// Some extractors serve several sites.
		{`{"id":"5","extractor_key":"Txxx","webpage_url":"https://hclips.com/videos/5"}`, "hclips.com 5"},
		{`{"id":"5","extractor_key":"Txxx","webpage_url":"https://hotmovs.com/videos/5"}`, "hotmovs.com 5"},
		{`{"id":"5","extractor_key":"Txxx","webpage_url":"https://m.Hotmovs.com/videos/5"}`, "hotmovs.com 5"},
		{`{"id":"5","extractor_key":"Txxx","webpage_url":""}`, "txxx 5"},

		// gallery-dl has a name for each site, and files can be on any host.
		{`[3, "https://cdn1.files.test/a.jpg", {"id": 5, "num": 2, "category": "art"}]`, "art 5_2"},
		{`[3, "https://cdn2.files.test/a.jpg", {"id": 5, "num": 2, "category": "Art", "post_url": "https://art.test/5"}]`, "art 5_2"},
		{`[3, "https://cdn.test/a.jpg", {"id": 5}]`, "listing.test 5"},
		{`[3, "https://cdn.test/a.jpg", {"id": 5, "post_url": "https://www.art.test/5"}]`, "art.test 5"},
		{`[3, "ytdl:https://cdn.test/a.mp4", {"id": "5", "category": "ytdl", "extractor_key": "Vimeo", "webpage_url": "https://vimeo.com/5"}]`, "vimeo 5"},
		// Some sites have several numberings.
		{`[3, "https://cdn.test/a.jpg", {"id": "5", "num": 1, "category": "kemono", "service": "patreon"}]`, "kemono/patreon 5_1"},
		{`[3, "https://cdn.test/a.jpg", {"id": 5, "category": "fapello", "model": "Ann"}]`, "fapello/ann 5"},
		{`[3, "https://cdn.test/a.jpg", {"id": "5", "category": "fapachi", "user": "ann"}]`, "fapachi/ann 5"},
		{`[3, "https://cdn.test/a.jpg", {"id": 5, "num": 1, "category": "tistory", "blog": "ann"}]`, "tistory/ann 5_1"},
		{`[3, "https://cdn.test/a.jpg", {"id": "5", "category": "vk", "user": {"id": "-77"}}]`, "vk/-77 5"},
		{`[3, "https://cdn.test/a.jpg", {"id": 5, "category": "art", "blog": "ann"}]`, "art 5"},

		// An ID made from the address needs no site.
		{`[3, "https://cdn.test/a.jpg", {"category": "directlink"}]`, "https://cdn.test/a.jpg"},
		{`[3, "https://cdn.test/a.jpg", {"id": 0, "num": 2, "category": "tistory", "blog": "ann"}]`, "https://cdn.test/a.jpg_2"},
		{`[3, "ytdl:https://cdn.test/a.mp4", {"id": "a", "category": "ytdl-generic", "extractor_key": "Generic", "webpage_url": "https://a.test/a.mp4"}]`, "https://cdn.test/a.mp4"},
	} {
		var entry DiscoveredEntry
		var ok bool
		if c.line[0] == '{' {
			entry, ok = parseYTDLPLine([]byte(c.line), store.PlatformGeneric, PullTarget{})
		} else {
			entry, ok = decodeGalleryDLEvent([]byte(c.line), store.PlatformGeneric, "https://listing.test/all", "")
		}
		if !ok || entry.SourceItemID != c.id {
			t.Errorf("ID = %q, want %q for %s", entry.SourceItemID, c.id, c.line)
		}
		if !strings.HasPrefix(entry.SourceItemID, "https:") && !strings.HasPrefix(entry.oldID(), "5") {
			t.Errorf("the ID without a site is %q for %s", entry.oldID(), c.line)
		}
		if post, _, _ := strings.Cut(entry.SourceItemID, "_"); entry.Site != "" && entry.PostKey != post {
			t.Errorf("post = %q for %s", entry.PostKey, c.line)
		}
	}

	// Sites with a platform of their own have one numbering.
	if e, _ := parseYTDLPLine([]byte(`{"id":"abc","extractor_key":"Youtube","webpage_url":"https://www.youtube.com/watch?v=abc"}`), store.PlatformYouTube, PullTarget{}); e.SourceItemID != "abc" || e.oldID() != "" {
		t.Errorf("YouTube ID = %q (%q)", e.SourceItemID, e.oldID())
	}
	if e, _ := decodeGalleryDLEvent([]byte(`[3, "https://pbs.test/a.jpg", {"tweet_id": 5, "num": 1, "category": "twitter"}]`), store.PlatformTwitter, "", ""); e.SourceItemID != "5_1" || e.PostKey != "5" {
		t.Errorf("X ID = %q (%q)", e.SourceItemID, e.PostKey)
	}
}

// Items of 0.11.2 have no site in their ID, but where they were found shows it.
func TestSameSite(t *testing.T) {
	const list = "https://a.test/list"
	for _, c := range []struct {
		saved   store.Origin
		site    string
		address string // of the new entry
		source  string
		want    bool
	}{
		// Different host names of one site.
		{store.Origin{Address: "https://www.youtube-nocookie.com/embed/5"}, "youtube", "https://www.youtube.com/watch?v=5", list, true},
		{store.Origin{Address: "https://clips.twitch.tv/5"}, "twitchclips", "https://www.twitch.tv/a/clip/5", list, true},
		{store.Origin{Address: "https://player.twitch.tv/?video=5"}, "twitchvod", "https://www.twitch.tv/videos/5", list, true},
		{store.Origin{Address: "https://vk.com/video5"}, "vk", "https://vkvideo.ru/video5", list, true},
		{store.Origin{Address: "https://vkvideo.ru/video5"}, "vk", "https://vk.com/video5", list, true},
		{store.Origin{Address: "https://de.xhamster2.com/videos/5"}, "xhamster", "https://xhamster.com/videos/5", list, true},
		{store.Origin{Address: "https://m.x-site.co.uk/5"}, "xsite", "https://new.test/5", list, true},
		{store.Origin{Address: "wsj:5"}, "wsj", "https://www.wsj.com/video/5", list, true},
		{store.Origin{Address: "https://hclips.com/videos/5"}, "hclips.com", "https://www.hclips.com/videos/5/a", list, true},
		// Different sites.
		{store.Origin{Address: "https://hclips.com/videos/5"}, "hotmovs.com", "https://hotmovs.com/videos/5", list, false},
		{store.Origin{Address: "https://dplay.se/5"}, "dplay.dk", "https://dplay.dk/5", list, false},
		{store.Origin{Address: "https://one.23video.com/5"}, "two.23video.com", "https://two.23video.com/5", list, false},
		{store.Origin{Address: "https://other.test/vimeo/5"}, "vimeo", "https://vimeo.com/5", list, false},
		{store.Origin{Address: "https://vimeo.other.test/5"}, "vimeo", "https://vimeo.com/5", list, false},
		{store.Origin{Address: "https://bar.br/5"}, "br", "https://www.br.de/5", list, false},
		{store.Origin{Address: "https://abc.com/5"}, "abcotvs", "https://abc7news.com/5", list, false},
		{store.Origin{Address: "https://nohost/5"}, "vimeo", "https://vimeo.com/5", list, false},
		{store.Origin{}, "vimeo", "https://vimeo.com/5", list, false},

		// The address of the source or of the file says it.
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://www.art.test/ann"}, "art", "https://art.test/p/5", list, true},
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://www.art.test/ann"}, "art", "https://moved.test/p/5", list, true},
		{store.Origin{Address: "https://cdn5.art.test/5.jpg", Source: list}, "art", "https://art.test/p/5", "https://b.test/list", true},
		{store.Origin{Address: "https://cdn1.art.test/5.jpg"}, "art9", "https://cdn27.art.test/5.jpg", list, true},
		{store.Origin{Address: "https://tube1.test/5.mp4"}, "tube", "https://tube2.test/5.mp4", list, true}, // named so
		{store.Origin{Address: "https://box1.test/5.mp4"}, "other", "https://box2.test/5.mp4", list, false},

		// Posts on one site that count differently.
		{store.Origin{Address: "https://kemono.cr/patreon/user/1/post/5"}, "kemono/patreon", "https://kemono.cr/patreon/user/1/post/5", list, true},
		{store.Origin{Address: "https://kemono.cr/fanbox/user/1/post/5"}, "kemono/patreon", "https://kemono.cr/patreon/user/1/post/5", list, false},
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://Ann.tistory.com"}, "tistory/ann", "https://cdn.test/new.jpg", "https://ann.tistory.com/", true},
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://bob.tistory.com"}, "tistory/ann", "https://cdn.test/new.jpg", "https://ann.tistory.com/", false},
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://vk.com/ann"}, "vk/77", "https://cdn.test/new.jpg", "https://vk.com/ann", true}, // one source
		{store.Origin{Address: "https://cdn.test/5.jpg", Source: "https://vk.com/ann"}, "vk/88", "https://cdn.test/new.jpg", "https://vk.com/bob", false},
	} {
		if got := sameSite(c.saved, DiscoveredEntry{Site: c.site, SourceURL: c.address}, c.source); got != c.want {
			t.Errorf("%+v and %s at %s from %s: same site = %v, want %v", c.saved, c.site, c.address, c.source, got, c.want)
		}
	}
}

// Two sites can use the same number, also in one listing.
func TestSameNumberOnOtherSites(t *testing.T) {
	for extractor, listing := range map[string]string{
		store.ExtractorYTDLP: `echo '{"id":"12345","title":"A","extractor_key":"Vimeo","webpage_url":"https://vimeo.com/12345"}'
echo '{"id":"12345","title":"B","extractor_key":"Other","webpage_url":"https://other.test/v/12345"}'
`,
		store.ExtractorGalleryDL: `case "$*" in
*--dump-json*)
  echo '[3, "https://cdn.a.test/1.jpg", {"title": "A", "category": "one", "id": 12345, "num": 1, "extension": "jpg"}]'
  echo '[3, "https://cdn.b.test/1.jpg", {"title": "B", "category": "two", "id": 12345, "num": 1, "extension": "jpg"}]'
  exit ;;
esac
for page; do :; done
while [ "$1" != -D ]; do shift; done
echo "$page" > "$2/file.jpg"
`,
	} {
		t.Run(extractor, func(t *testing.T) {
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/list", Extractor: extractor, IncludeImages: true})
			for i, want := range []int{2, 0, 0} {
				if job, _ := r.pull(listing); job.Discovered != want || job.ErrorMessage != "" {
					t.Errorf("pull %d: %s (%s), want %d queued", i+1, job.Message, job.ErrorMessage, want)
				}
				if i > 0 {
					continue
				}
				items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
				if err != nil || len(items) != 2 {
					t.Fatalf("items = %+v, %v", items, err)
				}
				if extractor == store.ExtractorGalleryDL {
					files := map[string]string{"A": "https://cdn.a.test/1.jpg\n", "B": "https://cdn.b.test/1.jpg\n"}
					for _, item := range items {
						if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || string(got) != files[item.Title] {
							t.Errorf("%s has the file %q (%v)", item.Title, got, err)
						}
					}
				}
				if err := r.mgr.RejectItem(t.Context(), items[0].ID); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Channel listings have no exact dates, so the date comes with the download.
func TestDateFromDownload(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformYouTube, InputURL: "https://www.youtube.com/@demo"})
	const tool = `for arg; do
  case $arg in
  --flat-playlist) list=1 ;;
  --write-info-json) info=1 ;;
  *approximate_date) date=',"timestamp":1700000000' ;;
  */%*) dir=${arg%/*} ;;
  esac
done
if [ -n "$list" ]; then
  echo "{\"id\":\"$ID\",\"title\":\"$ID\",\"webpage_url\":\"https://www.youtube.com/watch?v=$ID\"$date}"
  exit
fi
printf "$ID" > "$dir/$ID.mp4"
[ -n "$info" ] && echo '{"id":"'$ID'","upload_date":"20210304","timestamp":1614823200}' > "$dir/$ID.info.json"
exit 0
`
	find := func(id string) store.Item {
		t.Helper()
		items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Query: id})
		if err != nil || len(items) != 1 {
			t.Fatalf("items = %+v, %v", items, err)
		}
		return items[0]
	}

	t.Setenv("ID", "later")
	r.pull(tool)
	item := find("later")
	if item.PublishedAt != "2023-11-14T22:13:20Z" {
		t.Errorf("listed date = %q, want yt-dlp's estimate", item.PublishedAt)
	}
	if _, err := r.mgr.ApproveItem(t.Context(), item.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5e9, func() bool { item = find("later"); return item.Status != store.StatusDownloading })
	if item.PublishedAt != "2021-03-04T02:00:00Z" || !strings.HasPrefix(filepath.Base(item.LibraryPath), "2021-03-04_") {
		t.Errorf("approved with date %q as %q (%s)", item.PublishedAt, item.LibraryPath, item.ErrorMessage)
	}

	// A post keeps its own date, whatever the date of the video it links to.
	for listed, want := range map[string]string{"2019-01-02T03:04:05Z": "2019-01-02T03:04:05Z", "": "2021-03-04T02:00:00Z"} {
		name := "post" + listed[:min(4, len(listed))]
		link := "https://site.test/" + name
		added, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
			CreatorID: 1, Platform: store.PlatformGeneric, SourceItemID: name, SourceURL: link, CanonicalURL: link, Title: name,
			MediaType: store.MediaVideo, RemoteMediaURL: link, PublishedAt: listed,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.mgr.ApproveItem(t.Context(), added.ID, nil, false); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5e9, func() bool {
			item, _ = r.st.GetItem(t.Context(), added.ID)
			return item.Status != store.StatusDownloading
		})
		if item.PublishedAt != want || !strings.HasPrefix(filepath.Base(item.LibraryPath), want[:10]) {
			t.Errorf("a post of %q has the date %q and the file %q (%s)", listed, item.PublishedAt, item.LibraryPath, item.ErrorMessage)
		}
	}

	t.Setenv("ID", "staged")
	r.src.StageVideos = true
	if err := r.st.UpdateSource(t.Context(), r.src); err != nil {
		t.Fatal(err)
	}
	r.pull(tool)
	if item := find("staged"); item.StagedPath == "" || item.PublishedAt != "2021-03-04T02:00:00Z" {
		t.Errorf("staged with date %q (%q)", item.PublishedAt, item.StagedPath)
	}
}

// gallery-dl gives no thumbnail for videos on X, and yt-dlp none for those of
// sites it doesn't know, so one is made from the video.
func TestThumbnailFromRemoteVideo(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}
	dir := t.TempDir()
	for name, picture := range map[string]string{"clip": "testsrc2=duration=2", "short": "testsrc2=duration=0.5", "split": "testsrc=duration=2", "get": "smptebars=duration=2", "hash": "testsrc2=duration=1.5", "black": "color=black:duration=2"} {
		cmd := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", picture+":size=64x48:rate=10", "-pix_fmt", "yuv420p", filepath.Join(dir, name+".mp4"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	const post = "https://x.com/demo/status/1"
	files := http.FileServer(http.Dir(dir))
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Added") != "" {
			t.Errorf("an address added a header to the request for %s", r.URL)
		}
		want := post
		if r.URL.Path == "/split.mp4" {
			want = ""
		}
		if r.Referer() != want || r.UserAgent() != userAgent {
			t.Errorf("asked with referer %q and user agent %q", r.Referer(), r.UserAgent())
		}
		if r.URL.Path == "/get" {
			r.URL.Path = "/get.mp4"
		}
		files.ServeHTTP(w, r)
	}))
	defer site.Close()

	mgr, _ := reviewSetup(t, "", "")
	mgr.cfg.FFmpegBin = ffmpeg
	onX := func(name string) DiscoveredEntry {
		return DiscoveredEntry{
			Platform: store.PlatformTwitter, SourceItemID: name, MediaType: store.MediaVideo,
			SourceURL: post, CanonicalURL: post + "#" + name, RemoteMediaURL: site.URL + "/" + name + ".mp4",
		}
	}
	const added = " HTTP/1.1\r\nX-Added: 1\r\nX-Rest:"
	split, hash, splitVideo := onX("split"), onX("hash"), onX("clip")
	split.SourceURL += added
	hash.SourceURL += "#" + added
	hash.RemoteMediaURL += "#" + added
	splitVideo.SourceItemID, splitVideo.CanonicalURL = "split video", post+"#split-video"
	splitVideo.VideoURL, splitVideo.Ext = splitVideo.RemoteMediaURL+"?"+added, "mp4"
	onPage, _ := parseYTDLPLine(fmt.Appendf(nil, `{"id": "page", "extractor_key": "HTML5MediaEmbed", "webpage_url": %q, "url": "%s/clip.mp4"}`, post, site.URL), store.PlatformGeneric, PullTarget{})
	byID, _ := parseYTDLPLine(fmt.Appendf(nil, `{"id": "get", "ext": "mp4", "extractor_key": "HTML5MediaEmbed", "webpage_url": %q, "playlist_webpage_url": %q, "playlist_index": 2, "url": "%s/get?id=5"}`, post, post, site.URL), store.PlatformGeneric, PullTarget{})
	for _, c := range []struct {
		name                       string
		entry                      DiscoveredEntry
		wantThumb, wantFingerprint bool
	}{
		{"clip", onX("clip"), true, true},
		{"short", onX("short"), true, true},
		{"black", onX("black"), true, false}, // like every other video that starts black
		{"missing", onX("missing"), false, false},
		{"page", onPage, true, true},
		{"split", split, true, true},
		{"hash", hash, true, true},
		{"split video", splitVideo, false, false},
		{"without extension", byID, true, true},
	} {
		name, entry := c.name, c.entry
		if res, err := mgr.ingestDiscovered(t.Context(), store.Source{CreatorID: 1, CreatorSlug: "demo"}, entry); err != nil || !res.added {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
		items, _, err := mgr.store.ListItems(t.Context(), store.ItemFilter{Sort: "fetched", Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got := items[0]; (mgr.ThumbFile(got) != "") != c.wantThumb || (got.PHash != "") != c.wantFingerprint {
			t.Errorf("%s has thumbnail %q and fingerprint %q, want them: %v, %v", name, got.ThumbPath, got.PHash, c.wantThumb, c.wantFingerprint)
		}
	}
}

func TestWebAddress(t *testing.T) {
	for raw, want := range map[string]string{
		"https://site.test/get?id=5#t=2":  "https://site.test/get?id=5",
		"http://site.test/\r\nX-Added: 1": "",
		"http://site.test/#\r\nX-Added:1": "http://site.test/",
		"tcp://127.0.0.1:22":              "",
		"tcp://0.0.0.0:8000?listen=1":     "",
		"file:///etc/hostname":            "",
		"ytdl:https://site.test/":         "",
		"":                                "",
	} {
		if got := webAddress(raw); got != want {
			t.Errorf("webAddress(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSetSourceInput(t *testing.T) {
	for _, c := range []struct {
		platform, typed   string
		want, url, refuse string
	}{
		{"", "https://x.com/demo/", store.PlatformTwitter, "https://x.com/demo", ""},
		{"", " youtube.com/@demo ", store.PlatformYouTube, "https://www.youtube.com/@demo", ""},
		{store.PlatformInstagram, "@de.mo", store.PlatformInstagram, "https://www.instagram.com/de.mo/", ""},
		{"", "@de.mo", "", "", "choose which site"},
		{"", "demo", "", "", "choose which site"},
		{store.PlatformGeneric, "@demo", "", "", "choose which site"},
		{store.PlatformGeneric, "http://localhost/feed", store.PlatformGeneric, "http://localhost/feed", ""},
		{store.PlatformGeneric, "myserver/feed", store.PlatformGeneric, "https://myserver/feed", ""},
		{store.PlatformTwitter, "  ", "", "", "enter a handle"},
	} {
		src := store.Source{Platform: c.platform, IncludeVideos: true}
		err := SetSourceInput(&src, c.typed)
		if c.refuse != "" {
			if err == nil || !strings.Contains(err.Error(), c.refuse) || src.InputURL != "" {
				t.Errorf("SetSourceInput(%q, %q) = %v, want an error with %q", c.platform, c.typed, err, c.refuse)
			}
			continue
		}
		if err != nil || src.Platform != c.want || src.InputURL != c.url || src.Label != strings.TrimSpace(c.typed) {
			t.Errorf("SetSourceInput(%q, %q) = %+v, %v; want %s on %s", c.platform, c.typed, src, err, c.url, c.want)
		}
	}
	if err := SetSourceInput(&store.Source{}, "https://x.com/demo"); err == nil {
		t.Error("a source without any content type is accepted")
	}
}
