package server

import (
	"fmt"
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
		{store.StatusPending, "Approve Chunk (2)", store.StatusApproved, store.StatusFailed},
		{"active", "Approve Chunk (2)", store.StatusApproved, store.StatusFailed},
		{store.StatusFailed, "Retry Chunk (1)", store.StatusPending, store.StatusApproved},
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
				fields.Set(field[1], field[2])
			}
			r.post("/queue/approve-all", fields, "")
		}
		got := []string{r.status(pending[0].ID), r.status(pending[1].ID), r.status(failed.ID), r.status(downloading.ID)}
		if want := []string{c.pending, c.pending, c.failed, store.StatusDownloading}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: items became %v, want %v", c.status, got, want)
		}
	}
}

// A pair can't be decided on during a download, so its buttons must not offer
// that.
func TestPairButtonsDuringDownload(t *testing.T) {
	r := newStaleRig(t)
	left := r.add("left", 0)
	r.approve(left)
	right := r.add("right", left.ID)
	disabled := regexp.MustCompile(`<fieldset[^>]* disabled`)
	if disabled.MatchString(r.page("/duplicates")) {
		t.Error("the buttons of a waiting pair are disabled")
	}
	if err := r.st.MarkItemDownloading(t.Context(), right.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	if page := r.page("/duplicates"); !disabled.MatchString(page) || !strings.Contains(page, "Downloading...") {
		t.Error("the pair doesn't show its download")
	}
}
