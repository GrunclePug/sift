// Package app opens a library and runs what works on it: the pull and download
// workers and the web UI. Standalone sift and the viewer plugin share it.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/grunclepug/rig/flock"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/server"
	"github.com/grunclepug/sift/internal/store"
)

// App is an open library. This process is the only one using it.
type App struct {
	Store   *store.Store
	Manager *ingest.Manager

	logger *slog.Logger
	lock   *flock.Lock
	web    *http.Server
	stop   context.CancelFunc
}

// Open claims the library in cfg, opens it and starts its workers. It returns
// an error wrapping store.ErrInUse when another process has the library.
func Open(ctx context.Context, cfg config.Config, version string, logger *slog.Logger) (*App, error) {
	if err := media.EnsureLayout(cfg.MediaDir); err != nil {
		return nil, fmt.Errorf("prepare media directory %q: %w", cfg.MediaDir, err)
	}
	lock, err := store.Lock(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	if err := media.ClearTemp(cfg.MediaDir); err != nil {
		logger.Warn("clear temporary files", "err", err)
	}
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("open store %q: %w", cfg.DBPath, err)
	}
	if err := st.RecoverInterruptedJobs(ctx); err != nil {
		logger.Warn("recover interrupted jobs", "err", err)
	}

	ctx, stop := context.WithCancel(ctx)
	mgr := ingest.NewManager(st, cfg, logger)
	mgr.Start(ctx)
	if err := mgr.ResumeDownloads(ctx); err != nil {
		logger.Warn("resume downloads", "err", err)
	}
	mgr.EnqueueIndexLibraryIfNeeded(ctx)

	return &App{
		Store:   st,
		Manager: mgr,
		logger:  logger,
		lock:    lock,
		stop:    stop,
		web: &http.Server{
			Addr:              cfg.Addr,
			Handler:           server.New(st, mgr, cfg, version, logger),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		},
	}, nil
}

// ServeWeb serves the web UI until Close, then returns nil.
func (a *App) ServeWeb() error {
	a.logger.Info("web server listening", "addr", a.web.Addr)
	if err := a.web.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("web server: %w", err)
	}
	return nil
}

// Close cancels running jobs, gives web requests until ctx ends to finish, and
// releases the library.
func (a *App) Close(ctx context.Context) error {
	a.stop()
	if err := a.web.Shutdown(ctx); err != nil {
		a.logger.Warn("web server shutdown", "err", err)
		_ = a.web.Close()
	}
	a.Manager.Stop()
	return errors.Join(a.Store.Close(), a.lock.Close())
}
