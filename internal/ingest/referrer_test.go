package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/grunclepug/sift/internal/store"
)

func TestReferrer(t *testing.T) {
	const cdn = "https://cdn.test/v/1.m3u8?token=secret"
	generic := func(id, page, link string) store.Item {
		return store.Item{Platform: store.PlatformGeneric, SourceItemID: id, SourceURL: page, RemoteMediaURL: link, MediaType: store.MediaVideo}
	}
	stream := func(id string) store.Item { return generic(id, cdn, "ytdl:"+cdn) }
	for name, c := range map[string]struct {
		item   store.Item
		source string // the address of the item's source, "" if it was deleted
		site   string // what yt-dlp gets, if anything
		direct string // what other requests name
	}{
		"post":                       {generic("art 5", "https://user:pass@www.art.test/ann/5?key=secret#2", "ytdl:"+cdn), "", "https://www.art.test/", ""},
		"post of another site":       {generic("art 5", "https://art.test/5", "ytdl:"+cdn), "https://feed.test/ann", "https://art.test/", ""},
		"Patreon":                    {stream("patreon 5_2"), "https://patreon.com/c/ann/posts", "https://www.patreon.com/", ""},
		"Patreon without its source": {stream("patreon 5_2"), "", "https://www.patreon.com/", ""},
		"Patreon until 0.11.3":       {stream("5_2"), "https://patreon.com/ann", "https://www.patreon.com/", ""},
		"Pawchive":                   {stream("pawchive/patreon 5_2"), "https://pawchive.st/patreon/user/1", "https://pawchive.pw/", ""},
		"sex.com":                    {stream(cdn), "https://sex.com/en/videos/5", "https://www.sex.com/", ""},
		"Tumblr":                     {generic("tumblr 5", "https://ann.tumblr.com/post/5", "https://va.test/1.mp4"), "https://ann.tumblr.com", "https://www.tumblr.com/", ""},
		"Tumblr until 0.11.3":        {generic("5", "https://ann.tumblr.com/post/5", "https://va.test/1.mp4"), "https://ann.tumblr.com", "https://www.tumblr.com/", ""},
		"file on the site":           {generic("https://www.art.test/1.mp4", "https://www.art.test/1.mp4", "https://www.art.test/1.mp4"), "https://art.test/a/5?key=secret", "https://art.test/", ""},
		"server of the site":         {generic("https://s1.art.test/1.mp4", "https://s1.art.test/1.mp4", "https://s1.art.test/1.mp4"), "https://www.art.test/a/5", "https://www.art.test/", ""},

		// The server may refuse the site of the source, but accept no referrer.
		"file elsewhere":            {stream("art 5"), "https://art.test/ann", "", "https://cdn.test/"},
		"other site":                {stream("art 5"), "https://feed.test/ann", "", "https://cdn.test/"},
		"other site with a number":  {stream("4chan 5"), "https://4.test/ann", "", "https://cdn.test/"},
		"unknown site":              {stream("5"), "https://feed.test/ann", "", "https://cdn.test/"},
		"unknown site and source":   {stream("art 5"), "", "", "https://cdn.test/"},
		"file without an extension": {generic("art 5", "https://cdn.test/play/4", "https://cdn.test/play/4"), "https://feed.test/ann", "", "https://cdn.test/"},
	} {
		src := store.Source{InputURL: c.source, Extractor: store.ExtractorGalleryDL}
		if got := itemSite(c.item, src); got != c.site {
			t.Errorf("%s: site = %q, want %q", name, got, c.site)
		}
		if got, want := referrer(cdn, c.item, src), c.site+c.direct; got != want {
			t.Errorf("%s: referrer = %q, want %q", name, got, want)
		}
	}

	post := store.Item{Platform: store.PlatformTwitter, SourceItemID: "5_1", SourceURL: "https://x.com/ann/status/5"}
	for link, want := range map[string]string{
		"https://i.pximg.net/img-original/img/2026/123_p1.jpg": "https://app-api.pixiv.net/",
		"https://img-sketch.pixiv.net/uploads/medium/1.jpg":    "https://sketch.pixiv.net/",
		"https://cdn.test/i.pximg.net/1.jpg":                   "https://x.com/",
	} {
		if got := referrer(link, post, store.Source{InputURL: "https://x.com/ann"}); got != want {
			t.Errorf("%s gets %q, want %q", link, got, want)
		}
	}
}

// A server that has the files of a post never learns which post it is.
func TestReferrerIsNoPost(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]int{}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests[r.URL.Path]++
		if got := r.Referer(); got != "https://www.art.test/" {
			t.Errorf("%s was requested from %q", r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("\xff\xd8\xff" + r.URL.Path))
	}))
	defer site.Close()
	count := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return requests[path]
	}

	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://feed.test/", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
	const post = `"category": "art", "id": 5, "post_url": "https://www.art.test/ann/5?key=secret"`
	if job, _ := r.pull(listing(
		`[3, "`+site.URL+`/1.jpg", {`+post+`, "num": 1, "extension": "jpg"}]`,
		`[3, "`+site.URL+`/2.mp4", {`+post+`, "num": 2, "extension": "mp4", "thumbnail": "`+site.URL+`/thumb.jpg"}]`,
	)); job.Discovered != 2 || count("/1.jpg") != 1 || count("/thumb.jpg") != 1 {
		t.Fatal(job.Message, job.ErrorMessage, requests)
	}
	items := r.byID()
	r.gets(r.approve(items["5_2"]), "\xff\xd8\xff/2.mp4")
	if err := r.mgr.RejectItem(t.Context(), items["5_1"].ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.mgr.FetchRejectedPreview(t.Context(), r.rejection("5_1")); err != nil || count("/1.jpg") != 2 {
		t.Errorf("the preview wasn't requested: %v", err)
	}
}

// referredStreams serves the streams /1.m3u8 and /2.m3u8, and /3.mp4, but only to
// visitors of Patreon. The parts of the streams are too.
func referredStreams(t *testing.T) *httptest.Server {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}
	dir := t.TempDir()
	for name, picture := range map[string]string{"1.m3u8": "testsrc2", "2.m3u8": "mandelbrot", "3.mp4": "smptebars"} {
		out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", picture+"=size=64x48:rate=10",
			"-t", "1", "-pix_fmt", "yuv420p", filepath.Join(dir, name)).CombinedOutput()
		if err != nil {
			t.Skipf("ffmpeg can't make a stream: %v: %s", err, out)
		}
	}
	files := http.FileServer(http.Dir(dir))
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Referer() != "https://www.patreon.com/" {
			http.Error(w, "for visitors of the site", http.StatusForbidden)
			return
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(site.Close)
	return site
}

// Videos whose server wants to know the site can be staged, played and approved, no
// matter which version saved them.
func TestStreamsNeedReferrer(t *testing.T) {
	ytdlp, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp not installed on PATH")
	}
	site := referredStreams(t)
	files := []string{"ytdl:" + site.URL + "/1.m3u8?token=a", "ytdl:" + site.URL + "/2.m3u8?token=b", site.URL + "/3.mp4"}
	var lines []string
	for i, link := range files {
		lines = append(lines, fmt.Sprintf(`[3, %q, {"title": "File %d", "category": "patreon", "id": 7, "num": %[2]d, "extension": "mp4"}]`, link, i+1))
	}
	for _, c := range []struct {
		name, edit string
		staged     bool
	}{
		{"staged", "", true},
		{"now", "", false},
		{"without its source", "UPDATE items SET source_id = NULL; DELETE FROM sources", false},
		{"0.11.2", "UPDATE items SET source_item_id = replace(source_item_id, 'patreon ', '')", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://patreon.com/ann", Extractor: store.ExtractorGalleryDL, StageVideos: c.staged})
			r.mgr.cfg.YTDLPBin = ytdlp
			if job, _ := r.pull(listing(lines...)); job.Discovered != len(files) || job.ErrorMessage != "" {
				t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
			}
			if c.edit != "" {
				r.edit(c.edit)
			}
			for id, item := range r.byID() {
				if c.staged {
					if r.mgr.LocalFile(item) == "" {
						t.Errorf("%s isn't staged", id)
					}
					continue
				}
				stream, err := r.mgr.ResolveStream(t.Context(), item.ID)
				if err != nil || !strings.HasPrefix(stream.Video.URL, site.URL) || stream.Video.Headers["Referer"] != "https://www.patreon.com/" {
					t.Errorf("playing %s = %+v, %v", id, stream, err)
				}
				item = r.downloaded(r.approve(item))
				if info, err := os.Stat(r.mgr.LocalFile(item)); err != nil || info.Size() == 0 {
					t.Errorf("%s has no file: %v (%s)", id, err, item.ErrorMessage)
				}
			}
		})
	}
}
