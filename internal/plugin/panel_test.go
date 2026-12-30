package plugin

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

// request sends the panel's request and returns the HTTP status and answer.
func (h *fakeHost) request(method, path string, body any) (int, panelView) {
	h.t.Helper()
	var reply struct {
		Status int
		Body   struct{ Value panelView }
	}
	params := map[string]any{"method": method, "path": path, "query": []any{}, "body": map[string]any{"format": "json", "value": body}}
	if err := h.call("http.handle", params, &reply); err != nil {
		h.t.Fatal(err)
	}
	return reply.Status, reply.Body.Value
}

func (h *fakeHost) press(page, do string, values form) panelView {
	h.t.Helper()
	status, view := h.request("POST", "/sift/panel", panelRequest{Page: page, Do: do, Form: values})
	if status != 200 {
		h.t.Fatalf("%s on %s: status %d", do, page, status)
	}
	return view
}

// expect presses a button, or opens the page without one, and checks where that
// leads.
func (h *fakeHost) expect(page, do string, values form, wantPage, wantText string) panelView {
	h.t.Helper()
	view := h.press(page, do, values)
	if text := says(view); view.Failed || view.Page != wantPage || !strings.Contains(text, wantText) {
		h.t.Fatalf("%s on %s led to %s (%q, failed: %v):\n%s\nwant %s with %q", do, page, view.Page, view.Notice, view.Failed, text, wantPage, wantText)
	}
	return view
}

// refuse presses a button that must fail.
func (h *fakeHost) refuse(page, do string, values form, want string) {
	h.t.Helper()
	if view := h.press(page, do, values); !view.Failed || view.Saved || view.Page != page || !strings.Contains(view.Notice, want) {
		h.t.Errorf("%s on %s = %q on %s, saved: %v; want an error with %q", do, page, view.Notice, view.Page, view.Saved, want)
	}
}

// seen is the form with what a page says it shows.
func (h *fakeHost) seen(view panelView) form {
	h.t.Helper()
	for _, w := range view.Widgets {
		if w.Name == "seen" {
			return form{"seen": w.Value}
		}
	}
	h.t.Fatalf("%s does not say what it shows:\n%s", view.Page, says(view))
	return nil
}

// flat lists widgets with those in rows and cards.
func flat(widgets []widget) []widget {
	var out []widget
	for _, w := range widgets {
		out = append(append(out, w), flat(w.Items)...)
	}
	return out
}

// says returns the texts and values of a page, one per line.
func says(view panelView) string {
	var b strings.Builder
	for _, w := range flat(view.Widgets) {
		if w.Text+w.Value != "" || w.On {
			fmt.Fprintln(&b, strings.TrimSpace(w.Text+" "+w.Value), map[bool]string{true: "on"}[w.On])
		}
	}
	return b.String()
}

func TestPanelRoute(t *testing.T) {
	t.Parallel()
	h := startPlugin(t, newLibrary(t).cfg)
	for _, c := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"POST", "/sift/panel", panelRequest{Page: pageReview}, 200},
		{"POST", "/sift/panel", "nonsense", 400},
		{"POST", "/sift/panel", nil, 200},
		{"GET", "/sift/panel", nil, 404},
		{"POST", "/sift/status", nil, 404},
	} {
		if got, _ := h.request(c.method, c.path, c.body); got != c.want {
			t.Errorf("%s %s with %v = %d, want %d", c.method, c.path, c.body, got, c.want)
		}
	}
	if view := h.press("creator/99", "", nil); view.Page != pageCreators {
		t.Errorf("the page of a deleted creator leads to %q", view.Page)
	}
	if view := h.press(pageReview, "launch/1", nil); !view.Failed || view.Page != pageReview {
		t.Errorf("an unknown button: %+v", view)
	}
}

func TestManageCreators(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	h := startPlugin(t, l.cfg)

	press, refuse := h.expect, h.refuse

	press(pageReview, "", nil, pageReview, "Save one link")
	refuse(pageCreators, "add-creator", form{"name": " "}, "name is required")
	if view := press(pageCreators, "add-creator", form{"name": "Bob"}, "add-source/2", "Bob"); !view.Saved {
		t.Error("the panel keeps the name of a saved creator")
	}
	press(pageCreators, "", nil, pageCreators, "Bob")
	press(pageReview, "", nil, pageReview, "open its creator")

	refuse("add-source/2", "add-source/2", form{"address": "@bob"}, "choose which site")
	press("add-source/2", "add-source/2", form{"address": "@bob", "site": "twitter"}, "source/1", "Twitter / X @bob")
	page := press("source/1", "", nil, "source/1", "Not pulled yet")
	for _, want := range []string{"Pull with the others on", "Videos on", "Images on", "Shorts and reels \n"} {
		if !strings.Contains(says(page), want) {
			t.Errorf("a new source lacks %q:\n%s", want, says(page))
		}
	}
	press("add-source/2", "add-source/2", form{"address": "youtube.com/@bob"}, "source/2", "YouTube @bob")

	refuse("source/1", "save-source/1", form{"on": "1"}, "at least one content type")
	press("source/1", "save-source/1", form{"images": "1"}, "source/1", "Images on")
	press("creator/2", "", nil, "creator/2", "off")
	refuse("source-site/1", "save-source-site/1", form{"address": "", "site": "twitter", "height": "0"}, "enter a handle")
	press("source-site/1", "save-source-site/1", form{"address": "@bobby", "site": "twitter", "height": "720", "extractor": "gallery-dl", "browser": "none"}, "source/1", "Twitter / X @bobby")
	site := press("source-site/1", "", nil, "source-site/1", "@bobby")
	for _, want := range []string{"Best video quality 720", "Downloader gallery-dl", "Cookies from browser none"} {
		if !strings.Contains(says(site), want) {
			t.Errorf("the source's settings lack %q:\n%s", want, says(site))
		}
	}
	if says := says(press("source/1", "", nil, "source/1", "")); strings.Contains(says, "Videos on") {
		t.Errorf("saving the address changed what is pulled:\n%s", says)
	}

	press("edit/2", "edit-creator/2", form{"name": "Bobby", "notes": "clips"}, "creator/2", "clips")
	press("source/2", "remove-source/2", nil, "creator/2", "Bobby")
	if view := press("creator/2", "pull-creator/2", nil, "creator/2", ""); !strings.HasPrefix(view.Notice, "Nothing to pull") {
		t.Errorf("pulling only sources that are off: %q", view.Notice)
	}
	press("link/2", "", nil, "link/2", "Save one link")
	refuse("link/2", "pull-link/2", nil, "URL is required")
	refuse(pageReview, "pull-link/99", form{"link": "https://example.test/1"}, "gone by now")
	press("edit/2", "delete-creator/2", nil, pageCreators, "Alice")
	refuse(pageCreators, "delete-creator/2", nil, "gone by now")
}

// maxOptions is how many the viewer accepts in a select.
const maxOptions = 64

// TestPanelLeadsEverywhere follows every button that opens a page, then
// presses all others.
func TestPanelLeadsEverywhere(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	var toEdit []string
	l.edit(func(ctx context.Context, st *store.Store) {
		for i := range shownChips + 1 {
			if _, err := st.CreateCategory(ctx, fmt.Sprintf("Category %d", i), ""); err != nil {
				t.Fatal(err)
			}
		}
		for range listedJobs + 1 {
			if _, err := st.CreateJob(ctx, store.JobKindIndex, 0, 0, 0, "Looking for duplicates"); err != nil {
				t.Fatal(err)
			}
		}
		saved := l.add(ctx, st, store.UpsertItemInput{SourceItemID: "saved", SourceURL: "https://example.test/saved", MediaType: store.MediaImage})
		approve(t, ctx, st, saved, "library/saved.png")
		toEdit = append(toEdit, itemKey(id, saved.ID))
		for i := range maxOptions + 1 {
			if _, err := st.CreateCreator(ctx, fmt.Sprintf("Creator %d", i), "", nil); err != nil {
				t.Fatal(err)
			}
		}
		for i := range shownSources + 1 {
			src, err := st.CreateSource(ctx, store.Source{
				CreatorID: l.creator.ID, Platform: store.PlatformTwitter, InputURL: fmt.Sprintf("https://x.com/alice%d", i), Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.MarkSourcePulled(ctx, src, "login required"); err != nil {
				t.Fatal(err)
			}
		}
		var items []store.Item
		for i := range shownRejected + 3 {
			name := strconv.Itoa(i)
			items = append(items, l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://example.test/" + name, MediaType: store.MediaVideo}))
		}
		if _, err := st.UpsertDuplicatePair(ctx, items[0].ID, items[1].ID, 0, 90, "Looks similar", store.DupMatchSimilar); err != nil {
			t.Fatal(err)
		}
		for _, item := range items[2:] {
			if _, err := st.RejectItem(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
		}
	})
	h := startPlugin(t, l.cfg)
	h.editItems(toEdit...)

	seen := map[string]bool{pageReview: true}
	buttons := map[string]string{} // the page each is on
	for next := []string{pageReview}; len(next) > 0; next = next[1:] {
		view := h.press(next[0], "", nil)
		if !strings.HasPrefix(view.Page, next[0]) { // the duplicates page adds which pair it shows
			t.Errorf("%s leads to %s", next[0], view.Page)
		}
		names := map[string]bool{}
		for _, w := range flat(view.Widgets) {
			if w.Name != "" && names[w.Name] {
				t.Errorf("%s has two values for %q", view.Page, w.Name)
			}
			names[w.Name] = true
			if len(w.Options) > maxOptions {
				t.Errorf("%s offers %d choices for %q", view.Page, len(w.Options), w.Name)
			}
			if w.Do != "" {
				buttons[w.Do] = view.Page
			}
			if w.Open != "" && !seen[w.Open] {
				seen[w.Open] = true
				next = append(next, w.Open)
			}
		}
	}
	for _, page := range []string{"creators/1", "creator/1/1", "edit/1", "add-source/1", "source/7", "source-site/7", "duplicates/1", "all-duplicates/1", "rejected/copies", "rejected-kind/1/twitter/video", "rejected-kind/1/twitter/video/copies",
		"library/1", "category/1", "items/1", "defaults/1/1", "kinds", "jobs/1", "job/1"} {
		if !seen[page] {
			t.Errorf("nothing leads to %s", page)
		}
	}
	for _, do := range slices.Sorted(maps.Keys(buttons)) {
		if view := h.press(buttons[do], do, nil); strings.Contains(view.Notice, "cannot") {
			t.Errorf("%s: %s", do, view.Notice)
		}
	}
}

func TestPullTroubleInPanel(t *testing.T) {
	source := func(id int64, creator, err string, on bool) store.Source {
		return store.Source{ID: id, CreatorName: creator, Platform: store.PlatformTwitter, InputURL: "https://x.com/" + creator, LastError: err, Enabled: on}
	}
	const login = ingest.NotLoggedIn + " to x.com in zen (me)"
	broken, other := source(1, "alice", "gone", true), source(2, "bob", "timed out", true)
	fine, off := source(3, "cleo", "", true), source(4, "dan", "gone", false)
	outside, outside2 := source(5, "eve", login, true), source(6, "fay", login, true)
	cut, cut2 := source(7, "gus", store.PullInterrupted, true), source(8, "hal", store.PullInterrupted, true)
	jobs := []store.Job{{Kind: store.JobKindPull, SourceID: 1}}
	for _, c := range []struct {
		sources          []store.Source
		jobs             []store.Job
		want, tone, page string
	}{
		{[]store.Source{fine, off}, nil, "", "", ""},
		{[]store.Source{broken, fine}, nil, "The last pull of alice on Twitter / X @alice had errors.", "error", "source/1"},
		{[]store.Source{broken, fine}, jobs, "", "", ""},
		{[]store.Source{broken, other, fine}, nil, "The last pulls of 2 sources had errors.", "error", "creators"},
		{[]store.Source{outside}, nil, "The last pull of eve on Twitter / X @eve had errors: not logged in.", "error", "source/5"},
		{[]store.Source{outside, outside2, cut}, nil, "The last pulls of 2 sources had errors: not logged in.", "error", "creators"},
		{[]store.Source{outside, broken}, nil, "The last pulls of 2 sources had errors.", "error", "creators"},
		{[]store.Source{cut, fine}, nil, "The last pull of gus on Twitter / X @gus was interrupted.", "", "source/7"},
		{[]store.Source{cut, cut2}, nil, "The last pulls of 2 sources were interrupted.", "", "creators"},
		{[]store.Source{cut, broken}, nil, "The last pull of alice on Twitter / X @alice had errors.", "error", "source/1"},
	} {
		var text, tone, page string
		for _, w := range troubledPulls([]store.Creator{{Sources: c.sources}}, c.jobs) {
			if w.Kind == "text" {
				text, tone = w.Text, w.Tone
			}
			page = w.Open
		}
		if text != c.want || tone != c.tone || page != c.page {
			t.Errorf("troubledPulls = %q (%s) to %q, want %q (%s) to %q", text, tone, page, c.want, c.tone, c.page)
		}
	}
}

// The pages of creators and sources say what went wrong with a pull.
func TestTroubleOnPages(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	h := startPlugin(t, l.cfg)
	for i, c := range []struct{ err, label, tone string }{
		{"timed out", "pull errors", "error"},
		{ingest.NotLoggedIn + " to x.com in zen (me): log in there", "not logged in", "error"},
		{store.PullInterrupted, "pull interrupted", ""},
	} {
		var src store.Source
		l.edit(func(ctx context.Context, st *store.Store) {
			creator, err := st.CreateCreator(ctx, fmt.Sprint("Person ", i), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			src, err = st.CreateSource(ctx, store.Source{CreatorID: creator.ID, Platform: store.PlatformTwitter, InputURL: "https://x.com/person", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.MarkSourcePulled(ctx, src, c.err); err != nil {
				t.Fatal(err)
			}
		})
		if text := says(h.press(pageCreators, "", nil)); !strings.Contains(text, "0 to review, "+c.label) {
			t.Errorf("the creators page doesn't say %q:\n%s", c.label, text)
		}
		for page, text := range map[string]string{join(pageCreator, src.CreatorID): c.label, join(pageSource, src.ID): c.err} {
			if w, ok := find(h.press(page, "", nil), text); !ok || w.Tone != c.tone {
				t.Errorf("%s with %q: found %v, tone %q, want %q", page, text, ok, w.Tone, c.tone)
			}
		}
	}
}

func TestSourceName(t *testing.T) {
	for _, c := range []struct{ platform, address, want string }{
		{store.PlatformYouTube, "https://www.youtube.com/@alice", "YouTube @alice"},
		{store.PlatformTwitter, "https://x.com/alice", "Twitter / X @alice"},
		{store.PlatformInstagram, "https://www.instagram.com/alice/", "Instagram @alice"},
		{store.PlatformYouTube, "https://www.youtube.com/channel/UC123", "youtube.com/channel/UC123"},
		{store.PlatformYouTube, "https://www.youtube.com/playlist?list=PL1", "youtube.com/playlist?list=PL1"},
		{store.PlatformGeneric, "https://example.test/alice", "example.test/alice"},
		{store.PlatformYouTube, "https://example.test/alice", "example.test/alice"},
		{store.PlatformGeneric, "https://example.test/a/very/long/address/indeed", "example.test/a/very/long/addres…"},
	} {
		if got := sourceName(store.Source{Platform: c.platform, InputURL: c.address}); got != c.want {
			t.Errorf("sourceName(%s) = %q, want %q", c.address, got, c.want)
		}
	}
}
