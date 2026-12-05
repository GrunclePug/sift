package ingest

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

// CookieResolution describes the effective cookies source for an extractor run.
type CookieResolution struct {
	File       string // Netscape cookies.txt path
	GalleryArg string // --cookies-from-browser argument for gallery-dl
	YTDLPArg   string // --cookies-from-browser argument for yt-dlp
	Display    string // human-readable summary for the UI
}

// Args returns the CLI cookie flags for yt-dlp (isYTDLP=true) or gallery-dl (isYTDLP=false).
func (r CookieResolution) Args(isYTDLP bool) []string {
	if r.File != "" {
		return []string{"--cookies", r.File}
	}
	arg := r.GalleryArg
	if isYTDLP {
		arg = r.YTDLPArg
	}
	if arg != "" {
		return []string{"--cookies-from-browser", arg}
	}
	return nil
}

// Active reports whether any cookie file or browser profile will be passed.
func (r CookieResolution) Active() bool {
	return r.File != "" || r.GalleryArg != "" || r.YTDLPArg != ""
}

// ResolveCookies computes the effective cookies configuration for a source,
// honoring per-source overrides, global config, and "auto" Zen/Firefox detection.
func ResolveCookies(cfg config.Config, src store.Source) CookieResolution {
	if f := strings.TrimSpace(src.CookiesFile); f != "" {
		return CookieResolution{File: f, Display: "file: " + f}
	}
	if b := strings.TrimSpace(src.CookiesFromBrowser); b != "" {
		return resolveBrowserSpec(b)
	}
	if f := strings.TrimSpace(cfg.CookiesFile); f != "" {
		return CookieResolution{File: f, Display: "file: " + f}
	}
	spec := strings.TrimSpace(cfg.CookiesFromBrowser)
	if spec == "" {
		spec = "auto"
	}
	return resolveBrowserSpec(spec)
}

// DescribeGlobalCookies returns a UI-friendly description of the active default cookie source.
func DescribeGlobalCookies(cfg config.Config) string {
	res := ResolveCookies(cfg, store.Source{})
	if !res.Active() {
		return "none"
	}
	return res.Display
}

func resolveBrowserSpec(spec string) CookieResolution {
	s := strings.TrimSpace(spec)
	lower := strings.ToLower(s)
	if s == "" || lower == "none" || lower == "off" || lower == "false" {
		return CookieResolution{}
	}

	if lower == "auto" {
		if dir := defaultZenProfileDir(); dir != "" {
			return CookieResolution{
				GalleryArg: "zen:" + dir,
				YTDLPArg:   "firefox:" + dir,
				Display:    "zen (" + filepath.Base(dir) + ")",
			}
		}
		if dir := defaultFirefoxProfileDir(); dir != "" {
			return CookieResolution{
				GalleryArg: "firefox:" + dir,
				YTDLPArg:   "firefox:" + dir,
				Display:    "firefox (" + filepath.Base(dir) + ")",
			}
		}
		return CookieResolution{}
	}

	if lower == "zen" || strings.HasPrefix(lower, "zen:") {
		profilePart := ""
		if idx := strings.IndexByte(s, ':'); idx >= 0 {
			profilePart = strings.TrimSpace(s[idx+1:])
		}
		if dir := resolveZenProfile(profilePart); dir != "" {
			return CookieResolution{
				GalleryArg: "zen:" + dir,
				YTDLPArg:   "firefox:" + dir,
				Display:    "zen (" + filepath.Base(dir) + ")",
			}
		}
		return CookieResolution{
			GalleryArg: s,
			YTDLPArg:   s,
			Display:    s,
		}
	}

	return CookieResolution{
		GalleryArg: s,
		YTDLPArg:   s,
		Display:    s,
	}
}

func resolveZenProfile(profilePart string) string {
	roots := zenProfileRoots()
	if profilePart != "" {
		if filepath.IsAbs(profilePart) {
			return profilePart
		}
		for _, r := range roots {
			cand := filepath.Join(r, profilePart)
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				return cand
			}
		}
	}
	return defaultProfileInRoots(roots)
}

func defaultZenProfileDir() string {
	return defaultProfileInRoots(zenProfileRoots())
}

func defaultFirefoxProfileDir() string {
	return defaultProfileInRoots(firefoxProfileRoots())
}

func zenProfileRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	return []string{
		filepath.Join(home, ".zen"),
		filepath.Join(xdgConfig, "zen"),
	}
}

func firefoxProfileRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	return []string{
		filepath.Join(xdgConfig, "mozilla", "firefox"),
		filepath.Join(home, ".mozilla", "firefox"),
	}
}

// defaultProfileInRoots inspects Firefox/Zen profiles.ini (preferring
// [Install...] Default= over [Profile...] Default=1) and falls back to the most
// recently modified cookies.sqlite directory.
func defaultProfileInRoots(roots []string) string {
	for _, root := range roots {
		data, err := os.ReadFile(filepath.Join(root, "profiles.ini"))
		if err != nil {
			continue
		}
		if rel := parseDefaultProfilePath(string(data)); rel != "" {
			cand := rel
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(root, cand)
			}
			if hasCookiesDB(cand) {
				return cand
			}
		}
	}
	return findMostRecentCookieProfile(roots)
}

// parseDefaultProfilePath mirrors Firefox/Zen profile selection: an [Install*]
// section's Default= takes precedence over a [Profile*] section's Default=1.
func parseDefaultProfilePath(contents string) string {
	type section struct {
		name   string
		values map[string]string
	}
	var sections []section
	for rawLine := range strings.SplitSeq(contents, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sections = append(sections, section{
				name:   line[1 : len(line)-1],
				values: make(map[string]string),
			})
			continue
		}
		if len(sections) == 0 {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			sections[len(sections)-1].values[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	for _, sec := range sections {
		if strings.HasPrefix(sec.name, "Install") {
			if p := sec.values["Default"]; p != "" {
				return p
			}
		}
	}
	for _, sec := range sections {
		if strings.HasPrefix(sec.name, "Profile") && sec.values["Default"] == "1" {
			if p := sec.values["Path"]; p != "" {
				return p
			}
		}
	}
	return ""
}

func hasCookiesDB(profileDir string) bool {
	st, err := os.Stat(filepath.Join(profileDir, "cookies.sqlite"))
	return err == nil && !st.IsDir()
}

func findMostRecentCookieProfile(roots []string) string {
	var bestDir string
	var bestMod time.Time
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dbPath := filepath.Join(root, e.Name(), "cookies.sqlite")
			if st, err := os.Stat(dbPath); err == nil && !st.IsDir() {
				if bestDir == "" || st.ModTime().After(bestMod) {
					bestDir = filepath.Join(root, e.Name())
					bestMod = st.ModTime()
				}
			}
		}
	}
	return bestDir
}
