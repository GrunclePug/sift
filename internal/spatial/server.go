package spatial

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

const (
	defaultLimit      = 10000
	heartbeatInterval = 15 * time.Second
)

type sessionState struct {
	id            string
	streamEpoch   uint64
	coordRevision uint64
	panelRev      uint64
	schemaHash    uint64
	controls      Controls
	offset        int
	limit         int
	notify        chan struct{}
}

// Server serves the Mixed-Media-Spatial-Renderer HTTP API.
type Server struct {
	store  *store.Store
	cfg    config.Config
	logger *slog.Logger
	mux    *http.ServeMux

	mu       sync.Mutex
	sessions map[string]*sessionState
}

// NewServer creates a Spatial Viewer HTTP handler backed by st.
func NewServer(st *store.Store, cfg config.Config, logger *slog.Logger) *Server {
	s := &Server{
		store:    st,
		cfg:      cfg,
		logger:   logger,
		mux:      http.NewServeMux(),
		sessions: make(map[string]*sessionState),
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /catalog/stream", s.handleCatalogStream)
	s.mux.HandleFunc("POST /projection", s.handleProjection)
	s.mux.HandleFunc("POST /viewport", s.handleViewport)
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// NotifyCatalogChanged wakes every connected Spatial Viewer session so newly
// approved or removed media appears automatically in 3D space.
func (s *Server) NotifyCatalogChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		sess.coordRevision++
		select {
		case sess.notify <- struct{}{}:
		default:
		}
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	resp := HealthResponse{Status: "ok"}
	if s.cfg.SpatialSession {
		resp.Capabilities = []string{
			CapSessionViewport,
			CapRootless,
			CapPointKeys,
			CapDeltaStream,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCatalogStream(w http.ResponseWriter, r *http.Request) {
	req, err := decodeProjectionRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Limit <= 0 {
		req.Limit = defaultLimit
	}

	useSession := s.cfg.SpatialSession && slices.Contains(req.ClientCapabilities, CapSessionViewport)
	if !useSession {
		s.serveFiniteStream(w, r, req)
		return
	}
	s.serveSessionStream(w, r, req)
}

func (s *Server) serveFiniteStream(w http.ResponseWriter, r *http.Request, req ProjectionRequest) {
	ctrl := ParseControls(DefaultControls(), req.ControlValues)
	snap, _, _, err := s.computeSnapshot(r.Context(), ctrl, req.Limit, req.Offset, false, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	roots := req.Roots
	if roots == nil {
		roots = []string{}
	}
	ev := SnapshotEvent{
		Kind:       "snapshot",
		Complete:   true,
		Roots:      roots,
		Panel:      snap.Panel,
		Projection: snap.Projection,
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	_ = writeNDJSON(w, ev)
}

func (s *Server) serveSessionStream(w http.ResponseWriter, r *http.Request, req ProjectionRequest) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported by response writer")
		return
	}

	sess, epoch, expired := s.openOrResumeSession(req)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	if expired {
		_ = writeNDJSON(w, SessionExpiredEvent{
			Kind:      "session_expired",
			SessionID: req.SessionID,
			Reason:    "session not found or expired",
		})
		flusher.Flush()
		return
	}

	sendCurrent := func() bool {
		s.mu.Lock()
		if sess.streamEpoch != epoch {
			s.mu.Unlock()
			return false
		}
		ctrl := sess.controls
		limit := sess.limit
		offset := sess.offset
		coordRev := sess.coordRevision
		prevRev := sess.panelRev
		prevHash := sess.schemaHash
		s.mu.Unlock()

		snap, newRev, newHash, err := s.computeSnapshot(r.Context(), ctrl, limit, offset, true, prevRev, prevHash)
		if err != nil {
			_ = writeNDJSON(w, ErrorEvent{Kind: "error", Message: err.Error()})
			flusher.Flush()
			return false
		}

		s.mu.Lock()
		if sess.streamEpoch != epoch {
			s.mu.Unlock()
			return false
		}
		sess.panelRev = newRev
		sess.schemaHash = newHash
		s.mu.Unlock()

		ev := SnapshotEvent{
			Kind:          "snapshot",
			Complete:      false,
			Roots:         []string{},
			SessionID:     sess.id,
			StreamEpoch:   epoch,
			CoordRevision: coordRev,
			Panel:         snap.Panel,
			Projection:    snap.Projection,
		}
		if err := writeNDJSON(w, ev); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !sendCurrent() {
		return
	}

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sess.notify:
			if !sendCurrent() {
				return
			}
		case <-ticker.C:
			s.mu.Lock()
			stale := sess.streamEpoch != epoch
			s.mu.Unlock()
			if stale {
				return
			}
			if err := writeNDJSON(w, HeartbeatEvent{Kind: "heartbeat"}); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleProjection(w http.ResponseWriter, r *http.Request) {
	req, err := decodeProjectionRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Limit <= 0 {
		req.Limit = defaultLimit
	}

	// Session mode control submission.
	if req.SessionID != "" {
		s.mu.Lock()
		sess, ok := s.sessions[req.SessionID]
		if !ok {
			s.mu.Unlock()
			writeJSONError(w, http.StatusConflict, "session expired")
			return
		}
		nextCtrl := ParseControls(sess.controls, req.ControlValues)
		if nextCtrl.Error != "" {
			prevRev := sess.panelRev
			prevHash := sess.schemaHash
			currCtrl := sess.controls
			currCtrl.Error = nextCtrl.Error
			limit, offset := sess.limit, sess.offset
			s.mu.Unlock()

			snap, _, _, cErr := s.computeSnapshot(r.Context(), currCtrl, limit, offset, true, prevRev, prevHash)
			if cErr != nil {
				writeJSONError(w, http.StatusInternalServerError, cErr.Error())
				return
			}
			writeJSON(w, http.StatusOK, snap)
			return
		}

		sess.controls = nextCtrl
		if req.Limit > 0 {
			sess.limit = req.Limit
		}
		sess.offset = max(0, req.Offset)
		sess.coordRevision++
		prevRev := sess.panelRev
		prevHash := sess.schemaHash
		limit, offset := sess.limit, sess.offset
		select {
		case sess.notify <- struct{}{}:
		default:
		}
		s.mu.Unlock()

		snap, _, _, cErr := s.computeSnapshot(r.Context(), nextCtrl, limit, offset, true, prevRev, prevHash)
		if cErr != nil {
			writeJSONError(w, http.StatusInternalServerError, cErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, snap)
		return
	}

	// Finite mode projection request.
	ctrl := ParseControls(DefaultControls(), req.ControlValues)
	snap, _, _, err := s.computeSnapshot(r.Context(), ctrl, req.Limit, req.Offset, false, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleViewport(w http.ResponseWriter, r *http.Request) {
	var req ViewportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid viewport request: %v", err))
		return
	}
	s.mu.Lock()
	sess, ok := s.sessions[req.SessionID]
	s.mu.Unlock()
	if !ok {
		writeJSONError(w, http.StatusConflict, "unknown or expired session")
		return
	}
	_ = sess
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) openOrResumeSession(req ProjectionRequest) (*sessionState, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if req.SessionID != "" {
		sess, ok := s.sessions[req.SessionID]
		if !ok {
			return nil, 0, true
		}
		sess.streamEpoch++
		if len(req.ControlValues) > 0 {
			next := ParseControls(sess.controls, req.ControlValues)
			if next.Error == "" {
				sess.controls = next
			}
		}
		if req.Limit > 0 {
			sess.limit = req.Limit
		}
		sess.offset = max(0, req.Offset)
		// Wake any superseded stream goroutine so it exits cleanly.
		select {
		case sess.notify <- struct{}{}:
		default:
		}
		return sess, sess.streamEpoch, false
	}

	id := newSessionID()
	ctrl := ParseControls(DefaultControls(), req.ControlValues)
	if ctrl.Error != "" {
		ctrl = DefaultControls()
	}
	sess := &sessionState{
		id:            id,
		streamEpoch:   1,
		coordRevision: 1,
		controls:      ctrl,
		limit:         req.Limit,
		offset:        max(0, req.Offset),
		notify:        make(chan struct{}, 1),
	}
	s.sessions[id] = sess
	return sess, sess.streamEpoch, false
}

func (s *Server) computeSnapshot(ctx context.Context, ctrl Controls, limit, offset int, withKeys bool, prevRev, prevHash uint64) (CatalogSnapshot, uint64, uint64, error) {
	creators, err := s.store.ListCreators(ctx)
	if err != nil {
		return CatalogSnapshot{}, 0, 0, fmt.Errorf("load creators: %w", err)
	}
	categories, err := s.store.ListCategories(ctx)
	if err != nil {
		return CatalogSnapshot{}, 0, 0, fmt.Errorf("load categories: %w", err)
	}
	items, total, err := s.store.ListItems(ctx, ctrl.BuildFilter(limit, offset))
	if err != nil {
		return CatalogSnapshot{}, 0, 0, fmt.Errorf("load approved items: %w", err)
	}
	snap, rev, hash := BuildSnapshot(
		items, total, offset, limit,
		creators, categories,
		ctrl,
		s.cfg.MediaDir, s.cfg.SpatialPathPrefix,
		withKeys, prevRev, prevHash,
	)
	return snap, rev, hash, nil
}

func decodeProjectionRequest(r *http.Request) (ProjectionRequest, error) {
	var req ProjectionRequest
	if r.Body == nil {
		return req, nil
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return req, nil
		}
		return ProjectionRequest{}, fmt.Errorf("invalid request body: %w", err)
	}
	return req, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeNDJSON(w http.ResponseWriter, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func newSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "sift-" + hex.EncodeToString(b[:])
}
