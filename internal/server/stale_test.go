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
	"strings"
	"testing"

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

func (r *staleRig) post(path string, form url.Values, htmx bool) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if htmx {
		req.Header.Set("HX-Request", "true")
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

func TestRejectFromStaleQueue(t *testing.T) {
	r := newStaleRig(t)
	back := url.Values{"return_to": {"/queue?view=list"}}
	for _, htmx := range []bool{true, false} {
		approved := r.add(fmt.Sprint("approved", htmx), 0)
		path := r.approve(approved)
		r.wantStale(r.post(fmt.Sprintf("/queue/%d/reject", approved.ID), back, htmx), "/queue?")
		if _, err := os.Stat(path); err != nil || r.status(approved.ID) != store.StatusApproved {
			t.Errorf("rejecting from a stale page removed a library item: %s, %v", r.status(approved.ID), err)
		}

		downloading := r.add(fmt.Sprint("downloading", htmx), 0)
		if err := r.st.MarkItemDownloading(t.Context(), downloading.ID, nil, false); err != nil {
			t.Fatal(err)
		}
		r.wantStale(r.post(fmt.Sprintf("/queue/%d/reject", downloading.ID), back, htmx), "/queue?")
		if got := r.status(downloading.ID); got != store.StatusDownloading {
			t.Errorf("rejecting an item during its download = %s", got)
		}
	}
	r.wantStale(r.post("/queue/999/reject", back, true), "/queue?")

	waiting := r.add("waiting", 0)
	if rec := r.post(fmt.Sprintf("/queue/%d/reject", waiting.ID), back, true); rec.Code != http.StatusOK || r.status(waiting.ID) != store.StatusRejected {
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
	untouched := func() {
		t.Helper()
		for id, path := range map[int64]string{left.ID: leftPath, right.ID: rightPath} {
			if _, err := os.Stat(path); err != nil || r.status(id) != store.StatusApproved {
				t.Errorf("item %d is %s, %v", id, r.status(id), err)
			}
		}
	}
	for _, action := range []string{"keep_left", "keep_right", "reject_both"} {
		r.wantStale(r.post(resolve, url.Values{"action": {action}, "seen": {seen}}, true), "/duplicates")
	}
	untouched()

	// Another tab kept both.
	if rec := r.post(resolve, url.Values{"action": {"keep_both"}}, true); rec.Code != http.StatusOK {
		t.Fatalf("keep both = %d %s", rec.Code, rec.Body)
	}
	for _, action := range []string{"keep_left", "keep_right", "reject_both"} {
		r.wantStale(r.post(resolve, url.Values{"action": {action}}, true), "/duplicates")
	}
	untouched()
}

func TestRejectIncomingKeepsDownloads(t *testing.T) {
	r := newStaleRig(t)
	kept := r.add("kept", 0)
	r.approve(kept)
	downloading, waiting := r.add("downloading", kept.ID), r.add("waiting", kept.ID)
	if err := r.st.MarkItemDownloading(t.Context(), downloading.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	r.post("/duplicates/reject-incoming", nil, false)
	if got := r.status(downloading.ID); got != store.StatusDownloading {
		t.Errorf("the approved copy being downloaded = %s", got)
	}
	if got := r.status(waiting.ID); got != store.ErrNotFound.Error() {
		t.Errorf("the waiting copy = %s", got)
	}
}
