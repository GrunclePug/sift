package store

import (
	"testing"
)

// pairsSetup adds items a, b and c, where b and c were pulled as copies of a.
func pairsSetup(t *testing.T) (*Store, map[string]int64) {
	t.Helper()
	st := openTestStore(t)
	creator, err := st.CreateCreator(t.Context(), "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, name := range []string{"a", "b", "c"} {
		link := "https://x.com/demo/status/" + name
		item, _, err := st.InsertPendingItem(t.Context(), UpsertItemInput{
			CreatorID: creator.ID, Platform: PlatformTwitter, SourceItemID: name, SourceURL: link, CanonicalURL: link, Title: name,
			MediaType: MediaVideo, DupOfItemID: ids["a"],
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = item.ID
	}
	return st, ids
}

// queue and pairs return what the queue and the duplicates page show.
func queue(t *testing.T, st *Store) string {
	t.Helper()
	items, _, err := st.ListItems(t.Context(), ItemFilter{Statuses: []string{StatusPending, StatusFailed}, ExcludeDuplicates: true, Sort: "id"})
	if err != nil {
		t.Fatal(err)
	}
	titles := ""
	for _, item := range items {
		titles += item.Title
	}
	return titles
}

func openPairs(t *testing.T, st *Store) int {
	t.Helper()
	_, total, err := st.ListDuplicatePairs(t.Context(), DuplicatePairFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

func TestRejectingOriginalShowsItsCopies(t *testing.T) {
	st, ids := pairsSetup(t)
	if got := queue(t, st); got != "" || openPairs(t, st) != 2 {
		t.Fatalf("at first, the queue has %q, and %d pairs are open", got, openPairs(t, st))
	}
	if _, err := st.RejectItem(t.Context(), ids["a"]); err != nil {
		t.Fatal(err)
	}
	if got := queue(t, st); got != "bc" || openPairs(t, st) != 0 {
		t.Errorf("the queue has %q, want the two copies, and %d pairs are open", got, openPairs(t, st))
	}
}

func approveItem(t *testing.T, st *Store, id int64) {
	t.Helper()
	if err := st.MarkItemApproved(t.Context(), id, "library/clip.mp4", "", 0, 0, 0, 0, "", "", "", nil, false); err != nil {
		t.Fatal(err)
	}
}

// flagRejected makes an item match a source that was rejected before.
func flagRejected(t *testing.T, st *Store, itemID int64) {
	t.Helper()
	if err := st.RecordRejectedSource(t.Context(), RejectedSource{Platform: PlatformTwitter, SourceItemID: "old", SourceURL: "https://x.com/demo/status/old"}); err != nil {
		t.Fatal(err)
	}
	rejected, err := st.ListRejected(t.Context(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rejected {
		if r.SourceItemID == "old" {
			if err := st.SetItemDuplicate(t.Context(), itemID, 0, r.ID, 95, "Matches rejected"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The pair would otherwise offer to reject what is in the library now.
func TestApprovingClosesPairWithRejected(t *testing.T) {
	st, ids := pairsSetup(t)
	flagRejected(t, st, ids["a"])
	if got := openPairs(t, st); got != 3 {
		t.Fatalf("%d pairs are open, want 3", got)
	}
	approveItem(t, st, ids["a"])
	if got := openPairs(t, st); got != 2 {
		t.Errorf("%d pairs are open, want the 2 with other items", got)
	}
}

// What earlier versions left behind is put right.
func TestStuckDuplicatesMigration(t *testing.T) {
	st, ids := pairsSetup(t)
	flagRejected(t, st, ids["a"])
	for _, change := range []string{
		`UPDATE items SET status = 'approved' WHERE title = 'a'`,
		`UPDATE duplicate_pairs SET status = 'resolved' WHERE right_item_id = (SELECT id FROM items WHERE title = 'b')`,
		`UPDATE items SET status = 'failed' WHERE title = 'b'`,
	} {
		if _, err := st.write.ExecContext(t.Context(), change); err != nil {
			t.Fatal(err)
		}
	}
	if got := queue(t, st); got != "" || openPairs(t, st) != 2 {
		t.Fatalf("before, the queue has %q, and %d pairs are open", got, openPairs(t, st))
	}
	migration, err := migrationFS.ReadFile("migrations/005_stuck_duplicates.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.write.ExecContext(t.Context(), string(migration)); err != nil {
		t.Fatal(err)
	}
	if got := queue(t, st); got != "b" || openPairs(t, st) != 1 {
		t.Errorf("the queue has %q, want b, and %d pairs are open, want the one of c", got, openPairs(t, st))
	}
}
