package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

func setupTestServer(t *testing.T, user, pass string) (*Server, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	mediaDir := filepath.Join(tmp, "media")
	if err := media.EnsureLayout(mediaDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(tmp, "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Config{
		Addr:     ":8096", // httptest asks for example.com
		MediaDir: mediaDir,
		User:     user,
		Password: pass,
		Workers:  1,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := ingest.NewManager(st, cfg, logger)
	mgr.Start(ctx)
	t.Cleanup(mgr.Stop)

	return New(st, mgr, cfg, "0.1.0-test", logger), st, mediaDir
}

func TestWebUIRoutesAuthAndTriage(t *testing.T) {
	srv, st, mediaDir := setupTestServer(t, "chad", "secret123")
	ctx := context.Background()

	// /healthz stays unauthenticated; /queue requires Basic Auth.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/queue", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /queue = %d, want 401", rec.Code)
	}

	authedReq := func(method, target string, form url.Values) *http.Request {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, target, body)
		req.SetBasicAuth("chad", "secret123")
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req
	}

	// Cross-origin POST must be denied by CrossOriginProtection.
	csrfReq := authedReq(http.MethodPost, "/categories", url.Values{"name": {"Bad"}})
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, csrfReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST = %d, want 403", rec.Code)
	}

	// Embedded assets load cleanly.
	for _, asset := range []string{"/assets/app.css", "/assets/htmx.min.js", "/assets/app.js"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, authedReq(http.MethodGet, asset, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d)", asset, rec.Code, rec.Body.Len())
		}
	}

	// Create category & creator via HTTP forms.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authedReq(http.MethodPost, "/categories", url.Values{"name": {"Design"}, "color": {"#22c55e"}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /categories = %d", rec.Code)
	}
	cats, _ := st.ListCategories(ctx)
	if len(cats) != 1 {
		t.Fatalf("categories len = %d, want 1", len(cats))
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authedReq(http.MethodPost, "/creators", url.Values{"name": {"Studio One"}, "category_id": {fmt.Sprintf("%d", cats[0].ID)}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /creators = %d", rec.Code)
	}
	creators, _ := st.ListCreators(ctx)
	if len(creators) != 1 {
		t.Fatalf("creators len = %d, want 1", len(creators))
	}

	// Seed two staged images in MEDIA_DIR/staging and triage via HTMX.
	staged1 := "staging/studio-one/twitter/img1.jpg"
	staged2 := "staging/studio-one/twitter/img2.jpg"
	for _, rel := range []string{staged1, staged2} {
		abs, _ := media.ResolveContained(mediaDir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("0123456789abcde\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	it1, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creators[0].ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "img1",
		SourceURL:    "https://x.com/studio/status/1",
		CanonicalURL: "https://x.com/studio/status/1",
		Title:        "Keep Me",
		MediaType:    store.MediaImage,
		StagedPath:   staged1,
		ThumbPath:    staged1,
	})
	if err != nil {
		t.Fatal(err)
	}
	it2, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creators[0].ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "img2",
		SourceURL:    "https://x.com/studio/status/2",
		CanonicalURL: "https://x.com/studio/status/2",
		Title:        "Drop Me",
		MediaType:    store.MediaImage,
		StagedPath:   staged2,
		ThumbPath:    staged2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// HTMX Approve item 1 -> 200 OK empty swap, file moves to library and supports Range requests.
	approveReq := authedReq(http.MethodPost, fmt.Sprintf("/queue/%d/approve", it1.ID), url.Values{
		"categories_submitted": {"1"},
		"category_id":          {fmt.Sprintf("%d", cats[0].ID)},
	})
	approveReq.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, approveReq)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HTMX approve = %d body=%q", rec.Code, rec.Body.String())
	}

	rangeReq := authedReq(http.MethodGet, fmt.Sprintf("/media/%d/file", it1.ID), nil)
	rangeReq.Header.Set("Range", "bytes=0-7")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, rangeReq)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "01234567" {
		t.Fatalf("Range media request = %d body=%q", rec.Code, rec.Body.String())
	}

	// HTMX Reject item 2 -> 200 OK empty swap, recorded in /rejected.
	rejectReq := authedReq(http.MethodPost, fmt.Sprintf("/queue/%d/reject", it2.ID), nil)
	rejectReq.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, rejectReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX reject = %d", rec.Code)
	}

	// Create and update a source (including cookies_from_browser).
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authedReq(http.MethodPost, fmt.Sprintf("/creators/%d/sources", creators[0].ID), url.Values{
		"platform":       {"twitter"},
		"input_url":      {"@studio"},
		"include_videos": {"1"},
		"include_images": {"1"},
	}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /creators/{id}/sources = %d", rec.Code)
	}
	sources, err := st.ListSourcesByCreator(ctx, creators[0].ID)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources len=%d err=%v", len(sources), err)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, authedReq(http.MethodPost, fmt.Sprintf("/sources/%d/update", sources[0].ID), url.Values{
		"platform":             {"twitter"},
		"input_url":            {"@studio"},
		"include_videos":       {"1"},
		"include_images":       {"1"},
		"stage_videos":         {"1"},
		"enabled":              {"1"},
		"cookies_from_browser": {"zen"},
	}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /sources/{id}/update = %d", rec.Code)
	}
	updatedSrc, err := st.GetSource(ctx, sources[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedSrc.CookiesFromBrowser != "zen" || !updatedSrc.StageVideos {
		t.Errorf("updated source = %+v", updatedSrc)
	}

	// Smoke-render every major page.
	for _, page := range []string{"/queue", "/library", fmt.Sprintf("/library/%d", it1.ID), "/creators", "/categories", "/rejected", "/jobs", "/jobs/table"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, authedReq(http.MethodGet, page, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", page, rec.Code)
		}
	}
}

func TestDuplicateQueueRoutes(t *testing.T) {
	srv, st, mediaDir := setupTestServer(t, "", "")
	ctx := context.Background()

	creator, err := st.CreateCreator(ctx, "DupCreator", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	writeMedia := func(rel, body string) {
		abs, err := media.ResolveContained(mediaDir, rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("\x00"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeMedia("library/dupcreator/youtube/image/orig.jpg", "old-copy-bytes")
	writeMedia("staging/dupcreator/twitter/dup1.jpg", "better-copy-bytes")
	writeMedia("staging/dupcreator/twitter/dup2.jpg", "extra-dup-bytes")
	writeMedia("staging/dupcreator/twitter/unique.jpg", "unique-bytes")

	orig, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformYouTube,
		SourceItemID: "yt_orig",
		SourceURL:    "https://www.youtube.com/watch?v=yt_orig",
		CanonicalURL: "https://www.youtube.com/watch?v=yt_orig",
		Title:        "Original Copy",
		MediaType:    store.MediaImage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, orig.ID, "library/dupcreator/youtube/image/orig.jpg", "library/dupcreator/youtube/image/orig.jpg", 640, 360, 0, 14, "image/jpeg", "sha-old", "i:0000000000000001", nil, false); err != nil {
		t.Fatal(err)
	}

	dup1, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "tw_dup1",
		SourceURL:    "https://x.com/dupcreator/status/1",
		CanonicalURL: "https://x.com/dupcreator/status/1",
		Title:        "Higher Quality Crosspost",
		MediaType:    store.MediaImage,
		StagedPath:   "staging/dupcreator/twitter/dup1.jpg",
		ThumbPath:    "staging/dupcreator/twitter/dup1.jpg",
		DupOfItemID:  orig.ID,
		DupScore:     97,
		DupReason:    "97% visual image match",
	})
	if err != nil {
		t.Fatal(err)
	}
	dup2, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "tw_dup2",
		SourceURL:    "https://x.com/dupcreator/status/2",
		CanonicalURL: "https://x.com/dupcreator/status/2",
		Title:        "Redundant Copy",
		MediaType:    store.MediaImage,
		StagedPath:   "staging/dupcreator/twitter/dup2.jpg",
		ThumbPath:    "staging/dupcreator/twitter/dup2.jpg",
		DupOfItemID:  orig.ID,
		DupScore:     95,
		DupReason:    "95% visual image match",
	})
	if err != nil {
		t.Fatal(err)
	}
	unique, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "tw_unique",
		SourceURL:    "https://x.com/dupcreator/status/3",
		CanonicalURL: "https://x.com/dupcreator/status/3",
		Title:        "Brand New Post",
		MediaType:    store.MediaImage,
		StagedPath:   "staging/dupcreator/twitter/unique.jpg",
		ThumbPath:    "staging/dupcreator/twitter/unique.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}

	// GET /queue shows clean chunks and Review Deck, completely excluding flagged duplicates.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/queue", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /queue = %d", rec.Code)
	}
	qHTML := rec.Body.String()
	if !strings.Contains(qHTML, "Brand New Post") || !strings.Contains(qHTML, "X Images") || !strings.Contains(qHTML, `data-deck="queue"`) {
		t.Errorf("clean queue review page missing expected chunk or review deck content")
	}
	if strings.Contains(qHTML, "Higher Quality Crosspost") || strings.Contains(qHTML, "Redundant Copy") {
		t.Errorf("flagged duplicates must be excluded from main /queue chunks")
	}

	// Legacy GET /queue?status=duplicates redirects cleanly to /duplicates.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/queue?status=duplicates", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/duplicates" {
		t.Fatalf("GET /queue?status=duplicates = %d loc=%q, want 303 /duplicates", rec.Code, rec.Header().Get("Location"))
	}

	// GET /duplicates renders side-by-side comparison deck with prominent resolutions and Keep Left / Keep Both / Keep Right.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/duplicates", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /duplicates = %d", rec.Code)
	}
	dHTML := rec.Body.String()
	for _, want := range []string{"Higher Quality Crosspost", "Original Copy", "640 × 360", "Keep Left", "Keep Both", "Keep Right", "Scan Library"} {
		if !strings.Contains(dHTML, want) {
			t.Errorf("/duplicates missing %q", want)
		}
	}

	// Resolve first pair (orig vs dup1) via POST /duplicates/{id}/resolve with action=keep_right.
	pairs, _, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{})
	if err != nil || len(pairs) != 2 {
		t.Fatalf("expected 2 open duplicate pairs, got %d err=%v", len(pairs), err)
	}
	var pair1 store.DuplicatePair
	for _, p := range pairs {
		if p.RightItemID == dup1.ID {
			pair1 = p
		}
	}
	if pair1.ID == 0 {
		t.Fatalf("did not find pair for dup1 in %+v", pairs)
	}

	resReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/duplicates/%d/resolve", pair1.ID), strings.NewReader(url.Values{"action": {"keep_right"}, "seen": {pair1.State()}}.Encode()))
	resReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resReq.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, resReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /duplicates/{id}/resolve = %d body=%q", rec.Code, rec.Body.String())
	}
	// orig was also referenced by dup2's pair, so HX-Refresh should trigger cleanly!
	if rec.Header().Get("HX-Refresh") != "true" {
		t.Errorf("expected HX-Refresh=true when retiring item referenced by another open pair")
	}
	if _, err := st.GetItem(ctx, orig.ID); err != store.ErrNotFound {
		t.Errorf("orig item %d should be removed after keep_right, err=%v", orig.ID, err)
	}
	gotDup1, err := st.GetItem(ctx, dup1.ID)
	if err != nil || gotDup1.Status != store.StatusApproved {
		t.Fatalf("dup1 status = %q err=%v, want approved", gotDup1.Status, err)
	}

	// dup2's pair should have repointed cleanly onto dup1.
	remPairs, _, err := st.ListDuplicatePairs(ctx, store.DuplicatePairFilter{})
	if err != nil || len(remPairs) != 1 || remPairs[0].LeftItemID != dup1.ID || remPairs[0].RightItemID != dup2.ID {
		t.Fatalf("expected remaining pair (dup1=%d, dup2=%d), got %+v err=%v", dup1.ID, dup2.ID, remPairs, err)
	}

	// POST /duplicates/reject-incoming rejects dup2 (since dup1 is approved) and leaves unique pending.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/duplicates/reject-incoming?id=%d&id=%d", dup2.ID, unique.ID), nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /duplicates/reject-incoming = %d, want 303", rec.Code)
	}
	if _, err := st.GetItem(ctx, dup2.ID); err != store.ErrNotFound {
		t.Errorf("dup2 should be retired after reject-incoming, err=%v", err)
	}
	gotUnique, err := st.GetItem(ctx, unique.ID)
	if err != nil || gotUnique.Status != store.StatusPending {
		t.Errorf("unique item should remain pending, got status=%q err=%v", gotUnique.Status, err)
	}

	// POST /duplicates/scan with mode=similar queues a background scan job and redirects.
	scanReq := httptest.NewRequest(http.MethodPost, "/duplicates/scan", strings.NewReader("mode=similar"))
	scanReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, scanReq)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /duplicates/scan = %d, want 303", rec.Code)
	}

	// POST /duplicates/clear-similar redirects cleanly.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/duplicates/clear-similar", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /duplicates/clear-similar = %d, want 303", rec.Code)
	}

	// Pulled source renders Full Rescan button on /creators and accepts full=1 POST.
	src, err := st.CreateSource(ctx, store.Source{
		CreatorID:     creator.ID,
		Platform:      store.PlatformInstagram,
		Label:         "@dupcreator",
		InputURL:      "https://www.instagram.com/dupcreator/",
		IncludeImages: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkSourcePulled(ctx, src, ""); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/creators", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Full Rescan") {
		t.Fatalf("GET /creators missing Full Rescan button (code=%d)", rec.Code)
	}
	fullReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/pull", src.ID), strings.NewReader("full=1"))
	fullReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, fullReq)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "full+rescan") {
		t.Fatalf("POST /sources/{id}/pull?full=1 = %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestRejectedReviewPreviewAndApproveRoutes(t *testing.T) {
	srv, st, _ := setupTestServer(t, "", "")
	ctx := context.Background()

	// Minimal valid 1x1 PNG bytes served by a local test server.
	png1x1 := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde, 0x00, 0x00, 0x00,
		0x0c, 0x49, 0x44, 0x41, 0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d, 0xb0, 0x00, 0x00, 0x00,
		0x00, 0x49, 0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png1x1)
	}))
	defer cdn.Close()

	creator, err := st.CreateCreator(ctx, "DeniedCreator", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	it, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:      creator.ID,
		Platform:       store.PlatformInstagram,
		SourceItemID:   "IGDENY_1",
		SourceURL:      "https://www.instagram.com/p/IGDENY/",
		CanonicalURL:   "https://www.instagram.com/p/IGDENY/",
		Title:          "Denied IG Photo",
		MediaType:      store.MediaImage,
		RemoteMediaURL: cdn.URL + "/photo.png",
		Width:          1080,
		Height:         1350,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RejectItem(ctx, it.ID); err != nil {
		t.Fatal(err)
	}

	rejs, _, err := st.ListRejectedFiltered(ctx, store.RejectedFilter{Platform: store.PlatformInstagram, MediaType: store.MediaImage})
	if err != nil || len(rejs) != 1 {
		t.Fatalf("ListRejectedFiltered = %d err=%v", len(rejs), err)
	}
	rejID := rejs[0].ID

	// GET /rejected?platform=instagram&type=image renders the Review Deck with chunk pills.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rejected?platform=instagram&type=image", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rejected = %d", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{"Instagram Images", `data-deck="rejected"`, "Approve to Library (A)", fmt.Sprintf("/rejected/%d/preview", rejID)} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /rejected missing %q", want)
		}
	}

	// GET /rejected/{id}/preview streams PNG bytes on demand.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/rejected/%d/preview", rejID), nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || len(rec.Body.Bytes()) != len(png1x1) {
		t.Fatalf("GET /rejected/{id}/preview = %d ct=%q len=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	// POST /rejected/{id}/approve via HTMX restores item and returns empty 200 swap.
	appReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/rejected/%d/approve", rejID), nil)
	appReq.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, appReq)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("POST /rejected/{id}/approve = %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := st.GetRejectedSource(ctx, rejID); err != store.ErrNotFound {
		t.Errorf("rejected source should be removed after approve, err=%v", err)
	}
}
