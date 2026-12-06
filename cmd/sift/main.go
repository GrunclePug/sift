package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/server"
	"github.com/grunclepug/sift/internal/spatial"
	"github.com/grunclepug/sift/internal/store"
)

// Version is set at release build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	os.Exit(run())
}

// run returns the process status after deferred cleanup has finished.
func run() int {
	var (
		envFile        string
		showVersion    bool
		addrFlag       string
		spatialFlag    string
		dbFlag         string
		mediaFlag      string
		cookiesBrowser string
	)
	flag.StringVar(&envFile, "env", ".env", "path to optional .env file")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.StringVar(&addrFlag, "addr", "", "override web UI listen address (e.g. 127.0.0.1:8096)")
	flag.StringVar(&spatialFlag, "spatial-addr", "", "override Spatial Viewer API listen address (or \"off\")")
	flag.StringVar(&dbFlag, "db", "", "override SQLite database path")
	flag.StringVar(&mediaFlag, "media-dir", "", "override media storage directory")
	flag.StringVar(&cookiesBrowser, "cookies-from-browser", "", "browser for cookies: auto, zen, firefox, chrome, or none")
	flag.Parse()

	if showVersion {
		fmt.Println(Version)
		return 0
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sift: config error: %v\n", err)
		return 1
	}
	if addrFlag != "" {
		cfg.Addr = addrFlag
	}
	if spatialFlag != "" {
		cfg.SpatialAddr = spatialFlag
	}
	if dbFlag != "" {
		cfg.DBPath = dbFlag
	}
	if mediaFlag != "" {
		cfg.MediaDir = mediaFlag
	}
	if cookiesBrowser != "" {
		cfg.CookiesFromBrowser = cookiesBrowser
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "sift: invalid config: %v\n", err)
		return 1
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := media.EnsureLayout(cfg.MediaDir); err != nil {
		logger.Error("prepare media directory", "dir", cfg.MediaDir, "err", err)
		return 1
	}

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("open store", "db", cfg.DBPath, "err", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	if err := st.RecoverInterruptedJobs(ctx); err != nil {
		logger.Warn("recover interrupted jobs", "err", err)
	}

	var spatialSrv *spatial.Server
	var onCatalogChange func()
	if cfg.SpatialAddr != "" {
		spatialSrv = spatial.NewServer(st, cfg, logger)
		onCatalogChange = spatialSrv.NotifyCatalogChanged
	}

	mgr := ingest.NewManager(st, cfg, logger, onCatalogChange)
	mgr.Start(ctx)
	mgr.EnqueueIndexLibraryIfNeeded(ctx)

	webSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(st, mgr, cfg, Version, logger),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	var spatialHTTP *http.Server
	if spatialSrv != nil {
		spatialHTTP = &http.Server{
			Addr:              cfg.SpatialAddr,
			Handler:           spatialSrv,
			ReadHeaderTimeout: 10 * time.Second,
			// WriteTimeout intentionally omitted so long-lived NDJSON /catalog/stream sessions stay open.
		}
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup

	wg.Go(func() {
		logger.Info("web server listening", "addr", cfg.Addr, "version", Version)
		if err := webSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("web server: %w", err)
		}
	})

	if spatialHTTP != nil {
		wg.Go(func() {
			logger.Info("spatial viewer api listening", "addr", cfg.SpatialAddr, "session_mode", cfg.SpatialSession)
			if err := spatialHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("spatial server: %w", err)
			}
		})
	}

	var exitCode int
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-errCh:
		logger.Error("server error", "err", err)
		exitCode = 1
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := webSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("web server shutdown", "err", err)
	}
	if spatialHTTP != nil {
		if err := spatialHTTP.Shutdown(shutdownCtx); err != nil {
			logger.Warn("spatial server shutdown", "err", err)
		}
	}
	mgr.Stop()
	wg.Wait()
	// Also report any listener failure that arrived during signal-driven shutdown.
	close(errCh)
	for err := range errCh {
		logger.Error("server error", "err", err)
		exitCode = 1
	}
	return exitCode
}
