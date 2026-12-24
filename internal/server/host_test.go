package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/grunclepug/sift/internal/config"
)

// A website that points its own name at this machine must not get through.
func TestLocalHostOnly(t *testing.T) {
	for _, c := range []struct {
		addr, password, host string
		answers              bool
	}{
		{"127.0.0.1:8096", "", "127.0.0.1:8096", true},
		{"127.0.0.1:8096", "", "localhost:8096", true},
		{"localhost:8096", "", "[::1]:8096", true},
		{"[::1]:8096", "", "LOCALHOST", true},
		{"127.0.0.1:8096", "", "evil.test:8096", false},
		{"127.0.0.1:8096", "", "127.0.0.1.evil.test:8096", false},
		{"127.0.0.1:8096", "", "", false},
		{"127.0.0.1:8096", "secret", "sift.test", true}, // through a proxy
		{"0.0.0.0:8096", "", "sift.test:8096", true},
		{":8096", "", "192.0.2.7:8096", true},
	} {
		cfg := config.Config{Addr: c.addr, Password: c.password}
		if c.password != "" {
			cfg.User = "demo"
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		New(nil, nil, cfg, "test", nil).ServeHTTP(rec, req)
		if (rec.Code != http.StatusForbidden) != c.answers {
			t.Errorf("sift on %s (password %q) answers %q with %d, want it to answer: %v", c.addr, c.password, c.host, rec.Code, c.answers)
		}
	}
}

func TestSafeReturnPath(t *testing.T) {
	for raw, want := range map[string]string{
		"/queue?q=a%2Fb#top": "/queue?q=a%2Fb#top",
		"/library?q=a\\b":    "/library?q=a\\b",
		"":                   "/fallback",
		"queue":              "/fallback",
		"https://evil.test/": "/fallback",
		"//evil.test":        "/fallback",
		"/\\evil.test":       "/fallback",
		"\\\\evil.test":      "/fallback",
		"/\t/evil.test":      "/fallback",
		"////evil.test":      "/fallback",
		"//?q=1":             "/fallback",
		"/./\\evil.test":     "/fallback", // redirects shorten the path
		"/x/../\\evil.test":  "/fallback",
		"/x#/../\\evil.test": "/fallback",
	} {
		if got := safeReturnPath(raw, "/fallback"); got != want {
			t.Errorf("safeReturnPath(%q) = %q, want %q", raw, got, want)
		}
	}
}
