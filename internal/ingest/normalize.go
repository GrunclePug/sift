// Package ingest coordinates yt-dlp and gallery-dl discovery, hybrid staging,
// deferred approval downloads, and rejection short-circuiting.
package ingest

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/grunclepug/sift/internal/store"
)

// PullTarget is one concrete URL to discover with an optional media-type hint.
type PullTarget struct {
	URL           string
	MediaTypeHint string // "", "video", "short", "image"
}

// DetectPlatform guesses the platform constant from a URL or handle.
func DetectPlatform(raw string) string {
	u, err := url.Parse(withScheme(strings.TrimSpace(raw)))
	if err != nil {
		return store.PlatformGeneric
	}
	host := strings.ToLower(u.Hostname())
	on := func(domains ...string) bool {
		return slices.ContainsFunc(domains, func(d string) bool {
			return host == d || strings.HasSuffix(host, "."+d)
		})
	}
	switch {
	case on("youtube.com", "youtu.be"):
		return store.PlatformYouTube
	case on("twitter.com", "x.com"):
		return store.PlatformTwitter
	case on("instagram.com"):
		return store.PlatformInstagram
	default:
		return store.PlatformGeneric
	}
}

// withScheme adds https to a link without a scheme. Its query can hold another
// link, which has one.
func withScheme(link string) string {
	if before, _, ok := strings.Cut(link, "://"); ok && !strings.ContainsAny(before, "/?#") {
		return link
	}
	return "https://" + strings.TrimPrefix(link, "//")
}

// SetSourceInput points src at what someone typed: a handle or an address. A
// src without a platform gets the one the address belongs to.
func SetSourceInput(src *store.Source, typed string) error {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return errors.New("enter a handle or an address")
	case (src.Platform == "" || src.Platform == store.PlatformGeneric) && isHandle(typed):
		return fmt.Errorf("choose which site %s is on, or enter its full address", typed)
	case src.Platform == "":
		src.Platform = DetectPlatform(typed)
	}
	if !src.IncludeVideos && !src.IncludeShorts && !src.IncludeImages {
		return errors.New("select at least one content type (videos, shorts, or images)")
	}
	src.Label = typed
	src.InputURL = NormalizeSourceInput(src.Platform, typed)
	return nil
}

func isHandle(typed string) bool {
	return strings.HasPrefix(typed, "@") || !strings.ContainsAny(typed, ".:/")
}

// NormalizeSourceInput turns a handle (e.g. "@creator") or bare host URL into a
// clean HTTPS URL appropriate for platform.
func NormalizeSourceInput(platform, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(s, "@"); ok {
		handle := after
		switch platform {
		case store.PlatformYouTube:
			return "https://www.youtube.com/@" + handle
		case store.PlatformTwitter:
			return "https://x.com/" + handle
		case store.PlatformInstagram:
			return "https://www.instagram.com/" + handle + "/"
		}
	}
	if link := withScheme(s); link != s {
		if !strings.Contains(s, "/") && DetectPlatform(s) != platform {
			switch platform {
			case store.PlatformYouTube:
				return "https://www.youtube.com/@" + s
			case store.PlatformInstagram:
				return "https://www.instagram.com/" + s + "/"
			case store.PlatformTwitter:
				if !strings.Contains(s, ".") { // handles on X have no dots
					return "https://x.com/" + s
				}
			}
		}
		s = link
	}
	return CanonicalizeURL(platform, s)
}

// CanonicalizeURL produces a stable canonical URL for deduplication and
// rejection matching across tracking parameters and alternate domains.
func CanonicalizeURL(platform, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Scheme == "" {
		u.Scheme = "https"
	} else {
		u.Scheme = strings.ToLower(u.Scheme)
	}
	host := strings.ToLower(u.Host)

	switch {
	case host == "youtu.be" || host == "www.youtu.be":
		id := strings.Trim(u.Path, "/")
		if id != "" {
			return "https://www.youtube.com/watch?v=" + id
		}
	case host == "youtube.com" || host == "m.youtube.com" || host == "www.youtube.com":
		u.Host = "www.youtube.com"
		if strings.HasPrefix(u.Path, "/watch") {
			if vid := u.Query().Get("v"); vid != "" {
				return "https://www.youtube.com/watch?v=" + vid
			}
		}
		if after, ok := strings.CutPrefix(u.Path, "/shorts/"); ok {
			id := strings.Trim(after, "/")
			if slash := strings.IndexByte(id, '/'); slash >= 0 {
				id = id[:slash]
			}
			if id != "" {
				return "https://www.youtube.com/shorts/" + id
			}
		}
	case host == "twitter.com" || host == "www.twitter.com" || host == "mobile.twitter.com" || host == "www.x.com" || host == "mobile.x.com" || host == "x.com":
		u.Host = "x.com"
	case host == "instagram.com" || host == "www.instagram.com" || host == "m.instagram.com":
		u.Host = "www.instagram.com"
	}

	// Strip common tracking query parameters while keeping meaningful ones. On
	// other sites, /watch?s=1 and /watch?s=2 can be two videos.
	tracking := []string{"igsh", "igshid", "ref_src", "ref_url"}
	if DetectPlatform(raw) != store.PlatformGeneric {
		tracking = append(tracking, "s", "t", "si", "pp", "feature")
	}
	q := u.Query()
	for key := range q {
		if lk := strings.ToLower(key); strings.HasPrefix(lk, "utm_") || slices.Contains(tracking, lk) {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	if platform != store.PlatformInstagram {
		u.Path = strings.TrimRight(u.Path, "/")
	}
	return u.String()
}

// BuildPullTargets expands a source into the exact URLs to query.
// For YouTube channels, Videos and Shorts are fetched from their own tabs
// independently according to IncludeVideos and IncludeShorts.
func BuildPullTargets(src store.Source) []PullTarget {
	norm := NormalizeSourceInput(src.Platform, src.InputURL)
	if norm == "" {
		return nil
	}

	switch src.Platform {
	case store.PlatformYouTube:
		return youtubeTargets(norm, src.IncludeVideos, src.IncludeShorts)
	case store.PlatformTwitter:
		return []PullTarget{{URL: twitterTargetURL(norm)}}
	case store.PlatformInstagram:
		return instagramTargets(norm, src.IncludeVideos, src.IncludeShorts, src.IncludeImages)
	default:
		return []PullTarget{{URL: norm}}
	}
}

func youtubeTargets(norm string, includeVideos, includeShorts bool) []PullTarget {
	u, err := url.Parse(norm)
	if err != nil {
		return []PullTarget{{URL: norm}}
	}
	p := strings.TrimRight(u.Path, "/")
	// Single video, short, or explicit playlist: pull directly.
	if p == "/watch" || strings.HasPrefix(p, "/playlist") {
		return []PullTarget{{URL: norm, MediaTypeHint: store.MediaVideo}}
	}
	if strings.HasPrefix(p, "/shorts/") {
		return []PullTarget{{URL: norm, MediaTypeHint: store.MediaShort}}
	}

	// Channel root: strip explicit tab suffix so toggles control tabs cleanly.
	for _, tab := range []string{"/videos", "/shorts", "/streams", "/featured", "/playlists"} {
		if strings.HasSuffix(strings.ToLower(p), tab) {
			p = p[:len(p)-len(tab)]
			break
		}
	}
	base := u.Scheme + "://" + u.Host + p

	var targets []PullTarget
	if includeVideos {
		targets = append(targets, PullTarget{URL: base + "/videos", MediaTypeHint: store.MediaVideo})
	}
	if includeShorts {
		targets = append(targets, PullTarget{URL: base + "/shorts", MediaTypeHint: store.MediaShort})
	}
	return targets
}

func twitterTargetURL(norm string) string {
	u, err := url.Parse(norm)
	if err != nil {
		return norm
	}
	p := strings.Trim(u.Path, "/")
	if p == "" {
		return norm
	}
	// Bare profile (e.g. x.com/handle) -> target /media for photos & videos.
	if !strings.Contains(p, "/") && !isTwitterReservedSegment(p) {
		return u.Scheme + "://" + u.Host + "/" + p + "/media"
	}
	return norm
}

func isTwitterReservedSegment(seg string) bool {
	switch strings.ToLower(seg) {
	case "search", "home", "explore", "notifications", "i":
		return true
	default:
		return false
	}
}

func instagramTargets(norm string, includeVideos, includeShorts, includeImages bool) []PullTarget {
	u, err := url.Parse(norm)
	if err != nil {
		return []PullTarget{{URL: ensureTrailingSlash(norm)}}
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" || u.RawQuery != "" || u.Fragment != "" {
		return []PullTarget{{URL: ensureTrailingSlash(norm)}}
	}
	segs := strings.Split(trimmed, "/")

	// Bare Instagram profile (e.g. https://www.instagram.com/handle/):
	// expand directly into /posts/ and /reels/ targets so gallery-dl streams
	// each tab via direct extractors instead of buffering a nested Dispatch job.
	if len(segs) == 1 && !isInstagramReservedSegment(segs[0]) {
		base := u.Scheme + "://" + u.Host + "/" + segs[0]
		var targets []PullTarget
		if includeImages || includeVideos {
			targets = append(targets, PullTarget{URL: base + "/posts/"})
		}
		if includeShorts {
			targets = append(targets, PullTarget{URL: base + "/reels/", MediaTypeHint: store.MediaShort})
		}
		return targets
	}

	hint := ""
	if (len(segs) >= 2 && strings.EqualFold(segs[1], "reels")) || strings.EqualFold(segs[0], "reel") || strings.EqualFold(segs[0], "reels") {
		hint = store.MediaShort
	}
	return []PullTarget{{URL: ensureTrailingSlash(norm), MediaTypeHint: hint}}
}

func isInstagramReservedSegment(seg string) bool {
	switch strings.ToLower(seg) {
	case "p", "reel", "reels", "tv", "stories", "explore", "share", "accounts", "direct", "s":
		return true
	default:
		return false
	}
}

func ensureTrailingSlash(norm string) string {
	if strings.HasSuffix(norm, "/") {
		return norm
	}
	u, err := url.Parse(norm)
	if err == nil && u.RawQuery == "" && u.Fragment == "" {
		return norm + "/"
	}
	return norm
}

// ResolveExtractor picks "yt-dlp" or "gallery-dl" for a source.
func ResolveExtractor(src store.Source) string {
	if src.Extractor == store.ExtractorYTDLP || src.Extractor == store.ExtractorGalleryDL {
		return src.Extractor
	}
	switch src.Platform {
	case store.PlatformTwitter, store.PlatformInstagram:
		return store.ExtractorGalleryDL
	default:
		return store.ExtractorYTDLP
	}
}
