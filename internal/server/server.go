// Package server serves the sift web UI, HTMX endpoints, and local media files.
package server

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/grunclepug/sift/assets"
	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

// Server wires HTTP routes for the sift web UI and media delivery.
type Server struct {
	store   *store.Store
	manager *ingest.Manager
	cfg     config.Config
	version string
	logger  *slog.Logger
	handler http.Handler
}

// New constructs the web UI http.Handler with security headers, CSRF
// protection, and optional HTTP Basic Auth.
func New(st *store.Store, mgr *ingest.Manager, cfg config.Config, version string, logger *slog.Logger) *Server {
	s := &Server{
		store:   st,
		manager: mgr,
		cfg:     cfg,
		version: version,
		logger:  logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(assets.FS)))

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/queue", http.StatusSeeOther)
	})

	// Queue & triage
	mux.HandleFunc("GET /queue", s.handleQueue)
	mux.HandleFunc("POST /queue/{id}/approve", s.handleApproveItem)
	mux.HandleFunc("POST /queue/{id}/replace", s.handleReplaceItem)
	mux.HandleFunc("POST /queue/{id}/reject", s.handleRejectItem)
	mux.HandleFunc("POST /queue/approve-all", s.handleApproveAll)
	mux.HandleFunc("POST /queue/reject-duplicates", s.handleRejectDuplicates)

	// Unified duplicate & similarity review
	mux.HandleFunc("GET /duplicates", s.handleDuplicates)
	mux.HandleFunc("POST /duplicates/{id}/resolve", s.handleResolveDuplicate)
	mux.HandleFunc("POST /duplicates/scan", s.handleScanDuplicates)
	mux.HandleFunc("POST /duplicates/clear-similar", s.handleClearSimilar)
	mux.HandleFunc("POST /duplicates/reject-incoming", s.handleRejectDuplicates)

	// Approved library
	mux.HandleFunc("GET /library", s.handleLibrary)
	mux.HandleFunc("GET /library/{id}", s.handleItemDetail)
	mux.HandleFunc("POST /library/{id}/categories", s.handleItemCategories)
	mux.HandleFunc("POST /library/{id}/delete", s.handleDeleteItem)

	// Creators & sources
	mux.HandleFunc("GET /creators", s.handleCreators)
	mux.HandleFunc("POST /creators", s.handleCreateCreator)
	mux.HandleFunc("POST /creators/{id}/delete", s.handleDeleteCreator)
	mux.HandleFunc("POST /creators/{id}/pull", s.handlePullCreator)
	mux.HandleFunc("POST /creators/{id}/sources", s.handleCreateSource)
	mux.HandleFunc("POST /sources/{id}/update", s.handleUpdateSource)
	mux.HandleFunc("POST /sources/{id}/pull", s.handlePullSource)
	mux.HandleFunc("POST /sources/{id}/delete", s.handleDeleteSource)
	mux.HandleFunc("POST /pull-all", s.handlePullAll)
	mux.HandleFunc("POST /pull-url", s.handlePullURL)

	// Categories, rejected ledger, jobs
	mux.HandleFunc("GET /categories", s.handleCategories)
	mux.HandleFunc("POST /categories", s.handleCreateCategory)
	mux.HandleFunc("POST /categories/{id}/delete", s.handleDeleteCategory)
	mux.HandleFunc("GET /rejected", s.handleRejected)
	mux.HandleFunc("GET /rejected/{id}/preview", s.handleRejectedPreview)
	mux.HandleFunc("POST /rejected/{id}/approve", s.handleApproveRejected)
	mux.HandleFunc("POST /rejected/{id}/restore", s.handleRestoreRejected)
	mux.HandleFunc("GET /jobs", s.handleJobs)
	mux.HandleFunc("GET /jobs/table", s.handleJobsTable)
	mux.HandleFunc("POST /jobs/index", s.handleIndexLibrary)

	// Media serving (range-capable via http.ServeFile)
	mux.HandleFunc("GET /media/{id}/file", s.handleMediaFile)
	mux.HandleFunc("GET /media/{id}/thumb", s.handleMediaThumb)

	csrf := http.NewCrossOriginProtection()
	var h http.Handler = mux
	h = finishActionsMiddleware(h)
	h = csrf.Handler(h)
	if cfg.User != "" && cfg.Password != "" {
		h = s.basicAuthMiddleware(h)
	} else if cfg.IsLoopback() {
		h = localHostMiddleware(h)
	}
	h = securityHeadersMiddleware(h)
	s.handler = h
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) basicAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		uMatch := subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.User)) == 1
		pMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.Password)) == 1
		if !ok || !uMatch || !pMatch {
			w.Header().Set("WWW-Authenticate", `Basic realm="sift"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localHostMiddleware refuses requests for another name than this machine's own.
// A website could otherwise point its name at this machine, and the browser
// would let its pages use sift as if they were sift's.
func localHostMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !config.IsLoopbackHost((&url.URL{Host: r.Host}).Hostname()) {
			http.Error(w, "sift only answers to localhost here. To open it under another name, set SIFT_USER and SIFT_PASSWORD.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// finishActionsMiddleware lets an action finish after its page was closed or
// loaded again, once its form has arrived.
func finishActionsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				http.Error(w, "the form is incomplete", http.StatusBadRequest)
				return
			}
			r = r.WithContext(context.WithoutCancel(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "script-src 'self'; object-src 'none'; base-uri 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		next.ServeHTTP(w, r)
	})
}
