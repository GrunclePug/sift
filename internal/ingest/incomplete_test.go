package ingest

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

func writeTool(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// pullRig pulls one source over and over, with a stand-in for its extractor.
type pullRig struct {
	t    *testing.T
	st   *store.Store
	mgr  *Manager
	src  store.Source
	tool string

	visits int // see shows
}

func newPullRig(t *testing.T, src store.Source) *pullRig {
	t.Helper()
	dir := t.TempDir()
	r := &pullRig{t: t, tool: filepath.Join(dir, "tool")}
	cfg := config.Config{
		MediaDir: filepath.Join(dir, "media"), Workers: 1, YTDLPBin: r.tool, GalleryDLBin: r.tool, CookiesFromBrowser: "none",
	}
	if err := media.EnsureLayout(cfg.MediaDir); err != nil {
		t.Fatal(err)
	}
	var err error
	if r.st, err = store.Open(t.Context(), filepath.Join(dir, "sift.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.st.Close() })
	creator, err := r.st.CreateCreator(t.Context(), "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	src.CreatorID, src.Label, src.Enabled, src.IncludeVideos = creator.ID, "@demo", true, true
	if r.src, err = r.st.CreateSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	r.mgr = NewManager(r.st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.mgr.incrementalStopPosts = 1
	r.mgr.Start(t.Context())
	t.Cleanup(r.mgr.Stop)
	return r
}

// pull returns the finished job, and the source as the pull left it.
func (r *pullRig) pull(script string) (store.Job, store.Source) {
	r.t.Helper()
	writeTool(r.t, r.tool, script)
	return r.finish(r.start())
}

func (r *pullRig) start() int64 {
	r.t.Helper()
	id, err := r.mgr.EnqueuePullSource(r.t.Context(), r.src.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *pullRig) finish(id int64) (store.Job, store.Source) {
	r.t.Helper()
	return r.finishWithin(id, 5*time.Second)
}

func (r *pullRig) finishWithin(id int64, limit time.Duration) (store.Job, store.Source) {
	r.t.Helper()
	var done store.Job
	waitUntil(r.t, limit, func() bool {
		jobs, _ := r.st.ListJobs(r.t.Context(), 10)
		for _, job := range jobs {
			if job.ID == id && (job.Status == store.JobCompleted || job.Status == store.JobFailed) {
				done = job
			}
		}
		return done.ID != 0
	})
	src, err := r.st.GetSource(r.t.Context(), r.src.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return done, src
}

func (r *pullRig) tracked(id string) bool {
	r.t.Helper()
	_, exists, err := r.st.IsRejectedOrTracked(r.t.Context(), r.src.Platform, id, "", "")
	if err != nil {
		r.t.Fatal(err)
	}
	return exists
}

// A listing that breaks off after some posts must not count as a complete one:
// the next pull would stop at the first known post and never reach the rest.
func TestPullBreaksOff(t *testing.T) {
	video := func(id string) string {
		return fmt.Sprintf(`echo '{"id":"%[1]s","title":"%[1]s","url":"https://www.youtube.com/watch?v=%[1]s"}'`+"\n", id)
	}
	post := func(id string) string {
		return fmt.Sprintf(`echo '[3,"https://cdn.test/%[1]s.mp4",{"post_shortcode":"%[1]s","num":1,"extension":"mp4"}]'`+"\n", id)
	}
	youtube := store.Source{Platform: store.PlatformYouTube, InputURL: "https://www.youtube.com/@demo"}
	instagram := store.Source{Platform: store.PlatformInstagram, InputURL: "https://www.instagram.com/demo/"}
	for _, c := range []struct {
		name   string
		src    store.Source
		entry  func(string) string
		breaks string
		want   string // in the job's error
		id     func(string) string
	}{
		{"yt-dlp", youtube, video, "echo 'ERROR: HTTP Error 429' >&2; exit 1\n", "HTTP Error 429", func(s string) string { return s }},
		{"gallery-dl reports it", instagram, post, `echo '[-1,{"error":"AbortExtraction","message":"redirect to login page"}]'` + "\n", "redirect to login page", func(s string) string { return s + "_1" }},
		{"gallery-dl fails", instagram, post, "echo 'boom' >&2; exit 4\n", "boom", func(s string) string { return s + "_1" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPullRig(t, c.src)
			job, src := r.pull(c.entry("new2") + c.entry("new1") + c.breaks)
			if job.Status != store.JobCompleted || !strings.HasPrefix(job.Message, "Pull incomplete: 2 queued") || !strings.Contains(job.ErrorMessage, c.want) {
				t.Errorf("job = %s %q %q", job.Status, job.Message, job.ErrorMessage)
			}
			if !strings.Contains(src.LastError, c.want) {
				t.Errorf("last error = %q", src.LastError)
			}

			whole := c.entry("new2") + c.entry("new1") + c.entry("old")
			job, src = r.pull(whole)
			if src.LastError != "" || !r.tracked(c.id("old")) {
				t.Errorf("the next pull missed a post: %q, last error %q", job.Message, src.LastError)
			}
			if job, _ = r.pull(whole); !strings.Contains(job.Message, "caught up") {
				t.Errorf("the pull after a complete one = %q, want an incremental one", job.Message)
			}
		})
	}
}

// gdlListing lists files as gallery-dl does. The download that is tried after a
// plain one failed has no --dump-json, and fails too.
func gdlListing(files ...string) string {
	script := `case "$*" in *--dump-json*) ;; *) exit 1 ;; esac` + "\n"
	for _, file := range files {
		if file == "breaks off" {
			script += `echo '[-1,{"error":"AbortExtraction","message":"redirect to login page"}]'` + "\n"
			continue
		}
		name, ext, _ := strings.Cut(file, ".")
		script += fmt.Sprintf(`echo '[3,"http://127.0.0.1:1/%s",{"post_shortcode":"%s","num":1,"extension":"%s"}]'`+"\n", file, name, ext)
	}
	return script
}

func instagramRig(t *testing.T) *pullRig {
	t.Helper()
	return newPullRig(t, store.Source{Platform: store.PlatformInstagram, InputURL: "https://www.instagram.com/demo/", IncludeImages: true})
}

const missingPost = "1 item(s) could not be saved, the first being https://www.instagram.com/p/broken/"

// A post that can't be saved is tried once more by a full pull. After that it
// must not make every pull a full one, even if every pull finds it.
func TestPullOfBrokenPost(t *testing.T) {
	r := instagramRig(t)
	job, src := r.pull(gdlListing("broken.jpg", "new.mp4"))
	if !strings.HasPrefix(job.Message, "Pull incomplete: 1 queued") || !strings.Contains(job.ErrorMessage, missingPost) || !strings.Contains(src.LastError, missingPost) {
		t.Errorf("first pull = %q %q, last error %q", job.Message, job.ErrorMessage, src.LastError)
	}
	// An incremental pull stops at the first known post, so before the last one.
	for n, last := range []string{"second", "third", "fourth", "fifth"} {
		job, src = r.pull(gdlListing("broken.jpg", "new.mp4", last+".mp4"))
		if !strings.Contains(job.ErrorMessage, missingPost) || !strings.Contains(job.Message, "Full Rescan") || src.LastError != "" {
			t.Errorf("%s pull = %q %q, last error %q", last, job.Message, job.ErrorMessage, src.LastError)
		}
		if full := r.tracked(last + "_1"); full != (n == 0) {
			t.Errorf("%s pull is a full one: %v", last, full)
		}
	}
}

// The promise of one more try is for each post, not for the source.
func TestPullOfBrokenPostAfterOtherError(t *testing.T) {
	r := instagramRig(t)
	if _, src := r.pull(gdlListing("new.mp4", "breaks off")); src.LastError == "" {
		t.Error("the broken off pull left no error")
	}
	if job, src := r.pull(gdlListing("new.mp4", "broken.jpg")); !strings.Contains(src.LastError, missingPost) {
		t.Errorf("the pull that found the broken post = %q, last error %q", job.Message, src.LastError)
	}
}

// gallery-dl lists the parts of a profile one after the other. An error in the
// first counts even if the pull then stops at a known post of the second.
func TestPullStopsAfterError(t *testing.T) {
	const list = `[[-1,{"error":"AbortExtraction","message":"redirect to login page"}],[3,"http://127.0.0.1:1/new.mp4",{"post_shortcode":"new","num":1,"extension":"mp4"}]]`
	for name, script := range map[string]string{
		"listed":    gdlListing("breaks off", "new.mp4", "old.mp4"),
		"one array": "echo '" + strings.ReplaceAll(list, "],[", "],\n[") + "'\n",
		"resolved": `case "$*" in
*--dump-json*) echo '[6,"https://www.instagram.com/demo/posts/",{}]' ;;
*--resolve-json*) echo '` + list + `' ;;
esac
`,
	} {
		r := instagramRig(t)
		r.pull(gdlListing("new.mp4"))
		if job, src := r.pull(script); !strings.Contains(job.Message, "incomplete: 0 queued, 1 skipped") || !strings.Contains(src.LastError, "redirect to login page") {
			t.Errorf("%s: job = %q, last error %q", name, job.Message, src.LastError)
		}
	}
}

// What a source asks for can change while it is pulled.
func TestSourceChangesDuringPull(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformTwitter, InputURL: "https://x.com/demo"})
	dir := t.TempDir()
	writeTool(t, r.tool, fmt.Sprintf(`touch '%[1]s/started'
until [ -e '%[1]s/go' ]; do sleep 0.01; done
echo '[3,"https://video.twimg.com/new.mp4",{"tweet_id":1,"num":1,"extension":"mp4","type":"video"}]'
`, dir))
	id := r.start()
	waitUntil(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})
	r.src.IncludeImages = true
	if err := r.st.UpdateSource(t.Context(), r.src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if job, src := r.finish(id); job.Status != store.JobCompleted || src.LastPulledAt != "" {
		t.Errorf("the pull without images = %s %q, and the next one is not a full one (%q)", job.Status, job.ErrorMessage, src.LastPulledAt)
	}
}

// yt-dlp fails for a tab the channel doesn't have, but nothing was missed.
func TestPullOfChannelWithoutShorts(t *testing.T) {
	r := newPullRig(t, store.Source{Platform: store.PlatformYouTube, InputURL: "https://www.youtube.com/@demo", IncludeShorts: true})
	script := `for url; do :; done
case $url in
*/shorts) echo 'ERROR: [youtube:tab] @demo: This channel does not have a shorts tab' >&2; exit 1 ;;
esac
echo '{"id":"clip","title":"clip","url":"https://www.youtube.com/watch?v=clip"}'
`
	if job, src := r.pull(script); job.ErrorMessage != "" || src.LastError != "" {
		t.Errorf("job error %q, last error %q", job.ErrorMessage, src.LastError)
	}
	if job, _ := r.pull(script); !strings.Contains(job.Message, "caught up") {
		t.Errorf("second pull = %q, want an incremental one", job.Message)
	}
}

// The real gallery-dl says nothing about a listing that broke off unless sift's
// module makes it.
func TestGalleryDLReportsBrokenListing(t *testing.T) {
	bin, err := exec.LookPath("gallery-dl")
	if err != nil {
		t.Skip("gallery-dl is not installed")
	}
	// The site is in a folder of the user's own, as their config says.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for path, content := range map[string]string{
		"gallery-dl/config.json": fmt.Sprintf(`{"extractor": {"module-sources": ["%s/sites", null]}}`, dir),
		"sites/sift_test_site.py": `from gallery_dl import exception
from gallery_dl.extractor.common import Extractor, Message


class SiftTestExtractor(Extractor):
    category = "sifttest"
    subcategory = "posts"
    pattern = r"sifttest:(\w+)"
    example = "sifttest:whole"

    def items(self):
        for n in ("1", "2"):
            yield Message.Directory, "", {"post_shortcode": "P" + n}
            yield Message.Url, "https://cdn.test/" + n + ".jpg", {"post_shortcode": "P" + n, "num": 1, "extension": "jpg"}
        how = self.groups[0]
        if how == "abort":
            raise exception.AbortExtraction("redirect to login page")
        if how == "crash":
            raise KeyError("cursor")
        if how == "stop":
            raise exception.StopExtraction()
`,
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{GalleryDLBin: bin, CookiesFromBrowser: "none"}
	src := store.Source{Platform: store.PlatformInstagram}
	for how, want := range map[string]string{"whole": "", "stop": "", "abort": "redirect to login page", "crash": "cursor"} {
		entries, err := DiscoverGalleryDL(t.Context(), cfg, src, PullTarget{URL: "sifttest:" + how})
		if len(entries) != 2 {
			t.Errorf("%s: %d entries, want 2 (%v)", how, len(entries), err)
		}
		if (err != nil) != (want != "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: error %v, want %q", how, err, want)
		}
	}
}

// sift's module says when gallery-dl failed for want of a login, and only then.
func TestGalleryDLReportsMissingLogin(t *testing.T) {
	bin, err := exec.LookPath("gallery-dl")
	if err != nil {
		t.Skip("gallery-dl is not installed")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for path, content := range map[string]string{
		"gallery-dl/config.json": fmt.Sprintf(`{"extractor": {"module-sources": ["%s/sites", null]}}`, dir),
		"with.txt":               "# Netscape HTTP Cookie File\n.login.test\tTRUE\t/\tTRUE\t4102444800\tsession\tx\n",
		"without.txt":            "# Netscape HTTP Cookie File\n.login.test\tTRUE\t/\tTRUE\t4102444800\tother\tx\n",
		"sites/sift_login_site.py": `from gallery_dl import exception
from gallery_dl.extractor.common import Extractor, Message


class SiftLoginExtractor(Extractor):
    category = "siftlogin"
    subcategory = "posts"
    pattern = r"https://login\.test/(\w+)"
    example = "https://login.test/auth"
    cookies_domain = ".login.test"
    cookies_names = ("session",)

    def items(self):
        how = self.groups[0]
        if how == "auth":
            raise exception.AuthRequired("cookies", "timeline")
        if how == "gone":
            raise exception.NotFoundError("user")
        if how == "redirect":
            raise exception.AbortExtraction("HTTP redirect to login page (https://login.test/)")
        raise exception.HttpError("timed out")
        yield Message.Directory, "", {}


class SiftGramExtractor(SiftLoginExtractor):
    category = "instagram"
    pattern = r"https://gram\.login\.test/(\w+)"
    example = "https://gram.login.test/auth"
`,
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		address string
		missing bool // without a login, that is what the error is about
		said    string
	}{
		{"https://login.test/auth", true, "AuthRequired"},
		{"https://login.test/gone", false, "NotFoundError"},
		{"https://login.test/timeout", false, "timed out"},
		{"https://gram.login.test/auth", true, "AuthRequired"},
		{"https://gram.login.test/gone", true, "user could not be found"},
		{"https://gram.login.test/redirect", true, "redirect to login page"},
		{"https://gram.login.test/timeout", false, "timed out"},
	} {
		for _, cookies := range []string{"with.txt", "without.txt"} {
			cfg := config.Config{GalleryDLBin: bin, CookiesFile: filepath.Join(dir, cookies)}
			_, err := DiscoverGalleryDL(t.Context(), cfg, store.Source{Platform: store.PlatformGeneric}, PullTarget{URL: c.address})
			if err == nil || !strings.Contains(err.Error(), c.said) {
				t.Errorf("%s %s: error %v, want %q", c.address, cookies, err, c.said)
				continue
			}
			if missing := strings.HasPrefix(err.Error(), NotLoggedIn+" to "); missing != (c.missing && cookies == "without.txt") {
				t.Errorf("%s %s: %v", c.address, cookies, err)
			}
		}
	}
}

func TestMissingLoginSaysWhere(t *testing.T) {
	const said = `echo '[-1, {"error": "NotFoundError", "message": "no such user", "needs_login": true}]'`
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	profile := filepath.Join(home, ".config", "zen", "me")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"../profiles.ini": "[Profile0]\nName=me\nPath=me\nDefault=1\n", "cookies.sqlite": ""} {
		if err := os.WriteFile(filepath.Join(profile, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		browser, file, want string
	}{
		{"zen", "", "not logged in to instagram.com in zen (me): log in there and pull again (gallery-dl: NotFoundError: no such user)"},
		{"", "/tmp/cookies.txt", "not logged in to instagram.com with the cookies in /tmp/cookies.txt: save new ones there and pull again (gallery-dl: NotFoundError: no such user)"},
		{"none", "", "not logged in to instagram.com: edit this source to set Cookies from browser, e.g. zen or firefox, or a Cookies file (gallery-dl: NotFoundError: no such user)"},
	} {
		r := newPullRig(t, store.Source{
			Platform: store.PlatformInstagram, InputURL: "https://www.instagram.com/demo", IncludeShorts: true, IncludeImages: true,
			CookiesFromBrowser: c.browser, CookiesFile: c.file,
		})
		if n := len(BuildPullTargets(r.src)); n < 2 {
			t.Fatalf("%d addresses to pull, want some that fail alike", n)
		}
		if job, src := r.pull(said); src.LastError != c.want || job.ErrorMessage != c.want {
			t.Errorf("source error %q\njob error %q\nwant %q", src.LastError, job.ErrorMessage, c.want)
		}
	}
}

// A link that starts with a dash must not be read as an option.
func TestLinksAreNotOptions(t *testing.T) {
	dir := t.TempDir()
	tool, log := filepath.Join(dir, "tool"), filepath.Join(dir, "log")
	writeTool(t, tool, fmt.Sprintf(`for arg; do before=$last; last=$arg; done
echo "$before $last" >> '%s'
`, log))
	cfg := config.Config{YTDLPBin: tool, GalleryDLBin: tool, MediaDir: dir, CookiesFromBrowser: "none"}
	src := store.Source{Platform: store.PlatformGeneric}
	const link = "--exec=id"
	target := PullTarget{URL: link}
	_, _ = DiscoverYTDLP(t.Context(), cfg, src, target)
	_, _ = DiscoverGalleryDL(t.Context(), cfg, src, target) // lists, then probes for an error
	_, _ = DownloadVideoYTDLP(t.Context(), cfg, src, pageVideo{page: link, number: 1}, t.TempDir())
	_, _ = DownloadMediaGalleryDL(t.Context(), cfg, src, store.Item{SourceURL: link}, t.TempDir())
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("-- "+link+"\n", 5); string(got) != want {
		t.Errorf("last two arguments of each call:\n%swant:\n%s", got, want)
	}
}
