package server

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/grunclepug/sift/internal/store"
)

func TestWithMessage(t *testing.T) {
	for _, c := range []struct{ target, notice, err, want string }{
		{"/queue", "", "", "/queue"},
		{"/queue", "Done", "", "/queue?notice=Done"},
		{"/queue?platform=youtube&type=image", "Approved 2", "", "/queue?notice=Approved+2&platform=youtube&type=image"},
		{"/rejected?view=table&error=old&notice=old", "", "not found", "/rejected?error=not+found&view=table"},
	} {
		if got := withMessage(c.target, c.notice, c.err); got != c.want {
			t.Errorf("withMessage(%q, %q, %q) = %q, want %q", c.target, c.notice, c.err, got, c.want)
		}
	}
}

// staleRig has a server with items whose files exist, and pages that were
// loaded before the items changed.
type staleRig struct {
	t        *testing.T
	srv      *Server
	st       *store.Store
	mediaDir string
	creator  store.Creator
}

func newStaleRig(t *testing.T) *staleRig {
	t.Helper()
	r := &staleRig{t: t}
	r.srv, r.st, r.mediaDir = setupTestServer(t, "", "")
	var err error
	if r.creator, err = r.st.CreateCreator(t.Context(), "Demo", "", nil); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *staleRig) add(name string, dupOf int64) store.Item {
	r.t.Helper()
	link := "https://x.com/demo/status/" + name
	item, _, err := r.st.InsertPendingItem(r.t.Context(), store.UpsertItemInput{
		CreatorID: r.creator.ID, Platform: store.PlatformTwitter, SourceItemID: name, SourceURL: link, CanonicalURL: link,
		Title: name, MediaType: store.MediaVideo, DupOfItemID: dupOf,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return item
}

func (r *staleRig) approve(item store.Item) string {
	r.t.Helper()
	rel := "library/" + item.SourceItemID + ".mp4"
	path := filepath.Join(r.mediaDir, rel)
	if err := os.WriteFile(path, []byte(item.SourceItemID), 0o644); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.MarkItemApproved(r.t.Context(), item.ID, rel, "", 4, 3, 1, 1, "video/mp4", "", "", nil, false); err != nil {
		r.t.Fatal(err)
	}
	return path
}

func (r *staleRig) status(id int64) string {
	r.t.Helper()
	item, err := r.st.GetItem(r.t.Context(), id)
	if err != nil {
		return err.Error()
	}
	return item.Status
}

// post sends a form from page, the way htmx does unless page is "".
func (r *staleRig) post(path string, form url.Values, page string) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if page != "" {
		req.Header.Set("HX-Request", "true")
		req.Header.Set("HX-Current-URL", "http://127.0.0.1:8096"+page)
	}
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	return rec
}

// wantStale checks that an answer loads the page again, with a reason.
func (r *staleRig) wantStale(rec *httptest.ResponseRecorder, page string) {
	r.t.Helper()
	target := rec.Header().Get("HX-Redirect") + rec.Header().Get("Location")
	if !strings.HasPrefix(target, page) || !strings.Contains(target, "Nothing+was+changed") {
		r.t.Errorf("answer = %d to %q, want %s with a reason", rec.Code, target, page)
	}
}

func TestDecideFromStaleQueue(t *testing.T) {
	r := newStaleRig(t)
	var cats []int64
	for _, name := range []string{"kept", "old"} {
		cat, err := r.st.CreateCategory(t.Context(), name, "")
		if err != nil {
			t.Fatal(err)
		}
		cats = append(cats, cat.ID)
	}
	const listView = "/queue?platform=twitter&view=list"
	for _, c := range []struct {
		name, page string
		form       url.Values
		want       string
	}{
		{"htmx", listView, url.Values{}, "/queue?error=Nothing+was+changed"},
		{"form", "", url.Values{"return_to": {listView}}, "/queue?error=Nothing+was+changed"},
	} {
		approved := r.add("approved-"+c.name, 0)
		path := r.approve(approved)
		if err := r.st.SetItemCategories(t.Context(), approved.ID, cats[:1]); err != nil {
			t.Fatal(err)
		}
		c.form.Set("categories_submitted", "1")
		c.form.Set("category_id", fmt.Sprint(cats[1]))
		for _, action := range []string{"approve", "reject"} {
			rec := r.post(fmt.Sprintf("/queue/%d/%s", approved.ID, action), c.form, c.page)
			r.wantStale(rec, c.want)
			if back := rec.Header().Get("HX-Redirect") + rec.Header().Get("Location"); !strings.HasSuffix(back, "&platform=twitter&view=list") {
				t.Errorf("%s from a filtered list leads to %q", action, back)
			}
			item, err := r.st.GetItem(t.Context(), approved.ID)
			if err != nil || item.Status != store.StatusApproved || len(item.Categories) != 1 || item.Categories[0].ID != cats[0] {
				t.Fatalf("%s from a stale page changed a library item: %+v, %v", action, item, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("%s from a stale page removed a library file: %v", action, err)
			}
		}

		downloading := r.add("downloading-"+c.name, 0)
		if err := r.st.MarkItemDownloading(t.Context(), downloading.ID, nil, false); err != nil {
			t.Fatal(err)
		}
		r.wantStale(r.post(fmt.Sprintf("/queue/%d/reject", downloading.ID), c.form, c.page), c.want)
		if got := r.status(downloading.ID); got != store.StatusDownloading {
			t.Errorf("rejecting an item during its download = %s", got)
		}
	}
	r.wantStale(r.post("/queue/999/reject", nil, "/queue"), "/queue?")

	waiting := r.add("waiting", 0)
	if rec := r.post(fmt.Sprintf("/queue/%d/reject", waiting.ID), nil, "/queue"); rec.Code != http.StatusOK || r.status(waiting.ID) != store.StatusRejected {
		t.Errorf("reject = %d, item is %s", rec.Code, r.status(waiting.ID))
	}
}

var seenField = regexp.MustCompile(`name="seen" value="([^"]*)"`)

func TestResolveStaleDuplicatePair(t *testing.T) {
	r := newStaleRig(t)
	left := r.add("left", 0)
	leftPath := r.approve(left)
	right := r.add("right", left.ID)
	pairs, _, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{Status: store.DupStatusOpen})
	if err != nil || len(pairs) != 1 {
		t.Fatalf("pairs = %+v, %v", pairs, err)
	}
	resolve := fmt.Sprintf("/duplicates/%d/resolve", pairs[0].ID)

	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/duplicates", nil))
	fields := seenField.FindAllStringSubmatch(rec.Body.String(), -1)
	if len(fields) != 4 {
		t.Fatalf("%d of the 4 forms say what they showed", len(fields))
	}
	seen := html.UnescapeString(fields[0][1])

	// The right copy is approved in the viewer while the page is open.
	rightPath := r.approve(right)
	decideAll := func(seen string) {
		t.Helper()
		for _, action := range []string{"keep_left", "keep_right", "reject_both"} {
			r.wantStale(r.post(resolve, url.Values{"action": {action}, "seen": {seen}}, "/duplicates"), "/duplicates")
		}
		for id, path := range map[int64]string{left.ID: leftPath, right.ID: rightPath} {
			if _, err := os.Stat(path); err != nil || r.status(id) != store.StatusApproved {
				t.Errorf("item %d is %s, %v", id, r.status(id), err)
			}
		}
	}
	decideAll(seen)
	decideAll("")

	// Another tab kept both.
	pair, err := r.st.GetDuplicatePair(t.Context(), pairs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	seen = pair.State()
	if rec := r.post(resolve, url.Values{"action": {"keep_both"}, "seen": {seen}}, "/duplicates"); rec.Code != http.StatusOK {
		t.Fatalf("keep both = %d %s", rec.Code, rec.Body)
	}
	decideAll(seen)
	// Nor may a page that knows the pair is closed.
	if pair, err = r.st.GetDuplicatePair(t.Context(), pair.ID); err != nil {
		t.Fatal(err)
	}
	decideAll(pair.State())
}

// An item can be in several pairs. After a decision that changes it, the other
// pairs on the page show it as it was.
func TestDecisionUpdatesOtherPairs(t *testing.T) {
	for _, action := range []string{"keep_right", "keep_both"} {
		r := newStaleRig(t)
		for _, inOther := range []bool{true, false} {
			left := r.add(fmt.Sprint("left", inOther), 0)
			r.approve(left)
			right := r.add(fmt.Sprint("right", inOther), left.ID)
			pairs, _, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{})
			if err != nil || len(pairs) == 0 {
				t.Fatalf("%d pairs, %v", len(pairs), err)
			}
			pair := pairs[slices.IndexFunc(pairs, func(p store.DuplicatePair) bool { return p.LeftItemID == left.ID })]
			if inOther {
				other := r.add("other", 0)
				if _, err := r.st.UpsertDuplicatePair(t.Context(), other.ID, right.ID, 0, 90, "", store.DupMatchDuplicate); err != nil {
					t.Fatal(err)
				}
			}
			rec := r.post(fmt.Sprintf("/duplicates/%d/resolve", pair.ID), url.Values{"action": {action}, "seen": {pair.State()}}, "/duplicates")
			if refresh := rec.Header().Get("HX-Refresh") == "true"; rec.Code != http.StatusOK || refresh != inOther {
				t.Errorf("%s = %d, loads the page again: %v, want %v", action, rec.Code, refresh, inOther)
			}
		}
	}
}

func TestRejectIncomingKeepsDownloads(t *testing.T) {
	r := newStaleRig(t)
	kept := r.add("kept", 0)
	r.approve(kept)
	downloading, waiting := r.add("downloading", kept.ID), r.add("waiting", kept.ID)
	if err := r.st.MarkItemDownloading(t.Context(), downloading.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	r.post("/duplicates/reject-incoming", url.Values{"id": {fmt.Sprint(downloading.ID), fmt.Sprint(waiting.ID)}}, "")
	if got := r.status(downloading.ID); got != store.StatusDownloading {
		t.Errorf("the approved copy being downloaded = %s", got)
	}
	if got := r.status(waiting.ID); got != store.ErrNotFound.Error() {
		t.Errorf("the waiting copy = %s", got)
	}
}

// A form that was cut off has lost its filters, so it must not be acted on.
func TestCutOffForm(t *testing.T) {
	r := newStaleRig(t)
	item := r.add("clip", 0)
	req := httptest.NewRequest(http.MethodPost, "/queue/approve-all", io.MultiReader(strings.NewReader("platform=youtube"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	if got := r.status(item.ID); rec.Code != http.StatusBadRequest || got != store.StatusPending {
		t.Errorf("a cut-off form answers %d and leaves the item %s", rec.Code, got)
	}
}

// Leaving the page right after an action must not stop it.
func TestActionOutlivesItsPage(t *testing.T) {
	r := newStaleRig(t)
	item := r.add("clip", 0)
	ctx, leave := context.WithCancel(t.Context())
	leave()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("/queue/%d/reject", item.ID), nil)
	r.srv.ServeHTTP(httptest.NewRecorder(), req)
	if got := r.status(item.ID); got != store.StatusRejected {
		t.Errorf("the item is %s, want it rejected", got)
	}
}
