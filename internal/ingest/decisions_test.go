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
		if kept != 1 {
			t.Fatalf("pair %d: %d copies left after %v", n, kept, errs)
		}
	}
}

// A scan that read the fingerprints before an item was rejected opens a pair
// with it afterwards. No answer to that may bring the item back.
func TestPairWithRejectedItem(t *testing.T) {
	for _, action := range []string{"keep_left", "keep_right", "keep_both", "reject_both"} {
		r := youtubeRig(t)
		left, right := r.approved("left", 0), r.add("right", 0)
		if err := r.mgr.RejectItem(t.Context(), right.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.st.UpsertDuplicatePair(t.Context(), left.ID, right.ID, 0, 95, "", store.DupMatchDuplicate); err != nil {
			t.Fatal(err)
		}
		pair := r.pair(right)
		if _, err := r.mgr.ResolveDuplicatePair(t.Context(), pair.ID, action, pair.State()); err != nil {
			t.Errorf("%s: %v", action, err)
		}
		for id, want := range map[int64]string{left.ID: store.StatusApproved, right.ID: store.StatusRejected} {
			if item, err := r.st.GetItem(t.Context(), id); err != nil || item.Status != want {
				t.Errorf("%s: item %q became %s (%v), want %s", action, item.Title, item.Status, err, want)
			}
		}
		if _, open, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{}); err != nil || open != 0 {
			t.Errorf("%s: %d pairs are still open, %v", action, open, err)
		}
	}
}

// Keeping the new copy must not lose sight of the pair if its download fails.
func TestFailedReplacement(t *testing.T) {
	r := youtubeRig(t)
	left := r.add("left", 0)
	right := r.add("right", left.ID)
	keepRight := func() {
		t.Helper()
		pair := r.pair(right)
		if _, err := r.mgr.ResolveDuplicatePair(t.Context(), pair.ID, "keep_right", pair.State()); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(want string) {
		t.Helper()
		waitUntil(t, 5*time.Second, func() bool {
			item, err := r.st.GetItem(t.Context(), right.ID)
			jobs, _ := r.st.ListJobs(t.Context(), 1)
			return err == nil && item.Status == want && jobs[0].FinishedAt != "" && !r.mgr.PairHeld(store.DuplicatePair{LeftItem: &item})
		})
	}
	offline := filepath.Join(t.TempDir(), "offline")
	writeTool(t, r.tool, fmt.Sprintf("until [ -e '%s' ]; do sleep 0.01; done; exit 1\n", offline))
	keepRight()
	// Approved now, the other copy would be deleted from the library in the end.
	if _, err := r.mgr.ApproveItem(t.Context(), left.ID, nil, false); !errors.Is(err, ErrDecided) {
		t.Errorf("approving the other copy during the download = %v, want ErrDecided", err)
	}
	if err := os.WriteFile(offline, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	finish(store.StatusFailed)
	if item, err := r.st.GetItem(t.Context(), left.ID); err != nil || item.Status != store.StatusPending {
		t.Errorf("after the failed download, the other copy is %q, %v", item.Status, err)
	}

	writeTool(t, r.tool, `while [ "$#" -gt 0 ]; do
  [ "$1" = -o ] && out=$2
  shift
done
printf clip > "$(dirname "$out")/clip.mp4"
`)
	keepRight()
	finish(store.StatusApproved)
	if _, err := r.st.GetItem(t.Context(), left.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the replaced copy = %v, want ErrNotFound", err)
	}
	if _, open, err := r.st.ListDuplicatePairs(t.Context(), store.DuplicatePairFilter{}); err != nil || open != 0 {
		t.Errorf("%d pairs are still open, %v", open, err)
	}
}

// The rejected list needs all that to restore the right file.
func TestReplacedCopyKeepsTypeAndLink(t *testing.T) {
	r := youtubeRig(t)
	link, file := "https://www.instagram.com/p/old/", "https://cdn.test/old.jpg"
	old, _, err := r.st.InsertPendingItem(t.Context(), store.UpsertItemInput{
		CreatorID: r.src.CreatorID, SourceID: r.src.ID, Platform: store.PlatformInstagram, SourceItemID: "old", SourceURL: link, CanonicalURL: link,
		Title: "old", MediaType: store.MediaImage, RemoteMediaURL: file,
	})
	if err != nil {
		t.Fatal(err)
	}
	right := r.approved("right", old.ID)
	pair := r.pair(right)
	if _, err := r.mgr.ResolveDuplicatePair(t.Context(), pair.ID, "keep_right", pair.State()); err != nil {
		t.Fatal(err)
	}
	rej := r.rejected()["old"]
	if rej.MediaType != store.MediaImage || rej.RemoteMediaURL != file || rej.SourceID != r.src.ID || rej.CreatorID != r.src.CreatorID {
		t.Errorf("rejected = %+v, want the image", rej)
	}
}
