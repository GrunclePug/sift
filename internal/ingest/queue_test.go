package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/store"
)

// However many downloads wait, none may fail for it: not when they are approved
// in a row, and not when a restart resumes them.
func TestManyDownloads(t *testing.T) {
	const videos = 400
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("\x00clip"))
	}))
	t.Cleanup(site.Close)
	r := youtubeRig(t)
	count := func() store.Counts {
		counts, err := r.st.Counts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return counts
	}

	busy := NewManager(r.st, r.mgr.cfg, r.mgr.logger) // never gets to a download
	for n := range videos {
		link := fmt.Sprintf("https://x.com/demo/status/%d", n)
		item, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
			CreatorID: r.src.CreatorID, Platform: store.PlatformTwitter, SourceItemID: fmt.Sprint(n), SourceURL: link, CanonicalURL: link,
			MediaType: store.MediaVideo, RemoteMediaURL: fmt.Sprintf("%s/%d.mp4", site.URL, n),
		})
		if err != nil {
			t.Fatal(err)
		}
		if item, err := busy.ApproveItem(t.Context(), item.ID, nil, false); err != nil || item.Status != store.StatusDownloading {
			t.Fatalf("approving video %d = %q, %v", n+1, item.Status, err)
		}
	}
	if got := count(); got.Downloading != videos || got.Failed != 0 {
		t.Errorf("%d items wait for their download and %d failed, want %d and none", got.Downloading, got.Failed, videos)
	}

	if err := r.mgr.ResumeDownloads(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Minute, func() bool { return count().Downloading == 0 })
	if got := count(); got.Approved != videos || got.Failed != 0 {
		t.Errorf("%d items were downloaded and %d failed, want %d and none", got.Approved, got.Failed, videos)
	}
}

// Stop lets the workers finish what waits, so nothing that was accepted is lost.
func TestStopFinishesQueue(t *testing.T) {
	r := youtubeRig(t)
	writeTool(t, r.tool, "exit 1\n")
	var items []store.Item
	for n := range 5 {
		item := r.add(fmt.Sprint("clip", n), 0)
		if _, err := r.mgr.ApproveItem(t.Context(), item.ID, nil, false); err != nil {
			t.Fatal(err)
		}
		items = append(items, item)
	}
	r.mgr.Stop()
	for _, item := range items {
		if got, err := r.st.GetItem(t.Context(), item.ID); err != nil || got.Status != store.StatusFailed {
			t.Errorf("%s is %q after Stop (%v), want its download tried", item.Title, got.Status, err)
		}
	}
	if _, err := r.mgr.EnqueuePullSource(t.Context(), r.src.ID); err == nil {
		t.Error("a stopped manager took a task")
	}
}

// Surer matches between queued items must not use up the limit.
func TestIncomingAmongManyQueuedCopies(t *testing.T) {
	r := youtubeRig(t)
	library := r.approved("library", 0)
	copied := r.add("copy", library.ID)
	var queued []store.Item
	for n := range 46 { // each with each is 1035 pairs
		item := r.add(fmt.Sprint(n), 0)
		for _, other := range queued {
			if _, err := r.st.UpsertDuplicatePair(t.Context(), other.ID, item.ID, 0, 100, "Exact SHA-256 match", store.DupMatchExact); err != nil {
				t.Fatal(err)
			}
		}
		queued = append(queued, item)
	}
	incoming, err := r.mgr.IncomingDuplicates(t.Context(), store.DuplicatePairFilter{})
	if err != nil || len(incoming) != 1 || incoming[0].ItemID != copied.ID {
		t.Errorf("incoming = %+v (%v), want the copy of the library's item", incoming, err)
	}
}
