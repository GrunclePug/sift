package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "sift.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSQLitePools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "data", "sift ?#%.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database path: %v", err)
	}
	if got := st.write.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("writer max connections = %d, want 1", got)
	}
	if got := st.read.Stats().MaxOpenConnections; got != 4 {
		t.Errorf("reader max connections = %d, want 4", got)
	}
	if _, err := st.read.ExecContext(ctx, "CREATE TABLE unexpected (id INTEGER)"); err == nil {
		t.Fatal("reader accepted a write")
	}

	snapshot, err := st.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snapshot.Rollback() }()
	var count int
	if err := snapshot.QueryRowContext(ctx, "SELECT COUNT(*) FROM creators").Scan(&count); err != nil || count != 0 {
		t.Fatalf("initial snapshot: count=%d, err=%v", count, err)
	}
	creator, err := st.CreateCreator(ctx, "Concurrent creator", "", nil)
	if err != nil {
		t.Fatalf("write while a read snapshot is open: %v", err)
	}
	if err := snapshot.QueryRowContext(ctx, "SELECT COUNT(*) FROM creators").Scan(&count); err != nil || count != 0 {
		t.Fatalf("snapshot after write: count=%d, err=%v", count, err)
	}
	if _, err := st.GetCreator(ctx, creator.ID); err != nil {
		t.Fatalf("read outside snapshot: %v", err)
	}
}

func TestCreatorsCategoriesAndApprovalLifecycle(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	catVFX, err := st.CreateCategory(ctx, "VFX", "#22c55e")
	if err != nil {
		t.Fatalf("CreateCategory VFX: %v", err)
	}
	catTutorials, err := st.CreateCategory(ctx, "Tutorials", "#2f7cf6")
	if err != nil {
		t.Fatalf("CreateCategory Tutorials: %v", err)
	}

	creator, err := st.CreateCreator(ctx, "Demo Creator", "Test notes", []int64{catVFX.ID})
	if err != nil {
		t.Fatalf("CreateCreator: %v", err)
	}
	if creator.Slug != "demo-creator" {
		t.Errorf("Slug = %q, want demo-creator", creator.Slug)
	}

	src, err := st.CreateSource(ctx, Source{
		CreatorID:     creator.ID,
		Platform:      PlatformYouTube,
		Label:         "@demo",
		InputURL:      "https://www.youtube.com/@demo",
		IncludeVideos: true,
		IncludeShorts: false,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateSource: %v", err)
	}

	// Insert pending item -> should auto-inherit creator's default category (VFX).
	it, created, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    creator.ID,
		SourceID:     src.ID,
		Platform:     PlatformYouTube,
		SourceItemID: "abc123",
		SourceURL:    "https://www.youtube.com/watch?v=abc123",
		CanonicalURL: "https://www.youtube.com/watch?v=abc123",
		Title:        "Shader Breakdown",
		MediaType:    MediaVideo,
		PublishedAt:  "2026-11-01T00:00:00Z",
	})
	if err != nil || !created {
		t.Fatalf("InsertPendingItem: created=%v err=%v", created, err)
	}
	if len(it.Categories) != 1 || it.Categories[0].ID != catVFX.ID {
		t.Fatalf("expected default category VFX, got %+v", it.Categories)
	}

	// Duplicate insert must be skipped.
	if _, dupCreated, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    creator.ID,
		SourceID:     src.ID,
		Platform:     PlatformYouTube,
		SourceItemID: "abc123",
		SourceURL:    "https://www.youtube.com/watch?v=abc123",
		CanonicalURL: "https://www.youtube.com/watch?v=abc123",
		Title:        "Shader Breakdown",
		MediaType:    MediaVideo,
	}); err != nil || dupCreated {
		t.Fatalf("duplicate insert: created=%v err=%v", dupCreated, err)
	}

	// Approve and attach both categories.
	if err := st.MarkItemApproved(ctx, it.ID, "library/demo-creator/youtube/video/clip.mp4", "thumbs/demo-creator/youtube/abc123.jpg",
		1920, 1080, 125.5, 42000, "video/mp4", "", "", []int64{catVFX.ID, catTutorials.ID}, true); err != nil {
		t.Fatalf("MarkItemApproved: %v", err)
	}

	// Multi-category filter + search query.
	found, total, err := st.ListItems(ctx, ItemFilter{
		Statuses:    []string{StatusApproved},
		CategoryIDs: []int64{catVFX.ID, catTutorials.ID},
		Query:       "Shader",
	})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total != 1 || len(found) != 1 || found[0].ID != it.ID {
		t.Fatalf("expected 1 filtered item, got total=%d len=%d", total, len(found))
	}
}

func TestRejectionMemoryPersistsAcrossCreatorDeletionAndUnreject(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	c1, err := st.CreateCreator(ctx, "Artist One", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	it, created, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    c1.ID,
		Platform:     PlatformTwitter,
		SourceItemID: "tweet_999_1",
		SourceURL:    "https://x.com/artist/status/999",
		CanonicalURL: "https://x.com/artist/status/999",
		Title:        "Sketch #1",
		MediaType:    MediaImage,
		StagedPath:   "staging/artist-one/twitter/tweet_999_1.jpg",

		RemoteMediaURL: "https://cdn.example.com/999.jpg",
	})
	if err != nil || !created {
		t.Fatalf("insert pending: created=%v err=%v", created, err)
	}

	cleanup, err := st.RejectItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("RejectItem: %v", err)
	}
	if cleanup.StagedPath != "staging/artist-one/twitter/tweet_999_1.jpg" {
		t.Errorf("cleanup.StagedPath = %q", cleanup.StagedPath)
	}
	if err := st.MarkItemDownloading(ctx, it.ID, nil, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("downloading a rejected item = %v, want ErrNotFound", err)
	}
	// A download that was running then fails without its item.
	if err := st.MarkItemFailed(ctx, it.ID, "no file"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetItem(ctx, it.ID); err != nil || got.Status != StatusRejected {
		t.Fatalf("after a failed download, the rejected item is %q, %v", got.Status, err)
	}

	// Delete the creator completely and recreate it.
	if _, err := st.DeleteCreator(ctx, c1.ID); err != nil {
		t.Fatalf("DeleteCreator: %v", err)
	}
	c2, err := st.CreateCreator(ctx, "Artist One", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Rejected source must STILL be remembered by canonical URL or source ID.
	rejected, exists, err := st.IsRejectedOrTracked(ctx, PlatformTwitter, "other_id", "https://x.com/artist/status/999", "https://x.com/artist/status/999")
	if err != nil || !rejected || exists {
		t.Fatalf("expected rejected=true by URL, got rejected=%v exists=%v err=%v", rejected, exists, err)
	}
	if _, createdAgain, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    c2.ID,
		Platform:     PlatformTwitter,
		SourceItemID: "tweet_999_1",
		SourceURL:    "https://x.com/artist/status/999",
		CanonicalURL: "https://x.com/artist/status/999",
		Title:        "Sketch #1",
		MediaType:    MediaImage,
	}); err != nil || createdAgain {
		t.Fatalf("rejected item must not be re-inserted: created=%v err=%v", createdAgain, err)
	}

	// Un-rejecting allows future pulls to add it again.
	rejList, err := st.ListRejected(ctx, "Sketch", 10)
	if err != nil || len(rejList) != 1 {
		t.Fatalf("ListRejected: len=%d err=%v", len(rejList), err)
	}
	if rej, err := st.GetRejectedSource(ctx, rejList[0].ID); err != nil || rej.RemoteMediaURL != "https://cdn.example.com/999.jpg" {
		t.Errorf("the rejection has the link %q (%v)", rej.RemoteMediaURL, err)
	}
	if err := st.Unreject(ctx, rejList[0].ID); err != nil {
		t.Fatalf("Unreject: %v", err)
	}
	if _, createdAfterRestore, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    c2.ID,
		Platform:     PlatformTwitter,
		SourceItemID: "tweet_999_1",
		SourceURL:    "https://x.com/artist/status/999",
		CanonicalURL: "https://x.com/artist/status/999",
		Title:        "Sketch #1",
		MediaType:    MediaImage,
	}); err != nil || !createdAfterRestore {
		t.Fatalf("expected item insert after Unreject: created=%v err=%v", createdAfterRestore, err)
	}
}

func TestDeduplicationFingerprintsAndHydration(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	creator, err := st.CreateCreator(ctx, "CrossPoster", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Approved YouTube short initially missing fingerprints (legacy item).
	orig, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     PlatformYouTube,
		SourceItemID: "yt_short_1",
		SourceURL:    "https://www.youtube.com/shorts/yt_short_1",
		CanonicalURL: "https://www.youtube.com/shorts/yt_short_1",
		Title:        "Dance Clip",
		MediaType:    MediaShort,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, orig.ID, "library/crossposter/youtube/short/yt_short_1.mp4", "thumbs/crossposter/youtube/yt_short_1.jpg",
		1080, 1920, 18.0, 2000000, "video/mp4", "", "", nil, false); err != nil {
		t.Fatal(err)
	}

	missing, err := st.ListItemsMissingFingerprints(ctx)
	if err != nil || len(missing) != 1 || missing[0].ID != orig.ID {
		t.Fatalf("ListItemsMissingFingerprints = %+v (err=%v), want [%d]", missing, err, orig.ID)
	}

	if err := st.UpdateItemFingerprints(ctx, orig.ID, "sha-orig", "v4:0001000200030004,0001000200030005,0001000200030006,0001000200030007", 0, 0, 0, 0); err != nil {
		t.Fatalf("UpdateItemFingerprints: %v", err)
	}
	missingAfter, err := st.ListItemsMissingFingerprints(ctx)
	if err != nil || len(missingAfter) != 0 {
		t.Fatalf("expected 0 missing fingerprints after update, got %d (err=%v)", len(missingAfter), err)
	}

	// Pending Twitter cross-post flagged against the approved YouTube short.
	dupPending, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:       creator.ID,
		Platform:        PlatformTwitter,
		SourceItemID:    "tw_vid_1",
		SourceURL:       "https://x.com/crossposter/status/101",
		CanonicalURL:    "https://x.com/crossposter/status/101",
		Title:           "Dance Clip on X",
		MediaType:       MediaVideo,
		DurationSeconds: 18.1,
		ContentSHA256:   "sha-tw-reencode",
		PHash:           "v4:0001000200030004,0001000200030005,0001000200030006,0001000200030007",
		DupOfItemID:     orig.ID,
		DupScore:        98,
		DupReason:       "98% video frame match",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-duplicate pending item rejected -> must persist hashes to rejected_sources.
	unwanted, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:     creator.ID,
		Platform:      PlatformYouTube,
		SourceItemID:  "yt_skip_1",
		SourceURL:     "https://www.youtube.com/watch?v=yt_skip_1",
		CanonicalURL:  "https://www.youtube.com/watch?v=yt_skip_1",
		Title:         "Ad Promo",
		MediaType:     MediaImage,
		ContentSHA256: "sha-unwanted",
		PHash:         "i:ff00ff00ff00ff00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RejectItem(ctx, unwanted.ID); err != nil {
		t.Fatalf("RejectItem unwanted: %v", err)
	}
	rejs, err := st.ListRejected(ctx, "Ad Promo", 10)
	if err != nil || len(rejs) != 1 {
		t.Fatalf("ListRejected = %+v err=%v", rejs, err)
	}
	if rejs[0].ContentSHA256 != "sha-unwanted" || rejs[0].PHash != "i:ff00ff00ff00ff00" {
		t.Errorf("rejected hashes not persisted: sha=%q phash=%q", rejs[0].ContentSHA256, rejs[0].PHash)
	}

	// Flagged pending item matching rejected source.
	dupRej, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:       creator.ID,
		Platform:        PlatformTwitter,
		SourceItemID:    "tw_ad_1",
		SourceURL:       "https://x.com/crossposter/status/102",
		CanonicalURL:    "https://x.com/crossposter/status/102",
		Title:           "Ad Promo on X",
		MediaType:       MediaImage,
		DupOfRejectedID: rejs[0].ID,
		DupScore:        100,
		DupReason:       "Matches rejected (100% visual image match)",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Both wait on the duplicates page instead of the queue, and know what they match.
	counts, err := st.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Pending != 2 || counts.QueueClean != 0 || counts.OpenDuplicatePairs != 2 {
		t.Errorf("Counts = %+v, want 2 pending items that are both in a pair", counts)
	}
	if got, err := st.GetItem(ctx, dupPending.ID); err != nil || got.DupOfItemID != orig.ID {
		t.Fatalf("DupOfItemID = %d err=%v, want %d", got.DupOfItemID, err, orig.ID)
	}
	if got, err := st.GetItem(ctx, dupRej.ID); err != nil || got.DupOfRejectedID != rejs[0].ID {
		t.Fatalf("DupOfRejectedID = %d err=%v, want %d", got.DupOfRejectedID, err, rejs[0].ID)
	}

	// Rejecting a duplicate of an existing library item tombstones its URL without copying visual hashes.
	if _, err := st.RejectItem(ctx, dupPending.ID); err != nil {
		t.Fatalf("RejectItem dupPending: %v", err)
	}
	twRejs, err := st.ListRejected(ctx, "Dance Clip on X", 10)
	if err != nil || len(twRejs) != 1 {
		t.Fatalf("ListRejected tw = %+v err=%v", twRejs, err)
	}
	if twRejs[0].ContentSHA256 != "" || twRejs[0].PHash != "" {
		t.Errorf("rejecting duplicate of existing item should not store visual hashes in rejected_sources: sha=%q phash=%q", twRejs[0].ContentSHA256, twRejs[0].PHash)
	}

	// ListFingerprints returns both active item fingerprints and rejected fingerprints.
	fps, err := st.ListFingerprints(ctx)
	if err != nil {
		t.Fatalf("ListFingerprints: %v", err)
	}
	var sawOrig, sawRej bool
	for _, fp := range fps {
		if fp.ItemID == orig.ID && fp.ContentSHA256 == "sha-orig" {
			sawOrig = true
		}
		if fp.RejectedID == rejs[0].ID && fp.PHash == "i:ff00ff00ff00ff00" {
			sawRej = true
		}
	}
	if !sawOrig || !sawRej {
		t.Errorf("ListFingerprints missing expected records: sawOrig=%v sawRej=%v (got %+v)", sawOrig, sawRej, fps)
	}

	// Verify migrated jobs table permits JobKindIndex.
	jobID, err := st.CreateJob(ctx, JobKindIndex, 0, 0, 0, "Index library")
	if err != nil || jobID <= 0 {
		t.Fatalf("CreateJob(JobKindIndex) = %d, %v", jobID, err)
	}
}

func TestDuplicatePairsQueueChunksAndKeptBothMemory(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	catArt, err := st.CreateCategory(ctx, "Art", "#2f7cf6")
	if err != nil {
		t.Fatal(err)
	}
	creator, err := st.CreateCreator(ctx, "MultiSource", "", []int64{catArt.ID})
	if err != nil {
		t.Fatal(err)
	}

	mkPending := func(platform, id, mediaType string) Item {
		t.Helper()
		it, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
			CreatorID:    creator.ID,
			Platform:     platform,
			SourceItemID: id,
			SourceURL:    "https://example.com/" + id,
			CanonicalURL: "https://example.com/" + id,
			Title:        "Item " + id,
			MediaType:    mediaType,
		})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}

	libA := mkPending(PlatformYouTube, "lib_a", MediaShort)
	libB := mkPending(PlatformTwitter, "lib_b", MediaVideo)
	if err := st.MarkItemApproved(ctx, libA.ID, "library/m/yt/short/a.mp4", "", 1080, 1920, 15, 5000, "video/mp4", "sha-a", "v4:1,2,3,4", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, libB.ID, "library/m/tw/video/b.mp4", "", 720, 1280, 15, 2500, "video/mp4", "sha-b", "v4:1,2,3,4", nil, false); err != nil {
		t.Fatal(err)
	}

	cleanYT := mkPending(PlatformYouTube, "clean_yt", MediaShort)
	cleanIG := mkPending(PlatformInstagram, "clean_ig", MediaImage)
	dupPending := mkPending(PlatformInstagram, "dup_ig", MediaShort)

	// Upsert library-vs-library pair in reverse ID order -> must canonicalize left < right.
	created, err := st.UpsertDuplicatePair(ctx, libB.ID, libA.ID, 0, 96, "96% video frame match", DupMatchDuplicate)
	if err != nil || !created {
		t.Fatalf("UpsertDuplicatePair lib-vs-lib: created=%v err=%v", created, err)
	}
	// Upsert similar pair involving dupPending.
	if created, err := st.UpsertDuplicatePair(ctx, libA.ID, dupPending.ID, 0, 82, "82% similar video", DupMatchSimilar); err != nil || !created {
		t.Fatalf("UpsertDuplicatePair similar: created=%v err=%v", created, err)
	}

	// QueueChunks and ExcludeDuplicates must exclude dupPending while keeping cleanYT and cleanIG.
	chunks, catChunks, err := st.QueueChunks(ctx, nil, 0, 0)
	if err != nil {
		t.Fatalf("QueueChunks: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 clean chunks, got %+v", chunks)
	}
	if len(catChunks) != 1 || catChunks[0].Count != 2 {
		t.Fatalf("expected 1 category chunk with count 2, got %+v", catChunks)
	}

	cleanItems, totalClean, err := st.ListItems(ctx, ItemFilter{
		Statuses:          []string{StatusPending},
		ExcludeDuplicates: true,
	})
	if err != nil || totalClean != 2 || len(cleanItems) != 2 {
		t.Fatalf("ExcludeDuplicates: total=%d len=%d err=%v (want 2: %d, %d)", totalClean, len(cleanItems), err, cleanYT.ID, cleanIG.ID)
	}

	counts, err := st.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.QueueClean != 2 || counts.OpenDuplicatePairs != 2 {
		t.Errorf("Counts = QueueClean:%d OpenDuplicatePairs:%d, want 2 and 2", counts.QueueClean, counts.OpenDuplicatePairs)
	}

	// Pair scope & kind counts.
	pc, err := st.DuplicatePairCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Total != 2 || pc.Duplicates != 1 || pc.Similar != 1 || pc.LibraryOnly != 1 || pc.Queue != 1 {
		t.Errorf("DuplicatePairCounts = %+v", pc)
	}

	// A rescan must honor Keep Both even when the decision is still committing.
	libPairs, _, err := st.ListDuplicatePairs(ctx, DuplicatePairFilter{Scope: "library"})
	if err != nil || len(libPairs) != 1 || libPairs[0].LeftItemID != libA.ID || libPairs[0].RightItemID != libB.ID {
		t.Fatalf("ListDuplicatePairs(library) = %+v err=%v", libPairs, err)
	}
	t.Run("concurrent rescan preserves Keep Both", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		id := libPairs[0].ID
		tx, err := st.write.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "UPDATE duplicate_pairs SET status = ? WHERE id = ?", DupStatusKeptBoth, id); err != nil {
			t.Fatal(err)
		}

		waitCount := st.write.Stats().WaitCount
		done := make(chan error, 1)
		go func() {
			_, err := st.UpsertDuplicatePair(ctx, libA.ID, libB.ID, 0, 99, "99% video match", DupMatchDuplicate)
			done <- err
		}()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for st.write.Stats().WaitCount == waitCount {
			select {
			case <-ctx.Done():
				t.Fatal("rescan did not wait for the writer")
			case <-ticker.C:
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		pair, err := st.GetDuplicatePair(ctx, id)
		if err != nil || pair.Status != DupStatusKeptBoth {
			t.Fatalf("pair status after rescan = %q, err = %v", pair.Status, err)
		}
	})

	// ClearOpenSimilarPairs clears the open similar pair cleanly.
	cleared, err := st.ClearOpenSimilarPairs(ctx, DuplicatePairFilter{})
	if err != nil || cleared != 1 {
		t.Fatalf("ClearOpenSimilarPairs = %d, %v (want 1)", cleared, err)
	}
}

func TestRejectedChunksAndFilteredListing(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	creator, err := st.CreateCreator(ctx, "PhotoCreator", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	igImg, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:      creator.ID,
		Platform:       PlatformInstagram,
		SourceItemID:   "IG1_1",
		SourceURL:      "https://www.instagram.com/p/IG1/",
		CanonicalURL:   "https://www.instagram.com/p/IG1/",
		Title:          "Manual IG photo",
		MediaType:      MediaImage,
		RemoteMediaURL: "https://cdn.example.com/ig1.jpg",
		Width:          1080,
		Height:         1350,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RejectItem(ctx, igImg.ID); err != nil {
		t.Fatal(err)
	}

	ytShort, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     PlatformYouTube,
		SourceItemID: "YT1",
		SourceURL:    "https://www.youtube.com/shorts/YT1",
		CanonicalURL: "https://www.youtube.com/shorts/YT1",
		Title:        "Manual YT short",
		MediaType:    MediaShort,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RejectItem(ctx, ytShort.ID); err != nil {
		t.Fatal(err)
	}

	// Automatic duplicate tombstone.
	if err := st.RecordRejectedSource(ctx, RejectedSource{
		Platform:     PlatformInstagram,
		SourceItemID: "IG_AUTO_1",
		SourceURL:    "https://www.instagram.com/p/IG_AUTO/",
		CanonicalURL: "https://www.instagram.com/p/IG_AUTO/",
		Title:        "[Exact duplicate] Duplicate photo",
		CreatorName:  creator.Name,
		MediaType:    MediaImage,
	}); err != nil {
		t.Fatal(err)
	}

	chunks, err := st.RejectedChunks(ctx, "", false)
	if err != nil {
		t.Fatalf("RejectedChunks: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks (youtube/short, instagram/image), got %+v", chunks)
	}
	if chunks[0].Platform != PlatformYouTube || chunks[0].Count != 1 || chunks[1].Platform != PlatformInstagram || chunks[1].Count != 2 {
		t.Fatalf("unexpected chunk counts: %+v", chunks)
	}

	// HideAutoDupes excludes the [Exact duplicate] tombstone.
	manualItems, totalManual, err := st.ListRejectedFiltered(ctx, RejectedFilter{
		Platform:      PlatformInstagram,
		MediaType:     MediaImage,
		HideAutoDupes: true,
	})
	if err != nil || totalManual != 1 || len(manualItems) != 1 {
		t.Fatalf("ListRejectedFiltered(manual): total=%d len=%d err=%v", totalManual, len(manualItems), err)
	}
	if manualItems[0].RemoteMediaURL != "https://cdn.example.com/ig1.jpg" || manualItems[0].Width != 1080 || manualItems[0].ItemID != igImg.ID {
		t.Errorf("joined item metadata missing on rejected source: %+v", manualItems[0])
	}

	loaded, err := st.GetRejectedSource(ctx, manualItems[0].ID)
	if err != nil || loaded.CreatorID != creator.ID || loaded.RemoteMediaURL != "https://cdn.example.com/ig1.jpg" {
		t.Fatalf("GetRejectedSource = %+v err=%v", loaded, err)
	}

	restoredID, err := st.PrepareRejectedForApproval(ctx, loaded, creator.ID, loaded.Title, "https://cdn.example.com/fresh.jpg")
	if err != nil || restoredID != igImg.ID {
		t.Fatalf("PrepareRejectedForApproval = %d, %v (want %d)", restoredID, err, igImg.ID)
	}
	restored, err := st.GetItem(ctx, igImg.ID)
	if err != nil || restored.Status != StatusPending || restored.RemoteMediaURL != "https://cdn.example.com/fresh.jpg" {
		t.Fatalf("restored item = %+v err=%v", restored, err)
	}
}

func TestSubscribeAndPaging(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	creator, err := st.CreateCreator(ctx, "Alice", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	category, err := st.CreateCategory(ctx, "Old", "")
	if err != nil {
		t.Fatal(err)
	}

	changes, unsubscribe := st.Subscribe()
	changed := func() bool {
		select {
		case <-changes:
			return true
		default:
			return false
		}
	}
	var ids []int64
	for _, name := range []string{"a", "b", "c"} {
		item, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
			CreatorID: creator.ID, Platform: PlatformGeneric, SourceItemID: name,
			SourceURL: "https://example.test/" + name, CanonicalURL: "https://example.test/" + name, MediaType: MediaImage,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, item.ID)
	}
	if !changed() || changed() {
		t.Error("three inserts should arrive as one change")
	}
	for _, step := range []struct {
		name   string
		change func() error
	}{
		{"download", func() error { return st.MarkItemDownloading(ctx, ids[0], nil, false) }},
		{"failure", func() error { return st.MarkItemFailed(ctx, ids[0], "gone") }},
		{"reject", func() error { _, err := st.RejectItem(ctx, ids[0]); return err }},
		{"address", func() error {
			return st.SetAddress(ctx, Item{Platform: PlatformGeneric, SourceItemID: "a"}, Item{SourceItemID: "a2"})
		}},
		{"unreject", func() error { return st.Unreject(ctx, 1) }},
		{"category", func() error { return st.UpdateCategory(ctx, category.ID, "New", "") }},
		{"categorizing", func() error { return st.CategorizeItems(ctx, ids, category.ID, true) }},
	} {
		if err := step.change(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !changed() {
			t.Errorf("%s was not announced", step.name)
		}
	}
	unsubscribe()
	if err := st.MarkItemFailed(ctx, ids[1], "gone"); err != nil {
		t.Fatal(err)
	}
	if changed() {
		t.Error("change arrived after unsubscribing")
	}

	page, _, err := st.ListItems(ctx, ItemFilter{Sort: "id", AfterID: ids[0], Limit: 1})
	if err != nil || len(page) != 1 || page[0].ID != ids[1] {
		t.Errorf("page after %d = %+v, %v", ids[0], page, err)
	}

	// Of those that failed, the one that was tried again waits longest.
	if err := errors.Join(st.MarkItemDownloading(ctx, ids[1], nil, false), st.MarkItemFailed(ctx, ids[1], "gone"), st.MarkItemFailed(ctx, ids[2], "gone")); err != nil {
		t.Fatal(err)
	}
	tried, _, err := st.ListItems(ctx, ItemFilter{Statuses: []string{StatusFailed}, Sort: "tried"})
	if err != nil || len(tried) != 2 || tried[0].ID != ids[2] {
		t.Errorf("failed items by their last try = %+v, %v", tried, err)
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sift.db")
	lock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock("file:" + path); !errors.Is(err, ErrInUse) {
		t.Errorf("second lock = %v, want ErrInUse", err)
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(link); !errors.Is(err, ErrInUse) {
		t.Errorf("lock through a link = %v, want ErrInUse", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if lock, err = Lock(path); err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	_ = lock.Close()
}

// The first start through a link creates the database it leads to, so both
// names have to share a lock before that.
func TestLockNewDatabaseThroughLinks(t *testing.T) {
	dir := t.TempDir()
	for name, target := range map[string]string{"far/data": "../real", "link.db": "far/data/../sift.db"} {
		if err := os.MkdirAll(filepath.Join(dir, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "far"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := Lock(filepath.Join(dir, "link.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if _, err := Lock(filepath.Join(dir, "sift.db")); !errors.Is(err, ErrInUse) {
		t.Errorf("lock of the file the link leads to = %v, want ErrInUse", err)
	}
	st, err := Open(t.Context(), filepath.Join(dir, "link.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := os.Stat(filepath.Join(dir, "sift.db")); err != nil {
		t.Errorf("the database is not where its lock is: %v", err)
	}
	if _, err := Lock(filepath.Join(dir, "link.db")); !errors.Is(err, ErrInUse) {
		t.Errorf("second lock through the link = %v, want ErrInUse", err)
	}
}

// Posts of a newly enabled type can lie behind known ones, where an incremental
// pull stops. A pull that was already running didn't look for them.
func TestUpdateSourceAsksForFullPull(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	creator, err := st.CreateCreator(ctx, "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	src, err := st.CreateSource(ctx, Source{
		CreatorID: creator.ID, Platform: PlatformTwitter, InputURL: "https://x.com/demo", IncludeImages: true, IncludeShorts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		change func(*Source)
		full   bool
	}{
		{"a new label", func(s *Source) { s.Label = "@demo" }, false},
		{"fewer types", func(s *Source) { s.IncludeShorts = false }, false},
		{"one more type", func(s *Source) { s.IncludeVideos = true }, true},
		{"another link", func(s *Source) { s.InputURL = "https://x.com/other" }, true},
	} {
		pulled := src
		finishPull := func() {
			t.Helper()
			if err := st.MarkSourcePulled(ctx, pulled, ""); err != nil {
				t.Fatal(err)
			}
		}
		check := func(when string) {
			t.Helper()
			got, err := st.GetSource(ctx, src.ID)
			if err != nil {
				t.Fatal(err)
			}
			if full := got.LastPulledAt == ""; full != c.full {
				t.Errorf("after %s %s, the next pull is a full one: %v, want %v", c.name, when, full, c.full)
			}
		}
		finishPull()
		c.change(&src)
		if err := st.UpdateSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		check("between pulls")
		finishPull()
		check("during a pull")
	}
}

// A page shows only so many items and jobs. What it is there for comes first,
// however many downloads wait.
func TestWaitingDownloadsComeLast(t *testing.T) {
	st := openTestStore(t)
	creator, err := st.CreateCreator(t.Context(), "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pending", "failed", "running", "queued1", "queued2"} {
		link := "https://x.com/demo/status/" + name
		item, _, err := st.InsertPendingItem(t.Context(), UpsertItemInput{
			CreatorID: creator.ID, Platform: PlatformTwitter, SourceItemID: name, SourceURL: link, CanonicalURL: link, Title: name, MediaType: MediaVideo,
		})
		if err != nil {
			t.Fatal(err)
		}
		if name == "failed" {
			err = st.MarkItemFailed(t.Context(), item.ID, "gone")
		} else if name != "pending" {
			err = st.MarkItemDownloading(t.Context(), item.ID, nil, false)
		}
		if err != nil {
			t.Fatal(err)
		}
		job, err := st.CreateJob(t.Context(), JobKindDownload, creator.ID, 0, item.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "running" {
			if err := st.StartJob(t.Context(), job, name); err != nil {
				t.Fatal(err)
			}
		}
	}

	items, _, err := st.ListItems(t.Context(), ItemFilter{Sort: "fetched", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.Title)
	}
	if want := []string{"failed", "pending", "queued2"}; !slices.Equal(got, want) {
		t.Errorf("the queue starts with %v, want %v", got, want)
	}

	jobs, err := st.ListJobs(t.Context(), 3)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, job := range jobs {
		got = append(got, job.Message)
	}
	if want := []string{"running", "queued2", "queued1"}; !slices.Equal(got, want) {
		t.Errorf("the jobs start with %v, want %v", got, want)
	}
}

// Older versions could save a file again with every pull. A pull that finds it
// takes one of the copies for it.
func TestSavedFile(t *testing.T) {
	st := openTestStore(t)
	ctx := t.Context()
	creator, err := st.CreateCreator(ctx, "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, link := range []string{"https://a.test/vid.mp4?t=1_1", "https://a.test/vid.mp4?t=2_1", "https://a.test/vid.mp4?t=3_1", "https://a.test/other.mp4?t=1_1", "post vid.mp4"} {
		item, created, err := st.InsertPendingItem(ctx, UpsertItemInput{CreatorID: creator.ID, Platform: PlatformGeneric, SourceItemID: link, SourceURL: link, CanonicalURL: link, MediaType: MediaVideo})
		if err != nil || !created {
			t.Fatal(created, err)
		}
		ids = append(ids, item.ID)
	}
	find := func(name, wantID string, wantItem int64) {
		t.Helper()
		if id, item, err := st.SavedFile(ctx, PlatformGeneric, name); err != nil || id != wantID || item != wantItem {
			t.Errorf("%s is %q (%d, %v), want %q (%d)", name, id, item, err, wantID, wantItem)
		}
	}
	find("vid.mp4", "https://a.test/vid.mp4?t=3_1", ids[2])
	if _, err := st.RejectItem(ctx, ids[2]); err != nil {
		t.Fatal(err)
	}
	find("vid.mp4", "https://a.test/vid.mp4?t=2_1", ids[1])
	if err := st.MarkItemApproved(ctx, ids[0], "library/vid.mp4", "", 1, 1, 1, 1, "video/mp4", "", "", nil, false); err != nil {
		t.Fatal(err)
	}
	find("vid.mp4", "https://a.test/vid.mp4?t=1_1", ids[0])
	find("gone.mp4", "", 0)

	// One that was rejected on arrival was never an item.
	if err := st.RecordRejectedSource(ctx, RejectedSource{Platform: PlatformGeneric, SourceItemID: "https://a.test/early.mp4_1", SourceURL: "https://a.test/early.mp4"}); err != nil {
		t.Fatal(err)
	}
	find("early.mp4", "https://a.test/early.mp4_1", 0)
}

// An item can get another address, rejected or not, but not while it is needed.
func TestSetAddress(t *testing.T) {
	st, ctx := openTestStore(t), t.Context()
	creator, err := st.CreateCreator(ctx, "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	const page = "https://a.test/clips"
	for i, id := range []string{"pending", "rejected", "downloading", "other"} {
		item, _, err := st.InsertPendingItem(ctx, UpsertItemInput{
			CreatorID: creator.ID, Platform: PlatformGeneric, SourceItemID: id, SourceURL: page, CanonicalURL: page, MediaType: MediaVideo, SharesAddress: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		switch id {
		case "rejected":
			_, err = st.RejectItem(ctx, item.ID)
		case "downloading":
			err = st.MarkItemDownloading(ctx, item.ID, nil, false)
		}
		if err != nil {
			t.Fatal(err)
		}
		if id == "other" {
			continue
		}
		want := Item{Platform: PlatformGeneric, SourceItemID: "a " + id, SourceURL: page + "?new", CanonicalURL: page + "#" + id, RemoteMediaURL: "ytdl:" + id}
		if err := st.SetAddress(ctx, item, want); err != nil {
			t.Fatal(err)
		}
		if id == "downloading" {
			want = Item{Platform: PlatformGeneric, SourceItemID: id, SourceURL: page, CanonicalURL: page}
		}
		// A rejected item is in two tables, which have to agree.
		saved, err := st.ItemsAt(ctx, page)
		if err != nil || len(saved) != i+1 || !slices.ContainsFunc(saved, func(got Item) bool { return reflect.DeepEqual(got, want) }) {
			t.Errorf("%s: %+v (%v), want %+v", id, saved, err, want)
		}
	}
}

// The sites whose items get another ID are listed in full once more.
func TestChangingIDs(t *testing.T) {
	st, ctx := openTestStore(t), t.Context()
	creator, err := st.CreateCreator(ctx, "Demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := migrationFS.ReadFile("migrations/008_changing_ids.sql")
	if err != nil {
		t.Fatal(err)
	}
	for address, full := range map[string]bool{
		"https://weibo.com/ann": true, "https://m.weibo.cn/profile/1": true, "https://www.fikfap.com/user/ann": true, "https://art.test/ann": false,
	} {
		src, err := st.CreateSource(ctx, Source{CreatorID: creator.ID, Platform: PlatformGeneric, InputURL: address, Label: address})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkSourcePulled(ctx, src, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := st.write.ExecContext(ctx, string(upgrade)); err != nil {
			t.Fatal(err)
		}
		if src, err = st.GetSource(ctx, src.ID); err != nil || (src.LastPulledAt == "") != full {
			t.Errorf("%s was pulled at %q (%v)", address, src.LastPulledAt, err)
		}
	}
}
