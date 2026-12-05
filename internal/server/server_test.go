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
		Addr:           "127.0.0.1:8096",
		SpatialAddr:    "127.0.0.1:8766",
		SpatialSession: true,
		MediaDir:       mediaDir,
		User:           user,
		Password:       pass,
		Workers:        1,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := ingest.NewManager(st, cfg, logger, nil)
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
		if err := os.WriteFile(abs, []byte("0123456789abcdef"), 0o644); err != nil {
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
