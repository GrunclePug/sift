package ingest

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// frame is one of an animation, as gallery-dl lists it.
type frame struct {
	File  string `json:"file"`
	Delay int    `json:"delay"` // in milliseconds
}

// zipOfFrames makes a ZIP file like those of Pixiv: a picture for each frame, each
// much brighter or darker than the one before.
func zipOfFrames(t *testing.T, delays ...int) ([]byte, []frame) {
	t.Helper()
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	var frames []frame
	for i, delay := range delays {
		frames = append(frames, frame{fmt.Sprintf("%06d.jpg", i), delay})
		file, err := archive.CreateHeader(&zip.FileHeader{Name: frames[i].File}) // not compressed, as there
		if err != nil {
			t.Fatal(err)
		}
		picture := image.NewRGBA(image.Rect(0, 0, 65, 49)) // H.264 can't have odd sizes
		for p := range picture.Pix {
			picture.Pix[p] = uint8(200 - i%2*160 - p/4%65/8*4)
		}
		if err := jpeg.Encode(file, picture, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), frames
}

// shownTimes returns when a video changes from one frame to the next, and when it
// ends, in milliseconds.
func shownTimes(t *testing.T, video string) (starts []int, end int) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=pts_time:format=duration", "-of", "json", video).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Frames []struct {
			Time json.Number `json:"pts_time"`
		} `json:"frames"`
		Format struct {
			Duration json.Number `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	pixels, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-i", video, "-fps_mode", "passthrough", "-vf", "scale=1:1", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
	if err != nil || len(pixels) != len(info.Frames) {
		t.Fatalf("%d pixels for %d frames, %v", len(pixels), len(info.Frames), err)
	}
	ms := func(seconds json.Number) int {
		s, _ := seconds.Float64()
		return int(s*1000 + 0.5)
	}
	for i, pixel := range pixels {
		if i == 0 || max(pixel, pixels[i-1])-min(pixel, pixels[i-1]) > 80 {
			starts = append(starts, ms(info.Frames[i].Time))
		}
	}
	return starts, ms(info.Format.Duration)
}

// pixivSite is a gallery-dl extractor for $1, a stand-in for Pixiv. It takes the
// address of an animation for the whole work, too.
const pixivSite = `from gallery_dl import text
from gallery_dl.extractor.common import Extractor, Message


class SiftTestPixivExtractor(Extractor):
    category = "pixiv"
    subcategory = "work"
    filename_fmt = "{id}_p{num}.{extension}"
    pattern = r"($1)/(?:users/1$|img-zip-ugoira/img/2026/01/02/03/04/05/(\w+)_)"
    example = "$1/users/1"

    def items(self):
        root, only = self.groups
        for work in self.request_json(root + "/works.json"):
            if only and str(work["id"]) != only:
                continue
            url = f"{root}/img-zip-ugoira/img/2026/01/02/03/04/05/{work['id']}_ugoira1920x1080.zip"
            work.update(num=0, count=1, type="ugoira", suffix="", _ugoira_frame_data=work["frames"], _http_adjust_extension=False)
            text.nameext_from_url(url, work)
            yield Message.Directory, "", work
            yield Message.Url, url, work
`

// The real tools make a video of an animation that shows every frame for as long
// as the site does, whatever the user has set gallery-dl to do.
func TestAnimations(t *testing.T) {
	tools := map[string]string{"gallery-dl": "", "ffmpeg": "", "ffprobe": ""}
	for name := range tools {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(name + " is not installed")
		}
		tools[name] = path
	}
	type work struct {
		ID     int     `json:"id"`
		Title  string  `json:"title"`
		Frames []frame `json:"frames"`
	}
	delays := map[string][]int{
		"even": {100, 100, 100, 100}, "uneven": {100, 50, 200, 70, 400}, "without a common divisor": {33, 77, 120, 41, 250, 16},
		"long": {1000, 3000, 500}, "short end": {83, 83, 2001, 84}, "single": {500},
	}
	var works []work
	files := map[string][]byte{}
	for title, times := range delays {
		w := work{ID: 100 + len(works), Title: title}
		files[fmt.Sprintf("/img-zip-ugoira/img/2026/01/02/03/04/05/%d_ugoira1920x1080.zip", w.ID)], w.Frames = zipOfFrames(t, times...)
		works = append(works, w)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/works.json" {
			_ = json.NewEncoder(w).Encode(works)
		} else if file, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(file)
		} else {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)

	const mp4 = `{"name": "ugoira", "extension": "mp4", "ffmpeg-args": ["-c:v", "libx264", "-preset", "ultrafast"]}`
	const webm = `{"name": "ugoira", "extension": "webm", "mode": "image2", "ffmpeg-args": ["-c:v", "libvpx"]}`
	for name, own := range map[string]string{ // $1 is a folder
		"no settings":     `"extractor": {`,
		"own videos":      `"downloader": {"part": false}, "extractor": {"archive": "$1/archive.db", "postprocessor-options": {"ffmpeg-args": ["-c:v", "libx264"]}, "pixiv": {"postprocessors": [` + mp4 + `]}, `,
		"other own video": `"downloader": {"part-directory": "$1/parts"}, "extractor": {"postprocess": false, "postprocessors": [` + mp4 + `, {"name": "metadata"}], "pixiv": {"work": {"postprocessors": [` + webm + `]}}, `,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for path, content := range map[string]string{
				"gallery-dl/config.json":   strings.ReplaceAll(`{`+own+`"module-sources": ["$1/sites", null]}}`, "$1", dir),
				"sites/sift_test_pixiv.py": strings.ReplaceAll(pixivSite, "$1", site.URL),
			} {
				path = filepath.Join(dir, path)
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: site.URL + "/users/1", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
			writeTool(t, r.tool, fmt.Sprintf(`HOME='%s' XDG_CONFIG_HOME='%[1]s' exec '%s' "$@"`, dir, tools["gallery-dl"]))
			r.mgr.cfg.FFmpegBin, r.mgr.cfg.FFprobeBin = filepath.Join(dir, "ffmpeg"), tools["ffprobe"]
			r.mgr.incrementalStopPosts = 100

			// ffmpeg can fail after it wrote a part of the video.
			writeTool(t, r.mgr.cfg.FFmpegBin, `for video; do :; done; echo "No space left" >&2; echo half > "$video"; exit 1`)
			if job, _ := r.finishWithin(r.start(), time.Minute); job.Discovered != 0 || !strings.Contains(job.ErrorMessage, "No space left") {
				t.Errorf("pull with a broken ffmpeg: %s (%s)", job.Message, job.ErrorMessage)
			}
			r.mgr.cfg.FFmpegBin = tools["ffmpeg"]
			if job, _ := r.finishWithin(r.start(), time.Minute); job.Discovered != len(works) || job.ErrorMessage != "" {
				t.Fatalf("pull: %s (%s)", job.Message, job.ErrorMessage)
			}
			for title, times := range delays {
				item := r.byTitle(title)
				total := 0
				var want []int
				for _, delay := range times {
					want = append(want, total)
					total += delay
				}
				if item.MediaType != store.MediaVideo || item.MimeType != "video/mp4" || int(item.DurationSeconds*1000+0.5) != total || item.Width != 64 {
					t.Errorf("%s is queued as %s, %s, %v s, %d wide", title, item.MediaType, item.MimeType, item.DurationSeconds, item.Width)
				}
				if starts, end := shownTimes(t, r.mgr.LocalFile(item)); !slices.Equal(starts, want) || end != total {
					t.Errorf("%s shows its frames at %v until %d, want %v until %d", title, starts, end, want, total)
				}
				if r.mgr.ThumbFile(item) == "" || item.PHash == "" {
					t.Errorf("%s has thumbnail %q and fingerprint %q", title, item.ThumbPath, item.PHash)
				}
				if stream, err := r.mgr.ResolveStream(t.Context(), item.ID); err != nil || stream.Video.URL != r.mgr.LocalFile(item) {
					t.Errorf("%s plays from %+v, %v", title, stream, err)
				}
			}
			if left := filesIn(t, r.mgr, "tmp"); len(left) > 0 {
				t.Errorf("left %v", left)
			}
			if left, _ := os.ReadDir(filepath.Join(dir, "parts")); len(left) > 0 {
				t.Errorf("left %v in a folder of the user", left)
			}

			// Approving keeps the video. If it is gone, a new one is made.
			item := r.byTitle("uneven")
			if err := os.Remove(r.mgr.LocalFile(item)); err != nil {
				t.Fatal(err)
			}
			for _, item := range []store.Item{item, r.byTitle("even")} {
				item = r.downloaded(r.approve(item))
				if starts, end := shownTimes(t, r.mgr.LocalFile(item)); filepath.Ext(item.LibraryPath) != ".mp4" || len(starts) != len(delays[item.Title]) || end != int(item.DurationSeconds*1000+0.5) {
					t.Errorf("approved %s is %s, %v until %d", item.Title, item.LibraryPath, starts, end)
				}
			}
			if job, _ := r.finishWithin(r.start(), time.Minute); job.Discovered != 0 || job.ErrorMessage != "" {
				t.Errorf("second pull: %s (%s)", job.Message, job.ErrorMessage)
			}
		})
	}
}

func (r *pullRig) byTitle(title string) store.Item {
	r.t.Helper()
	items, _, err := r.st.ListItems(r.t.Context(), store.ItemFilter{})
	i := slices.IndexFunc(items, func(item store.Item) bool { return item.Title == title })
	if err != nil || i < 0 {
		r.t.Fatalf("no item %q (%v)", title, err)
	}
	return items[i]
}

// ugoiraScript makes a stand-in for gallery-dl list an animation, and a picture
// that comes with ZIP files. It runs download to get the animation into $dir.
func ugoiraScript(site, download string) string {
	return `while [ $# -gt 0 ]; do
  case $1 in
  *--dump-json*) cat <<'EOF'
[3, "` + site + `/img-zip-ugoira/9_ugoira1920x1080.zip", {"category": "pixiv", "id": 9, "num": 0, "type": "ugoira", "extension": "zip", "title": "animation", "frames": [{"file": "000000.jpg", "delay": 60}, {"file": "000001.jpg", "delay": 90}]}]
[3, "` + site + `/a/1.jpg", {"category": "kemono", "service": "fanbox", "id": "5", "num": 1, "post_url": "https://kemono.test/post/5", "extension": "jpg", "title": "picture"}]
[3, "` + site + `/a/2.zip", {"category": "kemono", "service": "fanbox", "id": "5", "num": 2, "post_url": "https://kemono.test/post/5", "extension": "zip", "title": "attachment"}]
[3, "` + site + `/a/4.zip", {"category": "danbooru", "id": 6, "extension": "zip", "title": "animation elsewhere", "frames": [{"file": "000000.jpg", "delay": 60}]}]
[3, "` + site + `/a/3", {"category": "kemono", "service": "fanbox", "id": "5", "num": 3, "post_url": "https://kemono.test/post/5", "extension": "zip", "title": "attachment without an extension", "frames": []}]
[3, "ytdl:https://archive.test/details/films.zip", {"category": "ytdl", "extractor_key": "ArchiveOrg", "id": "films.zip", "title": "page of a video", "extension": null, "webpage_url": "https://archive.test/details/films.zip"}]
EOF
  exit ;;
  -D) dir=$2 ;;
  -o) options="$options $2" ;;
  esac
  shift
done
` + download + "\n"
}

// If there is no video of an animation, it isn't queued, and the job says why.
// The next pull tries again.
func TestAnimationWithoutVideo(t *testing.T) {
	site := fileSite(t)
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://pixiv.test/users/1", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
	r.mgr.incrementalStopPosts = 100
	r.mgr.cfg.FFmpegBin = "missing-ffmpeg"
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	const works = `echo frame > "$TMPDIR/000000.jpg"
case $options in *'"ffmpeg-location":"true"'*) echo video > "$dir/9_p0.mp4"; echo zip > "$dir/9_p0.zip" ;; *) exit 1 ;; esac
case $options in *'max(150-PTS'*) ;; *) exit 1 ;; esac`
	job, _ := r.pull(ugoiraScript(site.URL, works))
	if job.Discovered != 2 || !strings.Contains(job.ErrorMessage, `needs ffmpeg to become a video, but "missing-ffmpeg"`) {
		t.Errorf("without ffmpeg: %s (%s)", job.Message, job.ErrorMessage)
	}
	r.mgr.cfg.FFmpegBin = "true" // makes no thumbnail either
	for name, c := range map[string]struct{ download, want string }{
		"ffmpeg fails":          {`echo "Unknown encoder" >&2; echo zip > "$dir/9_p0.zip.part"`, "made no video of the animation (Unknown encoder)"},
		"ffmpeg breaks off":     {`echo half > "$dir/9_p0.mp4"; echo zip > "$dir/9_p0.zip.part"`, "made no video"},
		"no times":              {`echo zip > "$dir/9_p0.zip"`, "made no video"},
		"gone":                  {``, errLinkExpired.Error()},
		"gallery-dl fails":      {`echo "403 Forbidden"; exit 4`, "403 Forbidden"},
		"two different results": {`echo a > "$dir/9_p0.mp4"; echo b > "$dir/9_p0.1.mp4"`, errSeveralFiles.Error()},
	} {
		if job, _ := r.pull(ugoiraScript(site.URL, c.download)); job.Discovered != 0 || !strings.Contains(job.ErrorMessage, c.want) {
			t.Errorf("%s: %s (%s), want %q", name, job.Message, job.ErrorMessage, c.want)
		}
	}
	if left := append(filesIn(t, r.mgr, "tmp"), filesIn(t, r.mgr, "staging")...); len(left) != 1 {
		t.Errorf("left %v, want only the picture", left)
	}
	defer func() {
		if left, err := os.ReadDir(temp); err != nil || len(left) > 0 {
			t.Errorf("left the frames in %v (%v)", left, err)
		}
	}()
	if job, _ := r.pull(ugoiraScript(site.URL, works)); job.Discovered != 1 || job.ErrorMessage != "" {
		t.Errorf("with ffmpeg: %s (%s)", job.Message, job.ErrorMessage)
	}
	// The ZIP files that come with a post are left out, but not a page with a video.
	if items := r.allItems(); len(items) != 3 || items["1.jpg"].ID == 0 || items["films.zip"].MediaType != store.MediaVideo || items["9_ugoira1920x1080.zip"].MediaType != store.MediaVideo {
		t.Errorf("queued %+v", items)
	}

	// A rejected one has no file to play, but can be restored.
	animation := r.byTitle("animation")
	if err := r.mgr.RejectItem(t.Context(), animation.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mgr.ResolveStream(t.Context(), animation.ID); err == nil || !strings.Contains(err.Error(), "once it is downloaded") {
		t.Errorf("playing a rejected one = %v", err)
	}
	if job, _ := r.pull(ugoiraScript(site.URL, works)); job.Discovered != 0 || job.ErrorMessage != "" {
		t.Errorf("pull after rejecting it: %s (%s)", job.Message, job.ErrorMessage)
	}
	restored := r.restores(r.rejected()["animation"].ID, "video\n")
	if filepath.Ext(restored.LibraryPath) != ".mp4" {
		t.Errorf("restored as %s", restored.LibraryPath)
	}
}

// Older versions queued animations and attachments as ZIP files. They aren't queued
// again, nothing touches them, and they can't be approved as pictures.
func TestUpgradeZIPFiles(t *testing.T) {
	site := fileSite(t)
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://pixiv.test/users/1", Extractor: store.ExtractorGalleryDL, IncludeImages: true})
	r.mgr.incrementalStopPosts = 100
	r.mgr.cfg.FFmpegBin = "true"
	content, _ := zipOfFrames(t, 60, 90)
	content = slices.Concat([]byte("MZ"), content) // one that extracts itself, which doesn't start like others
	save := func(id, title, address, page, ext string, approved bool) store.Item {
		t.Helper()
		rel := media.StagedRelPath("demo", store.PlatformGeneric, id, ext)
		path := filepath.Join(r.mgr.cfg.MediaDir, rel)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, content, 0o600)); err != nil {
			t.Fatal(err)
		}
		post, _, _ := strings.Cut(page, "#")
		item, created, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
			CreatorID: r.src.CreatorID, SourceID: r.src.ID, Platform: store.PlatformGeneric, SourceItemID: id, Title: title, MediaType: store.MediaImage,
			SourceURL: post, CanonicalURL: page, RemoteMediaURL: address, StagedPath: rel, ThumbPath: rel,
		})
		if err != nil || !created {
			t.Fatal(created, err)
		}
		if approved {
			if err := r.st.MarkItemApproved(t.Context(), item.ID, rel, rel, 0, 0, 0, 1, "application/zip", "", "", nil, false); err != nil {
				t.Fatal(err)
			}
		}
		return item
	}
	ugoira := site.URL + "/img-zip-ugoira/9_ugoira1920x1080.zip"
	queued := []store.Item{
		save("pixiv 9", "animation", ugoira, ugoira, "zip", false),
		save("kemono/fanbox 5_2", "attachment", site.URL+"/a/2.zip", "https://kemono.test/post/5#2", "zip", false),
		save("kemono/fanbox 5_3", "attachment without an extension", site.URL+"/a/3", "https://kemono.test/post/5#3", "zip", false),
	}
	inLibrary := strings.Replace(ugoira, "9_", "8_", 1)
	kept := save("pixiv 8", "in the library", inLibrary, inLibrary, "zip", true)
	converted := strings.Replace(ugoira, "9_", "7_", 1) // with the user's own settings for gallery-dl
	video := save("pixiv 7", "saved as a video", converted, converted, "webm", false)

	script := ugoiraScript(site.URL, `echo video > "$dir/9_p0.mp4"; echo zip > "$dir/9_p0.zip"`)
	if job, _ := r.pull(script); job.Discovered != 2 || job.ErrorMessage != "" { // the picture and the page with a video
		t.Errorf("pull: %s (%s)", job.Message, job.ErrorMessage)
	}
	for _, item := range queued {
		item = r.downloaded(r.approve(item))
		if item.Status != store.StatusFailed || item.ErrorMessage != errZIP.Error() {
			t.Errorf("approving %s: %s (%s)", item.Title, item.Status, item.ErrorMessage)
		}
	}
	if video = r.downloaded(r.approve(video)); video.Status != store.StatusApproved || filepath.Ext(video.LibraryPath) != ".webm" {
		t.Errorf("approving a video: %s, %s (%s)", video.Status, video.LibraryPath, video.ErrorMessage)
	}
	kept, _ = r.st.GetItem(t.Context(), kept.ID)
	for _, item := range append(queued, kept) {
		if got, err := os.ReadFile(r.mgr.LocalFile(item)); err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s has %d bytes (%v), want %d", item.Title, len(got), err, len(content))
		}
	}

	// What the message says works.
	if err := r.mgr.RejectItem(t.Context(), queued[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Unreject(t.Context(), r.rejected()["animation"].ID); err != nil {
		t.Fatal(err)
	}
	if job, _ := r.pull(script); job.Discovered != 1 || job.ErrorMessage != "" {
		t.Errorf("pull after letting it be found again: %s (%s)", job.Message, job.ErrorMessage)
	}
	if got := r.byTitle("animation"); got.MediaType != store.MediaVideo || filepath.Ext(got.StagedPath) != ".mp4" {
		t.Errorf("queued as %s, %s", got.MediaType, got.StagedPath)
	}
}

// The page of a video can have an address like that of a ZIP file.
func TestPageNamedLikeZIPFile(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformGeneric, InputURL: "https://archive.test/list"})
	r.mgr.cfg.GalleryDLBin = "missing"
	job, _ := r.pull(`while [ $# -gt 0 ]; do
  case $1 in
  --dump-json) echo '{"id": "films.zip", "extractor_key": "ArchiveOrg", "title": "films", "webpage_url": "https://archive.test/details/films.zip", "duration": 5}'; exit ;;
  -o) dir=${2%/*} ;;
  esac
  shift
done
echo video > "$dir/films.mp4"
`)
	item := r.byTitle("films")
	if job.ErrorMessage != "" || item.StagedPath != "" {
		t.Errorf("pull: %s (%s), staged %q", job.Message, job.ErrorMessage, item.StagedPath)
	}
	r.gets(r.approve(item), "video\n")
}
