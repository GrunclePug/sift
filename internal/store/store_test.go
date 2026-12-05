package store

import (
	"context"
	"path/filepath"
	"testing"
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
		1920, 1080, 125.5, 42000, "video/mp4", []int64{catVFX.ID, catTutorials.ID}, true); err != nil {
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
