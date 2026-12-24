// Package config loads and validates runtime settings for sift.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Config holds validated runtime configuration for sift.
type Config struct {
	Addr               string
	DBPath             string
	MediaDir           string
	User               string
	Password           string
	Workers            int
	MaxVideoHeight     int
	YTDLPBin           string
	GalleryDLBin       string
	FFmpegBin          string
	FFprobeBin         string
	CookiesFile        string
	CookiesFromBrowser string
	LogLevel           slog.Level
}

// Load reads an optional .env file (missing files are ignored) and parses
// process environment variables with sensible defaults.
func Load(envFile string) (Config, error) {
	if envFile != "" {
		if err := godotenv.Load(envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf("load env %s: %w", envFile, err)
		}
	}

	cfg := Config{
		Addr:               envOr("ADDR", "127.0.0.1:8096"),
		DBPath:             envOr("DB_PATH", "data/sift.db"),
		MediaDir:           envOr("MEDIA_DIR", "data/media"),
		User:               strings.TrimSpace(os.Getenv("SIFT_USER")),
		Password:           os.Getenv("SIFT_PASSWORD"),
		Workers:            2,
		MaxVideoHeight:     1080,
		YTDLPBin:           envOr("YTDLP_BIN", "yt-dlp"),
		GalleryDLBin:       envOr("GALLERYDL_BIN", "gallery-dl"),
		FFmpegBin:          envOr("FFMPEG_BIN", "ffmpeg"),
		FFprobeBin:         envOr("FFPROBE_BIN", "ffprobe"),
		CookiesFile:        strings.TrimSpace(os.Getenv("COOKIES_FILE")),
		CookiesFromBrowser: envOr("COOKIES_FROM_BROWSER", "auto"),
		LogLevel:           slog.LevelInfo,
	}

	if v := strings.TrimSpace(os.Getenv("WORKERS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("parse WORKERS %q: %w", v, err)
		}
		cfg.Workers = n
	}
	if v := strings.TrimSpace(os.Getenv("MAX_VIDEO_HEIGHT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("parse MAX_VIDEO_HEIGHT %q: %w", v, err)
		}
		cfg.MaxVideoHeight = n
	}
	if v := strings.TrimSpace(os.Getenv("LOG_LEVEL")); v != "" {
		lvl, err := parseLogLevel(v)
		if err != nil {
			return Config{}, err
		}
		cfg.LogLevel = lvl
	}

	return cfg, nil
}

// Validate normalizes and validates configuration values.
func (c *Config) Validate() error {
	c.Addr = strings.TrimSpace(c.Addr)
	if c.Addr == "" {
		return errors.New("ADDR must not be empty")
	}

	c.DBPath = strings.TrimSpace(c.DBPath)
	if c.DBPath == "" {
		return errors.New("DB_PATH must not be empty")
	}

	c.MediaDir = strings.TrimSpace(c.MediaDir)
	if c.MediaDir == "" {
		return errors.New("MEDIA_DIR must not be empty")
	}
	absMedia, err := filepath.Abs(c.MediaDir)
	if err != nil {
		return fmt.Errorf("resolve MEDIA_DIR %q: %w", c.MediaDir, err)
	}
	c.MediaDir = absMedia

	if (c.User == "") != (c.Password == "") {
		return errors.New("SIFT_USER and SIFT_PASSWORD must both be set or both be empty")
	}
	if c.Workers < 1 || c.Workers > 16 {
		return fmt.Errorf("WORKERS must be between 1 and 16 (got %d)", c.Workers)
	}
	if c.MaxVideoHeight < 0 {
		return fmt.Errorf("MAX_VIDEO_HEIGHT must be >= 0 (got %d)", c.MaxVideoHeight)
	}
	return nil
}

// WebURL returns the address a browser on this machine opens the web UI at.
func (c Config) WebURL() string {
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return "http://" + c.Addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// IsLoopback reports whether the web UI can only be reached from this machine.
func (c Config) IsLoopback() bool {
	host, _, err := net.SplitHostPort(c.Addr)
	return err == nil && IsLoopbackHost(host)
}

// IsLoopbackHost reports whether host is a name or address that always means
// the machine itself.
func IsLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid LOG_LEVEL %q (expected debug, info, warn, or error)", raw)
	}
}
