package ingest

import (
	"fmt"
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

// missingProfile returns an error if the Zen profile that was asked for has no
// cookies. gallery-dl only warns about that and goes on without an account.
func (r CookieResolution) missingProfile() error {
	dir, named := strings.CutPrefix(r.GalleryArg, "zen:")
	if !named || dir == "" {
		return nil
	}
	dir, _, _ = strings.Cut(dir, "::") // a container of the profile
	// Both tools also take the folder that the profiles are in.
	if !hasCookiesDB(dir) && findMostRecentCookieProfile([]string{dir}) == "" {
		return fmt.Errorf("there is no Zen profile with cookies in %s", dir)
	}
	return nil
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

// resolveZenProfile returns the folder of the profile called name, which is
// what the browser shows or the name of its folder, or of the default one if
// name is empty. A name that is unknown, or fits several apart from its case,
// gives a folder that doesn't exist, so that another account is never used (see
// missingProfile).
func resolveZenProfile(name string) string {
	roots := zenProfileRoots()
	if name == "" {
		return defaultProfileInRoots(roots)
	}
	if filepath.IsAbs(name) {
		return name
	}
	var dirs []string
	for _, root := range roots {
		if dir := filepath.Join(root, name); isDir(dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		dirs = namedProfiles(roots, name)
	}
	if len(dirs) == 0 {
		if len(roots) == 0 {
			return ""
		}
		return filepath.Join(roots[0], name)
	}
	return firstNonEmpty(lastUsedProfile(dirs), dirs[0])
}

// namedProfiles returns the folders of the profiles that the browser shows as
// name. Its case only matters if it tells two names apart.
func namedProfiles(roots []string, name string) []string {
	named := map[string][]string{}
	for _, root := range roots {
		for _, sec := range readProfilesINI(root) {
			n, path := sec.values["Name"], sec.values["Path"]
			if strings.HasPrefix(sec.name, "Profile") && strings.EqualFold(n, name) && path != "" {
				named[n] = append(named[n], profileDir(root, path))
			}
		}
	}
	if len(named) == 1 {
		for _, dirs := range named {
			return dirs
		}
	}
	return named[name]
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
	var dirs []string
	for _, root := range roots {
		if path := defaultProfilePath(readProfilesINI(root)); path != "" {
			dirs = append(dirs, profileDir(root, path))
		}
	}
	return firstNonEmpty(lastUsedProfile(dirs), findMostRecentCookieProfile(roots))
}

// profileDir returns the folder of a profile from the Path in profiles.ini.
func profileDir(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

type iniSection struct {
	name   string
	values map[string]string
}

// readProfilesINI returns the sections of profiles.ini in root, if it is there.
func readProfilesINI(root string) []iniSection {
	data, err := os.ReadFile(filepath.Join(root, "profiles.ini"))
	if err != nil {
		return nil
	}
	var sections []iniSection
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sections = append(sections, iniSection{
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
	return sections
}

// defaultProfilePath mirrors Firefox/Zen profile selection: an [Install*]
// section's Default= takes precedence over a [Profile*] section's Default=1.
func defaultProfilePath(sections []iniSection) string {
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

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func hasCookiesDB(profileDir string) bool {
	st, err := os.Stat(filepath.Join(profileDir, "cookies.sqlite"))
	return err == nil && !st.IsDir()
}

func findMostRecentCookieProfile(roots []string) string {
	var dirs []string
	for _, root := range roots {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			dirs = append(dirs, filepath.Join(root, e.Name()))
		}
	}
	return lastUsedProfile(dirs)
}

// lastUsedProfile returns the folder whose cookies changed last, or nothing if
// none has any. A browser can have an old folder besides the one it uses.
func lastUsedProfile(dirs []string) string {
	var last string
	var changed time.Time
	for _, dir := range dirs {
		st, err := os.Stat(filepath.Join(dir, "cookies.sqlite"))
		if err == nil && !st.IsDir() && (last == "" || st.ModTime().After(changed)) {
			last, changed = dir, st.ModTime()
		}
	}
	return last
}
