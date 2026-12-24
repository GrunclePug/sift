package ingest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/sift/internal/store"
)

func (r *pullRig) add(name string, dupOf int64) store.Item {
	r.t.Helper()
	link := "https://www.youtube.com/watch?v=" + name
	item, _, err := r.st.InsertPendingItem(r.t.Context(), store.UpsertItemInput{
		CreatorID: r.src.CreatorID, Platform: store.PlatformYouTube, SourceItemID: name, SourceURL: link, CanonicalURL: link,
		Title: name, MediaType: store.MediaVideo, DupOfItemID: dupOf,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return item
}

// approved adds an item that is in the library, with its file.
func (r *pullRig) approved(name string, dupOf int64) store.Item {
	r.t.Helper()
	item := r.add(name, dupOf)
	rel := "library/" + name + ".mp4"
	if err := os.WriteFile(filepath.Join(r.mgr.cfg.MediaDir, rel), []byte(name), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.MarkItemApproved(r.t.Context(), item.ID, rel, "", 4, 3, 1, 1, "video/mp4", "", "", nil, false); err != nil {
		r.t.Fatal(err)
	}
	return item
}

// pair returns the open pair that shows an item on the right.
func (r *pullRig) pair(right store.Item) store.DuplicatePair {
	r.t.Helper()
	pairs, _, err := r.st.ListDuplicatePairs(r.t.Context(), store.DuplicatePairFilter{Limit: 100})
	if err != nil {
		r.t.Fatal(err)
	}
	for _, pair := range pairs {
		if pair.RightItemID == right.ID {
			return pair
		}
	}
	r.t.Fatalf("no pair with %q on the right", right.Title)
	return store.DuplicatePair{}
}

func youtubeRig(t *testing.T) *pullRig {
	t.Helper()
	return newPullRig(t, store.Source{Platform: store.PlatformYouTube, InputURL: "https://www.youtube.com/@demo"})
}

// A page that already shows the download must not end it either.
func TestPairDuringDownload(t *testing.T) {
	r := youtubeRig(t)
	online := filepath.Join(t.TempDir(), "online")
	writeTool(t, r.tool, fmt.Sprintf(`while [ "$#" -gt 0 ]; do
  [ "$1" = -o ] && out=$2
  shift
done
until [ -e '%s' ]; do sleep 0.01; done
printf clip > "$(dirname "$out")/clip.mp4"
`, online))
	left := r.approved("left", 0)
	right := r.add("right", left.ID)
	if item, err := r.mgr.ApproveItem(t.Context(), right.ID, nil, false); err != nil || item.Status != store.StatusDownloading {
		t.Fatalf("approve = %s, %v", item.Status, err)
	}
	pair := r.pair(right)
	for _, action := range []string{"keep_left", "keep_right", "keep_both", "reject_both"} {
		if _, err := r.mgr.ResolveDuplicatePair(t.Context(), pair.ID, action, pair.State()); !errors.Is(err, ErrDecided) {
			t.Errorf("%s during the download = %v, want ErrDecided", action, err)
		}
	}
	if err := os.WriteFile(online, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		item, err := r.st.GetItem(t.Context(), right.ID)
		return err == nil && item.Status == store.StatusApproved
	})
	if item, err := r.st.GetItem(t.Context(), left.ID); err != nil || item.Status != store.StatusApproved {
		t.Errorf("the other copy is %q, %v", item.Status, err)
	}
}

// Opposite decisions from two tabs must not remove both copies.
func TestConcurrentPairDecisions(t *testing.T) {
	r := youtubeRig(t)
	for n := range 20 {
		left := r.approved(fmt.Sprint("left", n), 0)
		right := r.approved(fmt.Sprint("right", n), left.ID)
		pair := r.pair(right)
		var tabs sync.WaitGroup
		errs := make([]error, 2)
		for i, action := range []string{"keep_left", "keep_right"} {
			tabs.Go(func() {
				_, errs[i] = r.mgr.ResolveDuplicatePair(t.Context(), pair.ID, action, pair.State())
			})
		}
		tabs.Wait()
		kept := 0
		for _, item := range []store.Item{left, right} {
			if _, err := r.st.GetItem(t.Context(), item.ID); err == nil {
				kept++
			}
		}
		if kept != 1 || (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("pair %d: %d copies left after %v", n, kept, errs)
		}
	}
}
