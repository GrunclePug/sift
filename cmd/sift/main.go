package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/grunclepug/sift/internal/app"
	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/plugin"
)

// Version is set at release build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	var (
		envFile        string
		showVersion    bool
		addrFlag       string
		dbFlag         string
		mediaFlag      string
		cookiesBrowser string
	)
	flag.StringVar(&envFile, "env", ".env", "path to optional .env file")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.StringVar(&addrFlag, "addr", "", "override web UI listen address (e.g. 127.0.0.1:8096)")
	flag.StringVar(&dbFlag, "db", "", "override SQLite database path")
	flag.StringVar(&mediaFlag, "media-dir", "", "override media storage directory")
	flag.StringVar(&cookiesBrowser, "cookies-from-browser", "", "browser for cookies: auto, zen, firefox, chrome, or none")
	flag.Parse()

	if showVersion {
		fmt.Println(Version)
		return
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sift: config error: %v\n", err)
		os.Exit(1)
	}
	if addrFlag != "" {
		cfg.Addr = addrFlag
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
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = run(ctx, cfg, logger)
	stop()
	if err != nil {
		logger.Error("sift stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the library until ctx ends.
func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	if plugin.Hosted() {
		return plugin.Run(ctx, cfg, Version, logger)
	}

	lib, err := app.Open(ctx, cfg, Version, logger)
	if err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- lib.ServeWeb() }()

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err = <-served:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(err, lib.Close(shutdownCtx))
}
