package server

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

func (r *staleRig) page(path string) string {
	r.t.Helper()
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		r.t.Fatalf("GET %s = %d", path, rec.Code)
	}
	return rec.Body.String()
}

// staged adds an item whose file is there already.
func (r *staleRig) staged(name string) store.Item {
	r.t.Helper()
	rel := "staging/" + name + ".jpg"
	if err := os.WriteFile(filepath.Join(r.mediaDir, rel), []byte("\x00"+name), 0o600); err != nil {
		r.t.Fatal(err)
	}
	link := "https://x.com/demo/status/" + name
	item, _, err := r.st.InsertPendingItem(r.t.Context(), store.UpsertItemInput{
		CreatorID: r.creator.ID, Platform: store.PlatformTwitter, SourceItemID: name, SourceURL: link, CanonicalURL: link,
		MediaType: store.MediaImage, StagedPath: rel,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return item
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)"`)

// The button for all items counts and touches only what the page lists.
func TestApproveAllFollowsStatusFilter(t *testing.T) {
	for _, c := range []struct{ status, button, pending, failed string }{
		{store.StatusPending, "Approve Chunk <span>(2)", store.StatusApproved, store.StatusFailed},
		{"active", "Approve Chunk <span>(2)", store.StatusApproved, store.StatusFailed},
		{store.StatusFailed, "Retry Chunk <span>(1)", store.StatusPending, store.StatusApproved},
		{store.StatusDownloading, "", store.StatusPending, store.StatusFailed},
	} {
		r := newStaleRig(t)
		pending, failed := []store.Item{r.staged("one"), r.staged("two")}, r.staged("failed")
		downloading := r.staged("downloading")
		if err := r.st.MarkItemFailed(t.Context(), failed.ID, "no link"); err != nil {
			t.Fatal(err)
		}
		if err := r.st.MarkItemDownloading(t.Context(), downloading.ID, nil, false); err != nil {
			t.Fatal(err)
		}
		_, form, found := strings.Cut(r.page("/queue?status="+c.status), `action="/queue/approve-all"`)
		if found != (c.button != "") {
			t.Errorf("%s: there is a button for all items: %v", c.status, found)
		}
		if found {
			form, _, _ = strings.Cut(form, "</form>")
			if !strings.Contains(form, c.button) {
				t.Errorf("%s: no %q in %s", c.status, c.button, form)
			}
			fields := url.Values{}
			for _, field := range hiddenField.FindAllStringSubmatch(form, -1) {
				fields.Add(field[1], field[2])
			}
			r.staged("later") // not on the page
			r.post("/queue/approve-all", fields, "")
		}
		got := []string{r.status(pending[0].ID), r.status(pending[1].ID), r.status(failed.ID), r.status(downloading.ID)}
		if want := []string{c.pending, c.pending, c.failed, store.StatusDownloading}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: items became %v, want %v", c.status, got, want)
		}
		if later, _, err := r.st.ListItems(t.Context(), store.ItemFilter{Query: "later"}); err != nil || len(later) != 0 && later[0].Status != store.StatusPending {
			t.Errorf("%s: an item that wasn't on the page became %+v (%v)", c.status, later, err)
		}
	}
}

// Items that went to the duplicates page after the queue was loaded are decided
// on there, and a request without items must not mean all of them.
func TestApproveAllFromOldPage(t *testing.T) {
	r := newStaleRig(t)
	kept, copied, unseen := r.staged("kept"), r.staged("copied"), r.staged("unseen")
	if _, err := r.st.UpsertDuplicatePair(t.Context(), kept.ID, copied.ID, 0, 95, "Same", store.DupMatchDuplicate); err != nil {
		t.Fatal(err)
	}
	r.post("/queue/approve-all", url.Values{"id": {fmt.Sprint(kept.ID), fmt.Sprint(copied.ID)}}, "")
	r.post("/queue/approve-all", url.Values{}, "")
	for _, item := range []store.Item{kept, copied, unseen} {
		if got := r.status(item.ID); got != store.StatusPending {
			t.Errorf("%s became %s", item.SourceItemID, got)
		}
	}
}

// A pair can't be decided on during a download, so its buttons must not offer
// that.
func TestPairButtonsDuringDownload(t *testing.T) {
	r := newStaleRig(t)
	first := r.add("first", 0)
	left := r.add("left", 0)
	r.approve(left)
	right := r.add("right", left.ID)
	disabled := regexp.MustCompile(`<fieldset[^>]* disabled`)
	if disabled.MatchString(r.page("/duplicates")) {
		t.Error("the buttons of a waiting pair are disabled")
	}
	other := r.add("other", left.ID)
	free := r.add("free", 0)
	r.add("copy", free.ID)
	if _, err := r.st.UpsertDuplicatePair(t.Context(), first.ID, right.ID, 0, 95, "Same", store.DupMatchDuplicate); err != nil {
		t.Fatal(err)
	}

	// The left copy waits for the right one's download, and with them every other
	// pair that shows one of the two.
	r.srv = New(r.st, ingest.NewManager(r.st, r.srv.cfg, r.srv.logger), r.srv.cfg, "test", r.srv.logger) // never gets to the download
	pairs, _, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{})
	if err != nil {
		t.Fatal(err)
	}
	pair := pairs[slices.IndexFunc(pairs, func(p store.DuplicatePair) bool { return p.LeftItemID == left.ID && p.RightItemID == right.ID })]
	r.post(fmt.Sprintf("/duplicates/%d/resolve", pair.ID), url.Values{"action": {"keep_right"}, "seen": {pair.State()}}, "")
	page := r.page("/duplicates")
	if got := len(disabled.FindAllString(page, -1)); got != 3 || !strings.Contains(page, "Downloading...") {
		t.Errorf("%d pairs are disabled, want the one that waits, and the ones with %s and %s", got, first.Title, other.Title)
	}

	// Clearing similar pairs must not take one that is decided on.
	if _, err := r.st.UpsertDuplicatePair(t.Context(), right.ID, free.ID, 0, 80, "Similar", store.DupMatchSimilar); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.UpsertDuplicatePair(t.Context(), other.ID, free.ID, 0, 80, "Similar", store.DupMatchSimilar); err != nil {
		t.Fatal(err)
	}
	if page := r.page("/duplicates"); !strings.Contains(page, "Clear Similar <span>(1)") {
		t.Error("the button to clear similar pairs doesn't count one of the two")
	}
	r.post("/duplicates/clear-similar", nil, "")
	if page := r.page("/duplicates"); strings.Contains(page, "Clear Similar") {
		t.Error("there is a button to clear similar pairs, but none that it clears")
	}
	if _, similar, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{MatchKind: store.DupMatchSimilar}); err != nil || similar != 1 {
		t.Errorf("%d similar pairs are left (%v), want the one of the download", similar, err)
	}
}

// What the buttons for all pairs count is what they touch: the pairs that match
// the page's filters.
func TestPairActionsFollowFilters(t *testing.T) {
	const reject, clear = "reject-incoming", "clear-similar"
	button := map[string]*regexp.Regexp{
		reject: regexp.MustCompile(`Reject Incoming Duplicates <span>\((\d+)\)`),
		clear:  regexp.MustCompile(`Clear Similar <span>\((\d+)\)`),
	}
	for _, c := range []struct {
		action, filter string
		want           []string // the pairs that go, by the title of their newer item
	}{
		{reject, "", []string{"copy1", "copy2"}},
		{reject, "kind=duplicate", []string{"copy1", "copy2"}},
		{reject, "scope=queue", []string{"copy1", "copy2"}},
		{reject, "creator=2", []string{"copy2"}},
		{reject, "kind=duplicate&scope=queue&creator=1", []string{"copy1"}},
		{reject, "kind=similar", nil},
		{reject, "scope=library", nil},
		{reject, "creator=3", nil},
		{clear, "", []string{"like1", "like2", "shelf1", "shelf2"}},
		{clear, "kind=similar", []string{"like1", "like2", "shelf1", "shelf2"}},
		{clear, "scope=library", []string{"shelf1", "shelf2"}},
		{clear, "scope=queue", []string{"like1", "like2"}},
		{clear, "creator=1", []string{"like1", "shelf1"}},
		{clear, "kind=similar&scope=library&creator=2", []string{"shelf2"}},
		{clear, "kind=duplicate", nil},
		{clear, "creator=3", nil},
	} {
		r := newStaleRig(t)
		first := r.creator
		for n := 1; n <= 3; n++ {
			if n > 1 {
				var err error
				if r.creator, err = r.st.CreateCreator(t.Context(), fmt.Sprint("Demo", n), "", nil); err != nil {
					t.Fatal(err)
				}
			}
			if r.creator.ID != int64(n) {
				t.Fatalf("creator %d has the ID %d", n, r.creator.ID)
			}
			if n == 3 {
				break // has no pairs
			}
			saved := r.add(fmt.Sprint("saved", n), 0)
			r.approve(saved)
			for name, kind := range map[string]string{"copy": store.DupMatchDuplicate, "like": store.DupMatchSimilar, "shelf": store.DupMatchSimilar} {
				item := r.add(fmt.Sprint(name, n), 0)
				if name == "shelf" {
					r.approve(item)
				}
				if _, err := r.st.UpsertDuplicatePair(t.Context(), saved.ID, item.ID, 0, 90, "", kind); err != nil {
					t.Fatal(err)
				}
			}
		}
		r.creator = first
		open := func() (titles []string) {
			pairs, _, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, pair := range pairs {
				titles = append(titles, pair.RightItem.Title)
			}
			return titles
		}
		before := open()
		name := c.action + " with " + c.filter

		page := r.page("/duplicates?" + c.filter)
		_, form, found := strings.Cut(page, `action="/duplicates/`+c.action+`"`)
		if found != (len(c.want) > 0) {
			t.Errorf("%s: there is a button: %v", name, found)
		}
		fields, _ := url.ParseQuery(c.filter)
		if found {
			form, _, _ = strings.Cut(form, "</form>")
			if count := button[c.action].FindStringSubmatch(form); count == nil || count[1] != fmt.Sprint(len(c.want)) {
				t.Errorf("%s: the button counts %v, want %d", name, count, len(c.want))
			}
			fields = url.Values{}
			for _, field := range hiddenField.FindAllStringSubmatch(form, -1) {
				fields.Add(field[1], html.UnescapeString(field[2]))
			}
		} else {
			for id := range 20 {
				fields.Add("id", fmt.Sprint(id+1)) // the filters count, not only the items
			}
		}
		back, err := url.Parse(r.post("/duplicates/"+c.action, fields, "").Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		if found {
			shown, _ := url.ParseQuery(c.filter)
			got := back.Query()
			got.Del("notice")
			if got.Encode() != shown.Encode() {
				t.Errorf("%s: it leads back to %s", name, back)
			}
		}
		after := open()
		gone := slices.DeleteFunc(before, func(title string) bool { return slices.Contains(after, title) })
		slices.Sort(gone)
		if !slices.Equal(gone, c.want) {
			t.Errorf("%s: %v are gone, want %v", name, gone, c.want)
		}
	}
}

// Copies that came in after the page was loaded are not on it, so they stay.
func TestRejectIncomingFromOldPage(t *testing.T) {
	r := newStaleRig(t)
	saved := r.add("saved", 0)
	r.approve(saved)
	shown, later := r.add("shown", saved.ID), r.add("later", saved.ID)
	for _, form := range []url.Values{{}, {"id": {fmt.Sprint(shown.ID)}}} {
		r.post("/duplicates/reject-incoming", form, "")
		want := store.StatusPending
		if form.Has("id") {
			want = store.ErrNotFound.Error()
		}
		if got := r.status(shown.ID); got != want {
			t.Errorf("after rejecting %v, the copy is %s, want %s", form["id"], got, want)
		}
		if got := r.status(later.ID); got != store.StatusPending {
			t.Errorf("after rejecting %v, the copy that came later is %s", form["id"], got)
		}
	}
}

// A filter has to go away again without categories too.
func TestLibraryClearsFilters(t *testing.T) {
	r := newStaleRig(t)
	const link = `<a href="/library" class="text-accent hover:underline">Clear all filters</a>`
	for query, want := range map[string]bool{"": false, "sort=title": false, "q=clip": true, "platform=youtube": true, "type=image": true, "creator=1": true, "cat=1": true} {
		_, count, _ := strings.Cut(r.page("/library?"+query), `id="library-count"`) // which changes along with the results
		count, _, _ = strings.Cut(count, "</p>")
		if got := strings.Contains(count, link); got != want {
			t.Errorf("with %q, the page offers to clear the filters: %v", query, got)
		}
	}
}
