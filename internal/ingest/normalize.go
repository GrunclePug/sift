// Package ingest coordinates yt-dlp and gallery-dl discovery, hybrid staging,
// deferred approval downloads, and rejection short-circuiting.
package ingest

import (
	"net/url"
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
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "youtube.com") || strings.Contains(s, "youtu.be"):
		return store.PlatformYouTube
	case strings.Contains(s, "twitter.com") || strings.Contains(s, "x.com"):
		return store.PlatformTwitter
	case strings.Contains(s, "instagram.com"):
		return store.PlatformInstagram
	default:
		return store.PlatformGeneric
	}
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
	if !strings.Contains(s, "://") {
		if !strings.Contains(s, ".") && !strings.Contains(s, "/") {
			switch platform {
			case store.PlatformYouTube:
				return "https://www.youtube.com/@" + s
			case store.PlatformTwitter:
				return "https://x.com/" + s
			case store.PlatformInstagram:
				return "https://www.instagram.com/" + s + "/"
			}
		}
		s = "https://" + s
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

	// Strip common tracking query parameters while keeping meaningful ones.
	q := u.Query()
	for key := range q {
		lk := strings.ToLower(key)
		if strings.HasPrefix(lk, "utm_") || lk == "si" || lk == "pp" || lk == "feature" || lk == "igsh" || lk == "igshid" || lk == "s" || lk == "t" || lk == "ref_src" || lk == "ref_url" {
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
		return []PullTarget{{URL: instagramTargetURL(norm)}}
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
	if !strings.Contains(p, "/") {
		return u.Scheme + "://" + u.Host + "/" + p + "/media"
	}
	return norm
}

func instagramTargetURL(norm string) string {
	if !strings.HasSuffix(norm, "/") {
		u, err := url.Parse(norm)
		if err == nil && u.RawQuery == "" && u.Fragment == "" {
			return norm + "/"
		}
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
