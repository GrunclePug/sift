package spatial

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

func setupSpatialTest(t *testing.T, sessionMode bool, pathPrefix string) (*Server, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	mediaDir := filepath.Join(tmp, "media")
	st, err := store.Open(ctx, filepath.Join(tmp, "sift.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cat, err := st.CreateCategory(ctx, "Art", "#2f7cf6")
	if err != nil {
		t.Fatal(err)
	}
	creator, err := st.CreateCreator(ctx, "Alice", "", []int64{cat.ID})
	if err != nil {
		t.Fatal(err)
	}
	it1, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformYouTube,
		SourceItemID: "sh1",
		SourceURL:    "https://www.youtube.com/shorts/sh1",
		CanonicalURL: "https://www.youtube.com/shorts/sh1",
		Title:        "Quick Short",
		MediaType:    store.MediaShort,
		PublishedAt:  "2026-11-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, it1.ID, "library/alice/youtube/short/2026-11-01_sh1.mp4", "", 1080, 1920, 15.0, 1024, "video/mp4", "", "", nil, false); err != nil {
		t.Fatal(err)
	}

	it2, _, err := st.InsertPendingItem(ctx, store.UpsertItemInput{
		CreatorID:    creator.ID,
		Platform:     store.PlatformTwitter,
		SourceItemID: "im1",
		SourceURL:    "https://x.com/alice/status/1",
		CanonicalURL: "https://x.com/alice/status/1",
		Title:        "Concept Sketch",
		MediaType:    store.MediaImage,
		PublishedAt:  "2026-11-02T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkItemApproved(ctx, it2.ID, "library/alice/twitter/image/2026-11-02_im1.png", "", 800, 600, 0, 512, "image/png", "", "", nil, false); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		MediaDir:          mediaDir,
		SpatialSession:    sessionMode,
		SpatialPathPrefix: pathPrefix,
	}
	srv := NewServer(st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return srv, st, mediaDir
}

func TestSpatialFiniteModeAndLayouts(t *testing.T) {
	srv, _, _ := setupSpatialTest(t, false, "/mnt/share/sift")

	// GET /health in finite mode must omit capabilities.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d", rec.Code)
	}
	var h HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h.Status != "ok" || len(h.Capabilities) != 0 {
		t.Fatalf("unexpected health response: %+v", h)
	}

	// POST /catalog/stream returns one complete snapshot NDJSON line.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/catalog/stream", strings.NewReader(`{"roots":["/mnt/share/sift"],"limit":100}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /catalog/stream = %d (%s)", rec.Code, rec.Body.String())
	}
	var ev SnapshotEvent
	if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &ev); err != nil {
		t.Fatalf("decode snapshot event: %v", err)
	}
	if ev.Kind != "snapshot" || !ev.Complete || len(ev.Projection.Points) != 2 {
		t.Fatalf("unexpected snapshot event: kind=%q complete=%v points=%d", ev.Kind, ev.Complete, len(ev.Projection.Points))
	}

	// Verify Short maps to wire media_type="video" and SPATIAL_PATH_PREFIX is applied.
	foundVideo := false
	for _, pt := range ev.Projection.Points {
		if !strings.HasPrefix(pt.Path, "/mnt/share/sift/library/alice/") {
			t.Errorf("unexpected mapped path %q", pt.Path)
		}
		if strings.Contains(pt.Path, "sh1.mp4") {
			foundVideo = true
			if pt.MediaType != "video" {
				t.Errorf("short wire media_type = %q, want video", pt.MediaType)
			}
		}
	}
	if !foundVideo {
		t.Errorf("expected short video point in projection")
	}

	// Verify all layouts and filter controls via POST /projection.
	for _, layout := range []string{"folders", "timeline", "grid", "sphere"} {
		body := `{"control_values":{"layout":"` + layout + `","media_type":"short","spacing":2.0}}`
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/projection", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /projection (%s) = %d", layout, rec.Code)
		}
		var snap CatalogSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatalf("decode projection (%s): %v", layout, err)
		}
		if snap.Projection.Total != 1 || len(snap.Projection.Points) != 1 {
			t.Errorf("layout %s with media_type=short: got %d points, want 1", layout, len(snap.Projection.Points))
		}
		if snap.Panel.Revision != 1 {
			t.Errorf("layout %s panel revision = %d, want 1", layout, snap.Panel.Revision)
		}
	}

	// Invalid control value returns panel.error without failing HTTP 200.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/projection", strings.NewReader(`{"control_values":{"layout":"nonexistent"}}`)))
	var errSnap CatalogSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &errSnap); err != nil {
		t.Fatal(err)
	}
	if errSnap.Panel.Error == nil || *errSnap.Panel.Error == "" {
		t.Errorf("expected panel.error for invalid layout")
	}
}

func TestSpatialSessionLifecycle(t *testing.T) {
	srv, _, _ := setupSpatialTest(t, true, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// GET /health advertises session_viewport + rootless.
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var h HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(h.Capabilities) < 4 {
		t.Fatalf("expected session capabilities, got %+v", h.Capabilities)
	}

	// Open a rootless session stream.
	streamCtx := t.Context()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, ts.URL+"/catalog/stream",
		strings.NewReader(`{"roots":[],"client_capabilities":["session_viewport","rootless","point_keys","delta_stream"]}`))
	if err != nil {
		t.Fatal(err)
	}
	streamResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamResp.Body.Close() }()

	scanner := bufio.NewScanner(streamResp.Body)
	if !scanner.Scan() {
		t.Fatalf("failed to read initial session snapshot: %v", scanner.Err())
	}
	var initial SnapshotEvent
	if err := json.Unmarshal(scanner.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Complete || initial.SessionID == "" || initial.StreamEpoch != 1 || initial.CoordRevision != 1 {
		t.Fatalf("unexpected initial session snapshot: %+v", initial)
	}
	if len(initial.Projection.Points) != 2 || initial.Projection.Points[0].PointKey == "" {
		t.Fatalf("expected 2 keyed points, got %+v", initial.Projection.Points)
	}

	// POST /viewport accepts valid session with 204 and rejects unknown session with 409.
	vpBody, _ := json.Marshal(ViewportRequest{
		SessionID:     initial.SessionID,
		StreamEpoch:   initial.StreamEpoch,
		CoordRevision: initial.CoordRevision,
	})
	vpResp, err := http.Post(ts.URL+"/viewport", "application/json", bytes.NewReader(vpBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = vpResp.Body.Close()
	if vpResp.StatusCode != http.StatusNoContent {
		t.Errorf("POST /viewport valid = %d, want 204", vpResp.StatusCode)
	}

	badVP, err := http.Post(ts.URL+"/viewport", "application/json", strings.NewReader(`{"session_id":"missing"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = badVP.Body.Close()
	if badVP.StatusCode != http.StatusConflict {
		t.Errorf("POST /viewport unknown = %d, want 409", badVP.StatusCode)
	}

	// Submitting a control change via POST /projection pushes a new snapshot with incremented coord_revision.
	projBody := `{"session_id":"` + initial.SessionID + `","stream_epoch":1,"control_values":{"layout":"grid","media_type":"image"}}`
	projResp, err := http.Post(ts.URL+"/projection", "application/json", strings.NewReader(projBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = projResp.Body.Close()
	if projResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /projection session = %d", projResp.StatusCode)
	}

	if !scanner.Scan() {
		t.Fatalf("expected updated snapshot after control submit: %v", scanner.Err())
	}
	var updated SnapshotEvent
	if err := json.Unmarshal(scanner.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.CoordRevision <= initial.CoordRevision {
		t.Errorf("coord_revision did not advance: %d -> %d", initial.CoordRevision, updated.CoordRevision)
	}
	if len(updated.Projection.Points) != 1 {
		t.Errorf("filtered session snapshot points = %d, want 1", len(updated.Projection.Points))
	}
}
