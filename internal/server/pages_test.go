package server

import (
	"fmt"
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
	if err := os.WriteFile(filepath.Join(r.mediaDir, rel), []byte(name), 0o600); err != nil {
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
	if page := r.page("/duplicates"); !strings.Contains(page, "Clear Similar (1)") {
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
