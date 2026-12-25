package ingest

import (
	"cmp"
	"net/url"
	"strings"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// referredSites are those that gallery-dl names as the referrer of a stream, by
// what it calls them. Their streams are on other servers or need a certain one of
// their host names.
var referredSites = map[string]string{
	"cgcosplay": "https://cgcosplay.org/",
	"fikfap":    "https://fikfap.com/",
	"patreon":   "https://www.patreon.com/",
	"pawchive":  "https://pawchive.pw/",
	"sexcom":    "https://www.sex.com/",
	"topfaps":   "https://topfaps.com/",
}

// referrer returns what to name as the referrer when sift asks for link, a file of
// an item or its thumbnail. Some servers refuse anyone who doesn't come from their
// site. It is only ever the address of a site, and never says which post or
// creator it is. If the site isn't known, it is that of the server.
func referrer(link string, item store.Item, src store.Source) string {
	if u, err := url.Parse(link); err == nil {
		switch u.Hostname() {
		case "i.pximg.net":
			return "https://app-api.pixiv.net/"
		case "img-sketch.pximg.net", "img-sketch.pixiv.net":
			return "https://sketch.pixiv.net/"
		}
	}
	return cmp.Or(itemSite(item, src), siteAddress(item.SourceURL), siteAddress(link))
}

// itemSite returns the address of the site that an item is from, or "" if there is
// no telling. A source can list posts of other sites, whose servers may accept no
// referrer at all, but not the site of the source.
func itemSite(item store.Item, src store.Source) string {
	name := ""
	if item.Platform == store.PlatformGeneric { // see DiscoveredEntry.withSite
		if site, _, ok := strings.Cut(item.SourceItemID, " "); ok {
			name, _, _ = strings.Cut(site, "/")
		}
	}
	listed := siteHost(src.InputURL)
	for site, address := range referredSites {
		if name == site || name == "" && listed == siteHost(address) {
			return address
		}
	}
	if !hasOnlyFile(item, src) {
		return siteAddress(item.SourceURL)
	}
	file := siteHost(item.SourceURL)
	if listed != "" && (file == listed || strings.HasSuffix(file, "."+listed) || name == listed || name != "" && isNamed(listed, name, "")) {
		return siteAddress(src.InputURL)
	}
	return ""
}

// hasOnlyFile reports whether an item has the address of its file in place of that
// of its post, as gallery-dl gave none.
func hasOnlyFile(item store.Item, src store.Source) bool {
	link, isLinked := strings.CutPrefix(item.RemoteMediaURL, "ytdl:")
	return isFileURL(item.SourceURL) || isStreamURL(item.SourceURL) ||
		link == item.SourceURL && (isLinked || item.MediaType == store.MediaImage || ResolveExtractor(src) == store.ExtractorGalleryDL)
}

// isStreamURL reports whether an address is that of a video itself, or of a
// playlist of its parts.
func isStreamURL(address string) bool {
	ext := extFromURLOrDefault(address, "")
	return ext == "m3u8" || ext == "mpd" || media.IsSupportedVideoExt(ext)
}

// siteAddress returns the part of an address that says which site it is on, or ""
// if it isn't one of the web.
func siteAddress(address string) string {
	u, err := url.Parse(webAddress(address))
	if err != nil || u.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}).String()
}

// referrerArgs makes yt-dlp name a referrer, if there is one.
func referrerArgs(address string) []string {
	if address == "" {
		return nil
	}
	return []string{"--add-headers", "Referer:" + address}
}
