package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/grunclepug/sift/internal/store"
)

// Weibo and Fikfap have the ID of a post elsewhere, and links that expire. A pull
// recognizes their files by the ID, and what older versions saved by the part of
// the link that stays the same.
func TestFindPost(t *testing.T) {
	for _, release := range []string{"0.11.9", "now"} {
		t.Run(release, func(t *testing.T) {
			var turn atomic.Int64 // links of earlier ones are expired
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("Expires") != fmt.Sprint(turn.Load()) {
					http.Error(w, "expired", http.StatusForbidden)
					return
				}
				_, _ = fmt.Fprintf(w, "\x00file of %s", path.Base(linkedPath(r.URL.String())))
			}))
			defer site.Close()

			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://weibo.com/ann", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
			r.mgr.cfg.YTDLPBin = filepath.Join(t.TempDir(), "yt-dlp")
			list := func(n int64) {
				turn.Store(n)
				var lines []string
				weibo := func(num int, kind, link string) {
					lines = append(lines, fmt.Sprintf(`[3, "%s", {"category": "weibo", "type": "%s", "num": %d, "extension": "%s", "status": {"id": 4909000000000001, "date": "2026-12-25 02:00:00", "text_raw": "Snow"}}]`, link, kind, num, strings.TrimPrefix(path.Ext(linkedPath(link)), ".")))
				}
				weibo(1, "pic", fmt.Sprintf("%s/large/p1.jpg?Expires=%d", site.URL, n))
				weibo(2, "livephoto", fmt.Sprintf("%s/media/play?livephoto=https%%3A%%2F%%2Fus.sinaimg.cn%%2Fabc.mov&Expires=%d&ssig=s%[2]d", site.URL, n))
				weibo(3, "livephoto", fmt.Sprintf("%s/media/play?livephoto=https%%3A%%2F%%2Fus.sinaimg.cn%%2Fdef.mov&Expires=%d&ssig=s%[2]d", site.URL, n))
				weibo(4, "video", fmt.Sprintf("%s/o%d/vid1.mp4?label=mp4_1080p&Expires=%[2]d&ssig=s%[2]d", site.URL, n))
				fikfap := func(id int, title, file string) {
					lines = append(lines, fmt.Sprintf(`[3, "ytdl:%s/bcdn_token=t%d&token_path=%%2F%s/%[3]s/playlist.m3u8", {"category": "fikfap", "postId": %d, "label": "%s", "extension": "mp4"}]`, site.URL, n, file, id, title))
				}
				if n > 1 {
					fikfap(1429487, "Rain", "5c1e07aa")
				}
				fikfap(1429486, "Sun", "89218ae2")
				writeTool(t, r.tool, listing(lines...))
				writeTool(t, r.mgr.cfg.YTDLPBin, fmt.Sprintf(`for page; do :; done
case $page in *"/bcdn_token=t%d&"*) ;; *) echo "HTTP Error 403: Forbidden" >&2; exit 1 ;; esac
while [ $# -gt 0 ]; do
  case $1 in
  --dump-json) exec printf '{"url":"%%s"}' "$page" ;;
  -o) dir=${2%%/*} ;;
  esac
  shift
done
printf "stream %d" > "$dir/file.mp4"
`, n, n))
			}
			pull := func(want int) {
				t.Helper()
				id, err := r.mgr.EnqueuePullSourceFull(t.Context(), r.src.ID)
				if err != nil {
					t.Fatal(err)
				}
				if job, _ := r.finish(id); job.Discovered != want || job.ErrorMessage != "" {
					t.Fatalf("pull %d: %s (%s), want %d queued", turn.Load(), job.Message, job.ErrorMessage, want)
				}
			}

			list(1)
			pull(5)
			items := r.byID()
			if release == "0.11.9" {
				for id, item := range items {
					link := strings.TrimPrefix(item.RemoteMediaURL, "ytdl:")
					address, number := CanonicalizeURL(item.Platform, link), ""
					oldID := address
					if _, n, ok := strings.Cut(id, "_"); ok {
						oldID += "_" + n
						if n != "1" {
							number = "#" + n
						}
					}
					r.edit(fmt.Sprintf("UPDATE items SET source_item_id = '%s', source_url = '%s', canonical_url = '%s' WHERE id = %d", oldID, link, address+number, item.ID))
				}
			}
			picture, moving, rejected, video, stream := items["4909000000000001_1"], items["4909000000000001_2"], items["4909000000000001_3"], items["4909000000000001_4"], items["1429486"]
			if video.SourceURL != "https://weibo.com/detail/4909000000000001" || video.Title != "Snow" || video.PublishedAt != "2026-12-25T02:00:00Z" ||
				stream.SourceURL != "https://fikfap.com/post/1429486" || stream.Title != "Sun" {
				t.Errorf("items = %+v\n%+v", video, stream)
			}
			r.approve(picture)
			if err := r.mgr.RejectItem(t.Context(), rejected.ID); err != nil {
				t.Fatal(err)
			}

			list(2)
			pull(1)
			pull(0)
			after := r.byID()
			for id, item := range items {
				if after[id].ID != item.ID {
					t.Errorf("%s is %+v", id, after[id])
				}
			}
			if len(after) != len(items)+1 || after["1429487"].Title != "Rain" || len(r.rejected()) != 1 {
				t.Errorf("%d items and %d rejected", len(after), len(r.rejected()))
			}
			r.gets(r.approve(moving), "\x00file of abc.mov")

			list(3) // the links that the pull saved expire
			if got, err := r.mgr.ResolveStream(t.Context(), video.ID); err != nil || !strings.Contains(got.Video.URL, "/o3/vid1.mp4?") || got.Video.Headers["Referer"] != "https://weibo.com/" {
				t.Errorf("playing the video = %+v, %v", got, err)
			}
			if got, err := r.mgr.ResolveStream(t.Context(), stream.ID); err != nil || !strings.Contains(got.Video.URL, "/bcdn_token=t3&") {
				t.Errorf("playing the stream = %+v, %v", got, err)
			}
			r.gets(r.approve(video), "\x00file of vid1.mp4")
			r.restores(r.rejection("4909000000000001_3"), "\x00file of def.mov")
			if _, err := os.Stat(r.mgr.LocalFile(picture)); r.byID()["4909000000000001_1"].Status != store.StatusApproved {
				t.Errorf("the picture is gone: %v", err)
			}
		})
	}
}

func TestOldFile(t *testing.T) {
	for event, want := range map[string]string{
		// Without the ID of its post, a file is still known by its address.
		`[3, "https://weibo.com/ajax/common/download?pid=1", {"category": "weibo", "pid": "1", "extension": "jpg"}]`: "",
		`[3, "https://cdn.test/1.jpg", {"category": "weibo", "status": "sent", "extension": "jpg"}]`:                 "",
		// Without a name, only the complete ID of before tells which file it is.
		`[3, "https://video.test/media/play?b=1&a=2", {"category": "weibo", "status": {"id": 5}, "num": 3, "extension": "mp4"}]`: "https://video.test/media/play?a=2&b=1_3",
		`[3, "https://cdn.test/a/original?b=1", {"category": "fikfap", "postId": 5, "extension": "mp4"}]`:                        "https://cdn.test/a/original?b=1",
		`[3, "https://cdn.test/a%20b/c%2Dd.mp4?b=1", {"category": "fikfap", "postId": 5, "extension": "mp4"}]`:                   "a%20b/c%2Dd.mp4", // as in the ID
	} {
		if entry, ok := decodeGalleryDLEvent([]byte(event), store.PlatformGeneric, "", ""); !ok || entry.OldFile != want {
			t.Errorf("%s has %q, want %q", event, entry.OldFile, want)
		}
	}
}

// The first pull after the upgrade updates all old items, also those that come after
// posts it knows. One that is needed elsewhere at that time gets the next pull to
// do the same.
func TestPullOfOldFiles(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://fikfap.com/user/ann", Extractor: store.ExtractorGalleryDL})
	list := func(token string) string {
		var lines []string
		for i := range 5 {
			lines = append(lines, fmt.Sprintf(`[3, "ytdl:https://cdn.test/bcdn_token=%s/f%d/playlist.m3u8", {"category": "fikfap", "postId": %[2]d, "label": "%[2]d", "extension": "mp4"}]`, token, i+1))
		}
		return listing(lines...)
	}
	if job, _ := r.pull(list("a")); job.Discovered != 5 {
		t.Fatal(job.Message, job.ErrorMessage)
	}
	held := r.byID()["3"].ID
	r.edit("UPDATE items SET source_url = substr(remote_media_url, 6), canonical_url = substr(remote_media_url, 6), source_item_id = substr(remote_media_url, 6) WHERE title > 1")
	upgrade, err := os.ReadFile("../store/migrations/008_changing_ids.sql")
	if err != nil {
		t.Fatal(err)
	}
	r.edit(string(upgrade))
	if err := r.mgr.claimItems(held); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pull string
		old  int
	}{{"b", 1}, {"c", 0}} {
		if job, _ := r.pull(list(c.pull)); job.Discovered != 0 || (job.ErrorMessage != "") != (c.old > 0) {
			t.Fatal(job.Message, job.ErrorMessage)
		}
		old := 0
		for _, item := range r.byID() {
			if strings.Contains(item.SourceItemID, "://") {
				old++
				if item.ID != held {
					t.Errorf("pull %s: %+v", c.pull, item)
				}
			}
		}
		if old != c.old {
			t.Errorf("pull %s left %d old items, want %d", c.pull, old, c.old)
		}
		r.mgr.releaseItems(held)
	}
}

// If a post gives a stream in place of an expired file, the player can't read
// that by itself.
func TestStreamInPlaceOfFile(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler())
	defer site.Close()
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://weibo.com/ann", Extractor: store.ExtractorGalleryDL})
	const post = `{"category": "weibo", "status": {"id": 5}, "num": 1, "extension": "mp4"}`
	r.pull(listing(`[3, "` + site.URL + `/a.mp4", ` + post + `]`))
	r.mgr.cfg.YTDLPBin = filepath.Join(t.TempDir(), "yt-dlp")
	writeTool(t, r.mgr.cfg.YTDLPBin, `for page; do :; done; printf '{"url":"stream of %s"}' "$page"`)
	writeTool(t, r.tool, listing(`[3, "ytdl:`+site.URL+`/a.m3u8", `+post+`]`))
	if got, err := r.mgr.ResolveStream(t.Context(), r.byID()["5_1"].ID); err != nil || got.Video.URL != "stream of https://weibo.com/detail/5" {
		t.Errorf("playing = %+v, %v", got, err)
	}
}
