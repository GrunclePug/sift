package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
  --filter) n=${2#*== } n=${n%% *} ;;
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
		{"Instagram story", store.PlatformInstagram, store.MediaVideo, "https://www.instagram.com/stories/demo/CAR_9/", "", site.URL + "/3.mp4", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"Instagram highlight", store.PlatformInstagram, store.MediaVideo, "https://www.instagram.com/s/aGlnaA==?story_media_id=CAR_9", "", site.URL + "/3.mp4", "gallery-dl 1", ""},
		{"X video 1 by yt-dlp", store.PlatformTwitter, store.MediaVideo, tweet, "", "ytdl:https://x.com/i/web/status/1", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"X video 2 by yt-dlp", store.PlatformTwitter, store.MediaVideo, tweet, "#2", "ytdl:https://x.com/i/web/status/1", "gallery-dl 2", ""},
		{"video 2 of a page with a fragment", store.PlatformGeneric, store.MediaVideo, "https://site.test/clips#top", "#2", "https://site.test/clips/2", "gallery-dl 2", ""},
		{"page with a number", store.PlatformGeneric, store.MediaVideo, "https://site.test/clips#3", "", "https://site.test/clips/1", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"picture 2 without a post", store.PlatformGeneric, store.MediaImage, site.URL + "/2.jpg", "#2", site.URL + "/2.jpg", "gallery-dl '2'", ""},
		{"video 2 without a post", store.PlatformGeneric, store.MediaVideo, "https://site.test/2.mp4", "#2", "https://site.test/2.mp4", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"X video 1", store.PlatformTwitter, store.MediaVideo, tweet, "", site.URL + "/1.mp4", "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"X video 2", store.PlatformTwitter, store.MediaVideo, tweet, "#2", site.URL + "/2.mp4", "gallery-dl 2", ""},
		{"X link to YouTube", store.PlatformTwitter, store.MediaVideo, tweet + "2", "#2", "ytdl:" + tube, "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"YouTube", store.PlatformYouTube, store.MediaVideo, tube, "", tube, "yt-dlp 1", "https://cdn.test/yt-1.mp4"},
		{"video 2 of a page", store.PlatformGeneric, store.MediaVideo, "https://site.test/clips#top", "#2", "https://site.test/clips#top", "yt-dlp 2", "https://cdn.test/yt-2.mp4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.mediaType == store.MediaImage {
				t.Setenv("IMAGES", "1")
			}
			entry := DiscoveredEntry{
				Platform: c.platform, SourceItemID: "CAR_9", MediaType: c.mediaType, SourceURL: c.post, CanonicalURL: c.post + c.number, RemoteMediaURL: c.link,
			}
			src := store.Source{Platform: c.platform, CreatorSlug: "demo"}
			if c.platform == store.PlatformGeneric {
				src.Extractor = store.ExtractorGalleryDL
			}
			check := func(how, path string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s: %v", how, err)
				} else if got, err := os.ReadFile(path); err != nil || string(got) != c.file {
					t.Errorf("%s got %q (%v), want %q", how, got, err, c.file)
				}
			}

			file, err := mgr.downloadApprovedMedia(t.Context(), src, entry.item(), t.TempDir())
			check("approving", file.Path, err)

			var staged Downloaded
			if c.mediaType == store.MediaImage {
				staged.Path, _, err = mgr.stageImage(t.Context(), src, entry)
			} else {
				staged, _, err = mgr.stageVideo(t.Context(), src, entry)
			}
			path, _ := media.ResolveContained(mgr.cfg.MediaDir, staged.Path)
			check("staging", path, err)
		})
		if c.mediaType == store.MediaImage {
			continue
		}
		item := store.UpsertItemInput{
			CreatorID: 1, Platform: c.platform, SourceItemID: "CAR_9", SourceURL: c.post, CanonicalURL: c.post + c.number, MediaType: c.mediaType, RemoteMediaURL: c.link,
		}
		added, _, err := mgr.store.InsertPendingItem(t.Context(), item)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := mgr.ResolveStream(t.Context(), added.ID)
		if stream.Video.URL != c.plays || (c.plays == "") != errors.Is(err, errLinkExpired) {
			t.Errorf("%s plays %q (%v), want %q", c.name, stream.Video.URL, err, c.plays)
		}
		if _, err := mgr.store.DeleteItem(t.Context(), added.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// Stories are numbered among those that are online, so the number of one
// changes when another expires. Their own IDs don't.
func TestStoriesKeepTheirIdentity(t *testing.T) {
	read := func(kind, address, id string, num int) DiscoveredEntry {
		t.Helper()
		line := fmt.Sprintf(`[3, "https://cdn.test/%s.jpg", {"type": %q, "post_url": %q, "post_shortcode": "USER", "media_id": %q, "num": %d}]`, id, kind, address, id, num)
		entries, errs, _, _ := parseGalleryDLLine([]byte(line), store.PlatformInstagram, "", "")
		if len(entries) != 1 || len(errs) > 0 {
			t.Fatalf("%s: %+v, %v", line, entries, errs)
		}
		return entries[0]
	}
	const story, highlight = "https://www.instagram.com/stories/demo/", "https://www.instagram.com/stories/highlights/17/"
	for _, c := range []struct {
		entry       DiscoveredEntry
		id, address string
	}{
		{read("story", story, "1002", 2), "1002", story + "1002/"},
		{read("story", story, "1002", 1), "1002", story + "1002/"}, // the first one expired
		{read("highlight", highlight, "1003", 3), "1003", "https://www.instagram.com/s/aGlnaGxpZ2h0OjE3?story_media_id=1003"},
		{read("post", "https://www.instagram.com/p/CAR/", "1004", 2), "USER_2", "https://www.instagram.com/p/CAR/"},
	} {
		if e := c.entry; e.SourceItemID != c.id || e.SourceURL != c.address {
			t.Errorf("read %s at %s, want %s at %s", e.SourceItemID, e.SourceURL, c.id, c.address)
		}
	}

	// Stories from before that only have the number.
	mgr, add := reviewSetup(t, `echo '{"url":"https://cdn.test/other.mp4"}'`, "")
	old := add(store.UpsertItemInput{SourceItemID: "USER_1", SourceURL: story, MediaType: store.MediaVideo, RemoteMediaURL: "ytdl:" + story + "1.mp4"})
	if stream, err := mgr.ResolveStream(t.Context(), old.ID); !errors.Is(err, errLinkExpired) {
		t.Errorf("an old story plays %q (%v)", stream.Video.URL, err)
	}
	if file, err := mgr.downloadApprovedMedia(t.Context(), store.Source{}, old, t.TempDir()); !errors.Is(err, errLinkExpired) {
		t.Errorf("an old story downloads %q (%v)", file.Path, err)
	}
}

// Stories come oldest first. The known ones count as one post, so that a pull
// doesn't stop before it gets to the new ones.
func TestPullReachesNewStories(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformInstagram, InputURL: "https://www.instagram.com/stories/demo/"})
	r.mgr.incrementalStopPosts = 2
	tool := func(ids string) string {
		return `for arg; do [ "$arg" = --version ] && exit; done
for id in ` + ids + `; do
  n=$((n+1))
  echo '[3, "ytdl:https://cdn.test/'$id'.mp4", {"type": "story", "post_url": "https://www.instagram.com/stories/demo/", "post_shortcode": "USER", "media_id": "'$id'", "num": '$n', "extension": "mp4"}]'
done
`
	}
	r.pull(tool("1001 1002 1003"))
	job, _ := r.pull(tool("1001 1002 1003 1004"))
	if items, total, err := r.st.ListItems(t.Context(), store.ItemFilter{}); err != nil || total != 4 {
		t.Errorf("the queue has %d stories, want 4 (%v, %s): %+v", total, err, job.Message, items)
	}
}

// gallery-dl evaluates the filter as Python. Files of a quoted post, and IDs
// that are no plain word, must not get through.
func TestGalleryFilter(t *testing.T) {
	const page, story = "https://x.com/demo/status/100", "https://www.instagram.com/stories/demo/"
	const highlight = "https://www.instagram.com/s/aGlnaGxpZ2h0OjE3?story_media_id=1001"
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed on PATH")
	}
	for _, c := range []struct {
		id, canonical, file string
		want                string
	}{
		{"100_2", page + "#2", "'tweet_id': 100, 'num': 2", "True"},
		{"100_2", page + "#2", "'tweet_id': 200, 'num': 2", "False"}, // quoted
		{"100_2", page + "#2", "'tweet_id': 100, 'num': 1", "False"},
		{"100_1", page, "'tweet_id': 100, 'num': 1", "True"},
		{"100", page, "'id': 100", "True"}, // a site that doesn't number files
		{"clip_1", page, "'id': 'clip_1'", "True"},
		{"clip_2", page + "#2", "'id': 'clip_2', 'num': 2", "False"}, // another post
		{"C-a_r_1", page, "'post_shortcode': 'C-a_r', 'post_id': 7, 'num': 1", "True"},
		{"'+exit()+'_1", page, "'num': 1", "True"},
		{"https://cdn.test/2.mp4", page + "#2", "'id': 'b', 'playlist_index': 2", "True"}, // through yt-dlp
		{"https://cdn.test/1.mp4", page, "'id': 'b', 'playlist_index': 2", "False"},
		{"art 100_1", page, "'id': 100, 'num': 1", "True"},
		{"art 100_1", page, "'id': 200, 'num': 1", "False"},
		{"art 100_1", page, "'id': 0, 'post_id': '00', 'num': 1", "False"},
		{"kemono/patreon 100", page, "'id': 100", "True"},
		{"my pic_2", page + "#2", "'id': 'my pic', 'num': 2", "True"}, // of 0.11.2, without a site
		{"art my pic_2", page + "#2", "'id': 'my pic', 'num': 2", "True"},
		{"https://cdn.test/a.jpg_1", page, "'num': 1", "True"},             // a post without an ID
		{"https://cdn.test/a.jpg", page, "'index': 987, 'num': 0", "True"}, // a site that counts from 0
		{"https://cdn.test/a.jpg", page, "'index': 987, 'num': 1", "False"},
		{"https://cdn.test/b.jpg_1", page + "#1", "'index': 987, 'num': 1", "True"},
		{"https://cdn.test/b.jpg_1", page + "#1", "'index': 987, 'num': 0", "False"},
		{"https://cdn.test/a.jpg_987", page + "#987", "'index': 987", "True"}, // DeviantArt
		{"1001", story + "1001/", "'post_shortcode': 'USER', 'media_id': '1001', 'num': 1", "True"},
		{"1001", story + "1001/", "'post_shortcode': 'USER', 'media_id': '1001p', 'num': 1", "False"}, // its preview
		{"1001p", story + "1001p/", "'post_shortcode': 'USER', 'media_id': '1001', 'num': 1", "False"},
		{"shows s2", showsPage + "#2", "'id': 's2', 'extractor_key': 'Shows', 'playlist_index': 3", "True"}, // it moved
		{"s2", showsPage + "#2", "'id': 's2', 'extractor_key': 'Shows', 'playlist_index': 3", "True"},
		{"shows s2", showsPage + "#2", "'id': 'new', 'extractor_key': 'Shows', 'playlist_index': 2", "False"},
		{`shows '\\"+exit()+'`, showsPage, `'id': '\'\\\\"+exit()+\'', 'extractor_key': 'Shows', 'playlist_index': 3`, "True"},
		{"1001", highlight, "'post_shortcode': '17', 'media_id': '1001', 'num': 1", "True"},
		{"1001", highlight, "'post_shortcode': '17', 'media_id': '1001p', 'num': 1", "False"},
	} {
		// yt-dlp's items have the address of their page as the link.
		address, _, _ := strings.Cut(c.canonical, "#")
		filter := galleryFilter(store.Item{
			Platform: DetectPlatform(address), SourceItemID: c.id, SourceURL: address, CanonicalURL: c.canonical, RemoteMediaURL: address,
		})
		out, err := exec.CommandContext(t.Context(), python, "-c", "import sys; print(eval(sys.argv[1], {}, {"+c.file+"}))", filter).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.want {
			t.Errorf("%s for %s = %s (%v), want %s", filter, c.file, got, err, c.want)
		}
	}
}

// An item without a number, or without a post, is known by the address of its file.
func TestGalleryFilterByAddress(t *testing.T) {
	const page, work = "https://a.test/post/100", "https://i.test/img/2026/123_p1.jpg"
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed on PATH")
	}
	hashed := "art 100#" + fileKey("https://cdn.test/f/b.jpg")
	for _, c := range []struct {
		id, post, number, link string
		file                   string
		want                   string
	}{
		{"pixiv 123_1", work, "", work, "'id': 123, 'num': 1, 'sift_address': '" + work + "'", "True"},
		{"pixiv 123_1", work, "", work, "'id': 123, 'num': 1, 'sift_address': 'https://i2.test/img/2026/123_p1.jpg?t=2#x'", "True"},
		{"pixiv 123_1", work, "", work, "'id': 123, 'num': 2, 'sift_address': 'https://i.test/img/2026/123_p2.jpg'", "False"},
		{"pixiv 123_1", work, "", work, "'id': 123, 'num': 11, 'sift_address': 'https://i.test/img/2026/123_p11.jpg'", "False"},
		{"pixiv 123", "https://i.test/img/123_ugoira1920x1080.zip", "", "https://i.test/img/123_ugoira1920x1080.zip", "'id': 123, 'num': 0, 'sift_address': 'https://i.test/img/123_ugoira1920x1080.zip'", "True"},
		{"pixiv 123", "https://i.test/img/123_ugoira1920x1080.zip", "", "https://i.test/img/123_ugoira1920x1080.zip", "'id': 124, 'num': 0, 'sift_address': 'https://i.test/img/124_ugoira1920x1080.zip'", "False"},
		{"X_1", "https://i.test/i/X.jpeg", "", "https://i.test/i/X.jpeg", "'id': 'X', 'sift_address': 'https://i.test/X.jpg'", "True"}, // Lensdump and Imgur
		{"X_1", "https://i.test/i/X.jpg", "", "https://i.test/i/X.jpg", "'id': 'X', 'sift_address': 'https://i.test/i/X?format=jpg'", "True"},
		{"a.b_1", "https://i.test/a.b.jpg", "", "https://i.test/a.b.jpg", "'sift_address': 'https://i.test/a.c.jpg'", "False"},
		{"pixiv 123_1", work, "", work, "'id': 123, 'num': 1", "False"},                              // gallery-dl before 1.18.2
		{"pixiv 123_1", work, "", "", "'id': 123, 'num': 1, 'sift_address': '" + work + "'", "True"}, // rejected by an old version
		{"pixiv 123_2", work, "#2", "https://i2.test/img/2026/123_p1.jpg?t=2", "'sift_address': '" + work + "'", "True"},
		{"a b_1", "https://a.test/it's \\ 1.jpg", "", "https://a.test/it's \\ 1.jpg", `'sift_address': "https://a.test/it's \\ 1.jpg"`, "True"},
		{hashed, page, "#" + fileKey("https://cdn.test/f/b.jpg"), "https://cdn.test/f/b.jpg?t=1", "'id': 100, 'sift_address': 'https://cdn.test/f/b.jpg'", "True"},
		{hashed, page, "#" + fileKey("https://cdn.test/f/b.jpg"), "https://cdn.test/f/b.jpg?t=1", "'id': 100, 'sift_address': 'https://cdn.test/f/a.jpg'", "False"},
		{hashed, page, "#" + fileKey("https://cdn.test/f/b.jpg"), "https://cdn.test/f/b.jpg?t=1", "'id': 100, 'sift_address': 'https://cdn.test/g/b.jpg'", "False"},
		{hashed, page, "#" + fileKey("https://cdn.test/f/b.jpg"), "ytdl:https://cdn.test/f/b.jpg", "'id': 100, 'sift_address': 'ytdl:https://cdn.test/f/b.jpg'", "True"},
		// The first file of a site that counts from 0.
		{"art 100", page, "", "https://cdn.test/a.jpg", "'id': 100, 'num': 0, 'sift_address': 'https://cdn.test/a2.jpg'", "True"},
		{"art 100", page, "", "https://cdn.test/a.jpg", "'id': 100, 'num': 1, 'sift_address': 'https://cdn.test/b.jpg'", "False"},
		// It was saved before gallery-dl numbered the files.
		{"art 100", page, "", "https://cdn.test/a.jpg", "'id': 100, 'num': 1, 'sift_address': 'https://cdn.test/a.jpg'", "True"},
		{"art 100", page, "", "https://cdn.test/a.jpg", "'id': 100, 'sift_address': 'https://cdn.test/a2.jpg'", "True"},
		{"pixhost 7595_1", "https://pixhost.test/show/7595/627_a.jpg", "", "", "'id': 7595, 'num': 1, 'sift_address': 'https://img.pixhost.test/7595/627_b.jpg'", "True"}, // a page, saved without its file
		{"art 100", page, "", "", "'id': 100, 'num': 1, 'sift_address': 'https://cdn.test/a.jpg'", "True"},
	} {
		filter := galleryFilter(store.Item{
			Platform: store.PlatformGeneric, SourceItemID: c.id, SourceURL: c.post, CanonicalURL: CanonicalizeURL(store.PlatformGeneric, c.post) + c.number, RemoteMediaURL: c.link,
		})
		out, err := exec.CommandContext(t.Context(), python, "-c", "import sys; print(eval(sys.argv[1], {}, {"+c.file+"}))", filter).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.want {
			t.Errorf("%s for %s = %s (%v), want %s", filter, c.file, got, err, c.want)
		}
	}
}

// Of several files, none is taken for the item's own.
func TestOnlyDownloadedFile(t *testing.T) {
	for _, c := range []struct {
		files       []string
		mediaType   string
		path, thumb string
		err         error
	}{
		{[]string{"a.jpg"}, store.MediaImage, "a.jpg", "", nil},
		{[]string{"a.jpg", "b.json", "c.txt", "d.jpg.part"}, store.MediaImage, "a.jpg", "", nil},
		{[]string{"a.jpg", "b.PNG"}, store.MediaImage, "", "", errSeveralFiles},
		{[]string{"a.jpg", "a.mp4"}, store.MediaImage, "a.jpg", "", nil},
		{[]string{"a.jpg", "a.mp4"}, store.MediaVideo, "a.mp4", "a.jpg", nil},
		{[]string{"a.jpg", "b.jpg", "a.mp4"}, store.MediaVideo, "a.mp4", "", nil},
		{[]string{"a.mp4", "b.webm"}, store.MediaShort, "", "", errSeveralFiles},
		{[]string{"a.mp4"}, store.MediaImage, "a.mp4", "", nil}, // the listing didn't say what it is
		{[]string{"a.mp4", "b.mp4"}, store.MediaImage, "", "", errSeveralFiles},
		{[]string{"a.zip"}, store.MediaImage, "", "", errNoMedia},
		{[]string{"a.jpg", "a.1.jpg"}, store.MediaImage, "a.1.jpg", "", nil}, // a post with the same picture twice
		{nil, store.MediaVideo, "", "", errNoMedia},
	} {
		dir := t.TempDir()
		for i, name := range c.files {
			content := make([]byte, i)
			if strings.HasSuffix(name, ".1.jpg") {
				content = nil // as the first one
			}
			if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		want := Downloaded{}
		if c.path != "" {
			want.Path = filepath.Join(dir, c.path)
		}
		if c.thumb != "" {
			want.Thumb = filepath.Join(dir, c.thumb)
		}
		if got, err := onlyDownloadedFile(dir, c.mediaType); got != want || !errors.Is(err, c.err) {
			t.Errorf("%s of %q = %+v, %v, want %+v, %v", c.mediaType, c.files, got, err, want, c.err)
		}
	}
}

func TestReferer(t *testing.T) {
	const page = "https://a.test/post"
	for address, want := range map[string]string{
		"https://i.pximg.net/img-original/img/2026/123_p1.jpg": "https://app-api.pixiv.net/",
		"https://img-sketch.pixiv.net/uploads/medium/1.jpg":    "https://sketch.pixiv.net/",
		"https://cdn.test/i.pximg.net/1.jpg":                   page,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if setReferer(req, page); req.Referer() != want {
			t.Errorf("%s gets %q, want %q", address, req.Referer(), want)
		}
	}
}

// The post can be there without the item's file.
func TestFileGoneFromPost(t *testing.T) {
	mgr, add := reviewSetup(t, "", "") // finds nothing
	mgr.cfg.GalleryDLBin = mgr.cfg.YTDLPBin
	item := add(store.UpsertItemInput{
		SourceItemID: "CAR_2", SourceURL: "https://www.instagram.com/p/CAR/", CanonicalURL: "https://www.instagram.com/p/CAR/#2",
		MediaType: store.MediaVideo, RemoteMediaURL: "ytdl:https://www.instagram.com/p/CAR/2.mp4",
	})
	if _, err := mgr.ResolveStream(t.Context(), item.ID); !errors.Is(err, errLinkExpired) {
		t.Errorf("playing = %v, want errLinkExpired", err)
	}
	for _, extractor := range []string{store.ExtractorYTDLP, store.ExtractorGalleryDL} {
		if _, err := mgr.downloadApprovedMedia(t.Context(), store.Source{Extractor: extractor}, item, t.TempDir()); !errors.Is(err, errLinkExpired) {
			t.Errorf("downloading with %s = %v, want errLinkExpired", extractor, err)
		}
	}

	const nothing, fails = "", "echo $0 needs a login; exit 4\n"
	for _, c := range []struct{ ytdlp, gallery, want string }{
		{fails, nothing, errLinkExpired.Error()}, // the post is there, without the file
		{nothing, fails, "gallery-dl needs a login"},
		{fails, fails, "yt-dlp needs a login"},
	} {
		dir := t.TempDir()
		mgr.cfg.YTDLPBin, mgr.cfg.GalleryDLBin = filepath.Join(dir, "yt-dlp"), filepath.Join(dir, "gallery-dl")
		writeTool(t, mgr.cfg.YTDLPBin, c.ytdlp)
		writeTool(t, mgr.cfg.GalleryDLBin, c.gallery)
		_, err := mgr.downloadApprovedMedia(t.Context(), store.Source{Extractor: store.ExtractorGalleryDL}, item, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("yt-dlp %q, gallery-dl %q: %v, want %q", c.ytdlp, c.gallery, err, c.want)
		}
	}
}

// Approving a rejected item takes its link from the preview, so that must not be
// of another file.
func TestRejectedPreviewOfGoneFile(t *testing.T) {
	const post = "https://www.instagram.com/p/CAR/"
	for _, c := range []struct {
		name, address, number string
		files                 int
		want                  bool
	}{
		{"post with one file", post, "", 1, true},
		{"post with other files", post, "", 2, false},
		{"file 2 of a post that has one now", post, "#2", 1, false},
		{"file 2 of one that counts from 0", post, "#1", 1, false},
		{"stories", "https://www.instagram.com/stories/demo/", "", 1, false},
	} {
		mgr, _ := reviewSetup(t, "", "")
		mgr.cfg.GalleryDLBin = filepath.Join(t.TempDir(), "gallery-dl")
		var script string
		for n := range c.files {
			script += fmt.Sprintf(`echo '[3, "https://cdn.test/%d.jpg", {"post_shortcode": "NEW", "num": %d, "extension": "jpg"}]'`+"\n", n, n+1)
		}
		writeTool(t, mgr.cfg.GalleryDLBin, script)
		rej := store.RejectedSource{Platform: store.PlatformInstagram, SourceItemID: "OLD_1", SourceURL: c.address, CanonicalURL: c.address + c.number}
		if err := mgr.resolvePostPreviews(t.Context(), rej); err != nil {
			t.Fatal(err)
		}
		if _, ok := mgr.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok != c.want {
			t.Errorf("%s: takes the file for the rejected one: %v, want %v", c.name, ok, c.want)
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
			_, _ = io.WriteString(w, "part\x00")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
		if r.URL.Path == "/stalls" {
			<-r.Context().Done()
		}
	}))
	defer site.Close()
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	if err := DownloadDirect(t.Context(), site.URL+"/slow", dst, "", maxVideoBytes); err != nil {
		t.Errorf("a slow download failed: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != strings.Repeat("part\x00", 8) {
		t.Errorf("downloaded %q", got)
	}
	for _, path := range []string{"/silent", "/stalls"} {
		if err := DownloadDirect(t.Context(), site.URL+path, dst, "", maxVideoBytes); !errors.Is(err, errStalled) {
			t.Errorf("%s = %v, want errStalled", path, err)
		}
	}
}

// Without an ID of its own, a picture is known by its address, and those of one
// folder can be long and alike.
func TestSimilarAddressesKeepTheirFiles(t *testing.T) {
	pictures := map[string][]byte{}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pictures[r.URL.RequestURI()])
	}))
	defer site.Close()
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://a.test/list", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
	var listing string
	for i, address := range []string{
		"/galleries/2026/pictures-of-a-long-walk-along-the-coast/one.png", "/galleries/2026/pictures-of-a-long-walk-along-the-coast/two.png",
		"/x?id=1", "/x/id/1",
	} {
		pictures[address] = makePNGBytes(t, 32+i, 32)
		listing += fmt.Sprintf(`echo '[3, "%s%s", {"title": %q, "extension": "png"}]'`+"\n", site.URL, address, address)
	}
	if job, _ := r.pull(listing); job.Discovered != len(pictures) {
		t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
	}
	items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(item store.Item) {
		t.Helper()
		if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || !bytes.Equal(got, pictures[item.Title]) {
			t.Errorf("%s (%s) has another file: %v", item.Title, item.Status, err)
		}
	}
	for _, item := range items {
		check(item)
	}
	for _, item := range items {
		if item, err = r.mgr.ApproveItem(t.Context(), item.ID, nil, false); err != nil || item.Status != store.StatusApproved {
			t.Fatalf("approving %s = %s, %v", item.Title, item.Status, err)
		}
	}
	for _, item := range items {
		if item, err = r.st.GetItem(t.Context(), item.ID); err != nil {
			t.Fatal(err)
		}
		check(item)
	}
}

// Servers can call a picture a page and a page a picture, or say nothing.
func TestDownloadRefusesWebPages(t *testing.T) {
	const page = "<!DOCTYPE html>\n<html><body>Sign in</body></html>"
	picture := string(encodePNG(t, makePatternImage(32, 32, 1)))
	for _, c := range []struct {
		name, file, contentType, answer string
		want                            bool
	}{
		{"page", "1.jpg", "text/html; charset=utf-8", page, false},
		{"page called a picture", "1.jpg", "image/jpeg", page, false},
		{"page without a type", "1.jpg", "", page, false},
		{"page for a video", "1.mp4", "video/mp4", page, false},
		{"page after blank lines", "1.jpg", "image/jpeg", strings.Repeat("\r\n", 1000) + page, false},
		{"page with a byte order mark", "1.jpg", "image/jpeg", "\ufeff" + page, false},
		{"page in XML", "1.jpg", "image/jpeg", `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"/>`, false},
		{"page with a drawing", "1.svg", "image/svg+xml", "<html><body><svg/></body></html>", false},
		{"page from a script", "image.php", "text/html", `<meta http-equiv="refresh" content="0;url=/login">`, false},
		{"page called an unknown picture", "1.avif", "image/avif", `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"/>`, false},
		{"page that a script calls a picture", "image.php", "image/jpeg", "\ufeff" + page, false},
		{"nothing for an unknown picture", "1.avif", "image/avif", "", false},
		{"message", "1.jpg", "application/json", `{"error": "link expired"}`, false},
		{"nothing", "1.jpg", "image/jpeg", "", false},
		{"picture", "1.png", "image/png", picture, true},
		{"picture called a page", "1.png", "text/html", picture, true},
		{"picture without a type", "1.png", "", picture, true},
		{"picture from a script", "image.php", "text/plain", picture, true},
		{"unknown picture", "1.avif", "", "\x00\x00\x00\x20ftypavif", true},
		{"video called text", "1.mp4", "text/plain", "\x00\x00\x00\x18ftypmp42", true},
		{"SVG", "1.svg", "image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg"/>`, true},
		{"SVG with a comment", "1.svg", "", `<!-- made by hand --><svg/>`, true},
		{"SVG with everything", "1.jpg", "text/html", "\ufeff" + `<?xml version="1.0" encoding="iso-8859-1"?>
<!-- made by hand --><!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "svg11.dtd" [<!ENTITY a "b">]><svg/>`, true},
		{"ZIP file", "1.zip", "application/zip", "PK\x03\x04", false},
		{"ZIP file called a picture", "1.jpg", "image/jpeg", "PK\x03\x04", false},
		{"document that is a ZIP file inside", "1.docx", "", "PK\x03\x04", true},
		{"text that comes with a post", "1.txt", "text/plain", "thank you", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"] = nil // so that Go doesn't add one
				if c.contentType != "" {
					w.Header().Set("Content-Type", c.contentType)
				}
				_, _ = io.WriteString(w, c.answer)
			}))
			defer site.Close()
			dir := t.TempDir()
			err := DownloadDirect(t.Context(), site.URL, filepath.Join(dir, c.file), "", maxImageBytes)
			got, _ := os.ReadFile(filepath.Join(dir, c.file))
			if c.want && (err != nil || string(got) != c.answer) {
				t.Errorf("saved %q, %v", got, err)
			}
			if left, _ := os.ReadDir(dir); !c.want && (!errors.Is(err, errNotMedia) || len(left) > 0) {
				t.Errorf("saved %v, %v, want errNotMedia", left, err)
			}

			// sift 0.11.2 saved them all, and then only the content can tell.
			saved := filepath.Join(dir, c.file)
			if err := os.WriteFile(saved, []byte(c.answer), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.name != "page from a script" && savedNotMedia(saved) == c.want {
				t.Errorf("as a saved file, it counts as media: %v, want %v", !c.want, c.want)
			}
		})
	}
}

// An expired link can lead to a web page. The post still has the file, or the
// item fails.
func TestWebPageForExpiredLink(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fresh.mp4" {
			_, _ = io.WriteString(w, "\x00fresh")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "<html>Sign in</html>")
	}))
	defer site.Close()
	const post = "https://www.instagram.com/p/CAR/"
	listing := func(file, download string) string {
		return `while [ $# -gt 0 ]; do
  case $1 in
  *--dump-json*) echo '[3, "` + site.URL + file + `", {"post_shortcode": "CAR", "num": 1, "post_url": "` + post + `"}]'; exit ;;
  -D) dir=$2 ;;
  esac
  shift
done
` + download
	}

	r := instagramRig(t)
	job, _ := r.pull(listing("/expired.jpg", "exit 1"))
	if job.Status != store.JobFailed || !strings.Contains(job.ErrorMessage, "1 item(s) could not be saved") {
		t.Errorf("pull without the file: %s, %q", job.Status, job.ErrorMessage)
	}
	if left := append(filesIn(t, r.mgr, "staging"), filesIn(t, r.mgr, "tmp")...); len(left) > 0 || r.tracked("CAR_1") {
		t.Errorf("saved %v, and the item: %v", left, r.tracked("CAR_1"))
	}
	if job, _ = r.pull(listing("/expired.jpg", `printf 'from the post' > "$dir/file.jpg"`)); job.Discovered != 1 {
		t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
	}
	items, _, err := r.st.ListItems(t.Context(), store.ItemFilter{})
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	if got, err := os.ReadFile(r.mgr.LocalFile(items[0])); string(got) != "from the post" {
		t.Errorf("staged %q (%v)", got, err)
	}

	for _, c := range []struct{ file, download, want string }{
		{"/fresh.mp4", "exit 1", "\x00fresh"},
		{"/expired.mp4", `printf 'from the post' > "$dir/file.mp4"`, "from the post"},
		{"/expired.mp4", "exit 1", ""},
	} {
		writeTool(t, r.tool, listing(c.file, c.download))
		item := store.Item{
			Platform: store.PlatformInstagram, SourceItemID: "CAR_1", SourceURL: post, CanonicalURL: post, MediaType: store.MediaVideo,
			RemoteMediaURL: site.URL + "/expired.mp4",
		}
		file, err := r.mgr.downloadApprovedMedia(t.Context(), r.src, item, t.TempDir())
		if got, _ := os.ReadFile(file.Path); string(got) != c.want || (err != nil) != (c.want == "") {
			t.Errorf("with %s in the post, approving saved %q (%v), want %q", c.file, got, err, c.want)
		}
	}
}

func stagedItem(t *testing.T, mgr *Manager, add func(store.UpsertItemInput) store.Item, id string) (store.Item, string) {
	t.Helper()
	rel := "staging/" + id + ".mp4"
	path := filepath.Join(mgr.cfg.MediaDir, rel)
	if err := os.WriteFile(path, []byte("\x00clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	return add(store.UpsertItemInput{
		SourceItemID: id, SourceURL: "https://www.instagram.com/p/" + id + "/", MediaType: store.MediaVideo, StagedPath: rel,
	}), path
}

func libraryFiles(t *testing.T, mgr *Manager) []string {
	t.Helper()
	return filesIn(t, mgr, "library")
}

func filesIn(t *testing.T, mgr *Manager, dir string) []string {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(filepath.Join(mgr.cfg.MediaDir, dir), func(path string, d os.DirEntry, err error) error {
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
		thumb := filepath.Join(t.TempDir(), "thumb.jpg")
		if err := os.WriteFile(thumb, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.finalizeLocalFile(t.Context(), item, path, thumb, nil, false); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("approving a %s item = %v, want ErrNotFound", name, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the file of a %s item did not go back: %v", name, err)
		}
	}
	if thumbs, _ := filepath.Glob(filepath.Join(mgr.cfg.MediaDir, "thumbs", "*", "*", "*")); len(thumbs) > 0 {
		t.Errorf("left thumbnails: %v", thumbs)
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
// for a copy of the first and deleted that path. If the first one fails, the
// second still has to save it.
func TestSamePostInTwoPulls(t *testing.T) {
	t.Run("both work", func(t *testing.T) { testSamePostInTwoPulls(t, false) })
	t.Run("the first fails", func(t *testing.T) { testSamePostInTwoPulls(t, true) })
}

func testSamePostInTwoPulls(t *testing.T, fails bool) {
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	var asked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		first := asked.Add(1) == 1
		arrived <- struct{}{}
		<-release
		if fails && first {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(encodePNG(t, makePatternImage(32, 32, 1)))
	}))
	defer site.Close()
	mgr, _ := reviewSetup(t, "", "")
	mgr.cfg.GalleryDLBin = "missing"
	src := store.Source{CreatorID: 1, CreatorSlug: "demo", Platform: store.PlatformInstagram, IncludeImages: true}
	entry := DiscoveredEntry{
		Platform: src.Platform, SourceItemID: "P_1", SourceURL: "https://www.instagram.com/p/P/", CanonicalURL: "https://www.instagram.com/p/P/",
		MediaType: store.MediaImage, RemoteMediaURL: site.URL + "/1.png",
	}
	first := make(chan error, 1)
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
		close(release)
		t.Fatalf("the second pull did not wait: %+v", res)
	case <-arrived:
		t.Error("the second pull downloads the post at the same time")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-first; (err != nil) != fails {
		t.Errorf("the first pull = %v, want it to fail: %v", err, fails)
	}
	if res := <-second; res.added != fails || res.skipped == fails {
		t.Errorf("the second pull = %+v, want it to save the post: %v", res, fails)
	}
	items, _, err := mgr.store.ListItems(t.Context(), store.ItemFilter{})
	if err != nil || len(items) != 1 || mgr.LocalFile(items[0]) == "" {
		t.Errorf("items = %+v, %v", items, err)
	}
	if rejected, _, err := mgr.store.IsRejectedOrTracked(t.Context(), src.Platform, "P_1", "", ""); err != nil || rejected {
		t.Errorf("the post is on the rejected list (%v)", err)
	}
}
