package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndValidate(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "ADDR=127.0.0.1:9090\nWORKERS=4\nMAX_VIDEO_HEIGHT=720\nLOG_LEVEL=debug\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Process env takes precedence over .env.
	t.Setenv("ADDR", "127.0.0.1:9191")
	t.Setenv("MEDIA_DIR", filepath.Join(dir, "media"))

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9191" {
		t.Errorf("Addr = %q, want 127.0.0.1:9191", cfg.Addr)
	}
	if cfg.Workers != 4 {
		t.Errorf("Workers = %d, want 4", cfg.Workers)
	}
	if cfg.MaxVideoHeight != 720 {
		t.Errorf("MaxVideoHeight = %d, want 720", cfg.MaxVideoHeight)
	}
	if !filepath.IsAbs(cfg.MediaDir) {
		t.Errorf("MediaDir %q should be absolute", cfg.MediaDir)
	}
}

func TestValidateErrors(t *testing.T) {
	base := func() Config {
		return Config{
			Addr:           "127.0.0.1:8096",
			DBPath:         "data/sift.db",
			MediaDir:       t.TempDir(),
			Workers:        2,
			MaxVideoHeight: 1080,
		}
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		wantOK bool
	}{
		{"valid default", func(c *Config) {}, true},
		{"partial basic auth", func(c *Config) { c.User = "admin" }, false},
		{"zero workers", func(c *Config) { c.Workers = 0 }, false},
		{"negative height", func(c *Config) { c.MaxVideoHeight = -1 }, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mutate(&c)
			err := c.Validate()
			if tc.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected error, got nil")
			}
		})
	}
}

func TestWebURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:8096": "http://127.0.0.1:8096",
		":8096":          "http://127.0.0.1:8096",
		"0.0.0.0:80":     "http://127.0.0.1:80",
		"[::]:8096":      "http://127.0.0.1:8096",
		"sift.test:8096": "http://sift.test:8096",
	} {
		if got := (Config{Addr: addr}).WebURL(); got != want {
			t.Errorf("WebURL for %q = %q, want %q", addr, got, want)
		}
	}
}
