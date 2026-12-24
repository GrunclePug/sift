package plugin

import (
	"strconv"
	"strings"
	"time"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

// Capabilities mark which actions an item offers.
const (
	capItem    = "sift:item"
	capQueued  = "sift:queued" // waits for a decision, or for a retry after a failed download
	capHasPage = "sift:has_page"
)

// sourceItem describes an item to the viewer. It reports false for an item
// with nothing to show, such as an image whose file is gone.
func sourceItem(mgr *ingest.Manager, alias string, item store.Item) (sp.SourceItem, bool) {
	out := sp.SourceItem{
		ItemKey:     itemKey(alias, item.ID),
		PrimaryKind: "video",
		Status:      "ready",
		Caps:        []string{capItem},
		Facets: map[string]any{
			"std.source":    "Sift",
			"std.hierarchy": []string{folderName(item.CreatorName), platformLabel(item.Platform), views.MediaTypeLabel(item.MediaType)},
			"sift.creator":  item.CreatorName,
			"sift.platform": platformLabel(item.Platform),
			"sift.type":     views.MediaTypeLabel(item.MediaType),
			"sift.status":   statusLabel(item.Status),
		},
	}
	if item.MediaType == store.MediaImage {
		out.PrimaryKind = "image"
	}
	// Early versions of sift cut long titles in the middle of a character.
	if title := strings.ToValidUTF8(item.Title, ""); title != "" {
		out.FaceLabel = &title
	}

	primary := sp.Representation{Role: "primary", Width: size(item.Width), Height: size(item.Height)}
	if item.DurationSeconds > 0 {
		primary.DurationSeconds = new(float32(item.DurationSeconds))
		out.Facets["std.duration_s"] = item.DurationSeconds
	}
	switch path := mgr.LocalFile(item); {
	case path != "":
		primary.Mime = media.MimeType(path)
		primary.Access = sp.FilePathAccess(path)
		out.LocalFile = &path
		out.Representations = []sp.Representation{primary}
	case item.Status == store.StatusApproved || item.MediaType == store.MediaImage:
		return sp.SourceItem{}, false
	default:
		// Not downloaded yet. It plays from its site when opened.
		primary.Mime = "video/mp4"
		primary.Access = sp.PluginStreamAccess(strconv.FormatInt(item.ID, 10))
		out.Representations = []sp.Representation{primary}
		if thumb := mgr.ThumbFile(item); thumb != "" {
			out.Representations = append(out.Representations, sp.Representation{
				Role: "thumbnail", Mime: media.MimeType(thumb), Access: sp.FilePathAccess(thumb),
			})
		}
	}

	if item.Status == store.StatusPending || item.Status == store.StatusFailed {
		out.Caps = append(out.Caps, capQueued)
	}
	if isWebPage(item.SourceURL) {
		out.Caps = append(out.Caps, capHasPage)
		out.Facets["std.source_url"] = item.SourceURL
	}
	if item.Width > 0 && item.Height > 0 {
		out.Facets["std.width"] = item.Width
		out.Facets["std.height"] = item.Height
	}
	if at, ok := itemTime(item); ok {
		out.Facets["std.created_at"] = float64(at.Unix())
	}
	if len(item.Categories) > 0 {
		names := make([]string, len(item.Categories))
		for i, category := range item.Categories {
			names[i] = category.Name
		}
		out.Facets["sift.category"] = names
	}
	if item.Status != store.StatusApproved && item.DupReason != "" {
		out.Facets["sift.duplicate"] = item.DupReason
	}
	if item.Status == store.StatusFailed && item.ErrorMessage != "" {
		out.Facets["sift.error"] = item.ErrorMessage
	}
	return out, true
}

func itemKey(alias string, id int64) string {
	return alias + ":" + strconv.FormatInt(id, 10)
}

func itemID(key string) (int64, bool) {
	_, raw, _ := strings.Cut(key, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

func platformLabel(platform string) string {
	return folderName(views.PlatformLabel(platform))
}

// folderName avoids " / ", which the viewer's layouts read as a separator.
func folderName(name string) string {
	return strings.ReplaceAll(name, " / ", "/")
}

func statusLabel(status string) string {
	switch status {
	case store.StatusApproved:
		return "Library"
	case store.StatusPending:
		return "Waiting for review"
	case store.StatusDownloading:
		return "Downloading"
	case store.StatusFailed:
		return "Download failed"
	default:
		return status
	}
}

func size(n int) *uint32 {
	if n <= 0 {
		return nil
	}
	return new(uint32(n))
}

func isWebPage(url string) bool {
	return strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://")
}

// itemTime is when an item was published, or when sift found it if the site
// did not say.
func itemTime(item store.Item) (time.Time, bool) {
	for _, raw := range []string{item.PublishedAt, item.FetchedAt} {
		if at, err := time.Parse(time.RFC3339, raw); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}
