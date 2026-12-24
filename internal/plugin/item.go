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
	capItem     = "sift:item"
	capQueued   = "sift:queued" // waits for a decision, or for a retry after a failed download
	capRejected = "sift:rejected"
	capHasPage  = "sift:has_page"
)

// sourceItem describes an item to the viewer. It reports false for an item
// with nothing to show, such as one in the library whose file is gone.
func sourceItem(mgr *ingest.Manager, alias string, item store.Item) (sp.SourceItem, bool) {
	out, primary := describe(itemKey(alias, item.ID), item)
	switch path := mgr.LocalFile(item); {
	case path != "":
		primary.Mime = media.MimeType(path)
		primary.Access = sp.FilePathAccess(path)
		out.LocalFile = &path
		out.Representations = []sp.Representation{primary}
	case mgr.FileMissing(item) || item.MediaType == store.MediaImage && !item.Undecided():
		return sp.SourceItem{}, false
	case item.MediaType == store.MediaImage:
		// Its download failed. The viewer shows its title.
		out.Representations = []sp.Representation{}
	default:
		// Not downloaded yet. It plays from its site when opened.
		out.Representations = streamed(primary, item.ID, mgr.ThumbFile(item))
	}
	if item.Undecided() {
		out.Caps = append(out.Caps, capQueued)
	}
	return out, true
}

// rejectedItem describes a rejected item. The viewer shows its title until
// there is a picture of it.
func rejectedItem(alias string, rej store.RejectedSource, picture string) sp.SourceItem {
	out, primary := describe(rejectedKey(alias, rej.ID), store.Item{
		CreatorName: rej.CreatorName, Platform: rej.Platform, MediaType: rej.MediaType, Status: store.StatusRejected,
		Title: rej.Title, SourceURL: rej.SourceURL, PublishedAt: rej.PublishedAt, FetchedAt: rej.RejectedAt,
		Width: rej.Width, Height: rej.Height, DurationSeconds: rej.DurationSeconds,
	})
	out.Caps = append(out.Caps, capRejected)
	switch {
	case rej.MediaType != store.MediaImage && rej.ItemID > 0:
		out.Representations = streamed(primary, rej.ItemID, picture)
	case picture != "":
		out.Representations = []sp.Representation{thumbnail(picture)}
	default:
		out.Representations = []sp.Representation{} // the host refuses null
	}
	return out
}

// streamed is how a video without a file plays from its site.
func streamed(primary sp.Representation, itemID int64, picture string) []sp.Representation {
	primary.Mime = "video/mp4"
	primary.Access = sp.PluginStreamAccess(strconv.FormatInt(itemID, 10))
	if picture == "" {
		return []sp.Representation{primary}
	}
	return []sp.Representation{primary, thumbnail(picture)}
}

func thumbnail(path string) sp.Representation {
	return sp.Representation{Role: "thumbnail", Mime: media.MimeType(path), Access: sp.FilePathAccess(path)}
}

// describe says what is known about an item besides its files. The second
// result is what its media would be like.
func describe(key string, item store.Item) (sp.SourceItem, sp.Representation) {
	out := sp.SourceItem{
		ItemKey:     key,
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
	return out, primary
}

func itemKey(alias string, id int64) string {
	return alias + ":" + strconv.FormatInt(id, 10)
}

func itemID(key string) (int64, bool) {
	_, raw, _ := strings.Cut(key, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

const rejectedPrefix = "rejected-"

func rejectedKey(alias string, id int64) string {
	return alias + ":" + rejectedPrefix + strconv.FormatInt(id, 10)
}

func rejectedID(key string) (int64, bool) {
	_, raw, _ := strings.Cut(key, ":")
	raw, ok := strings.CutPrefix(raw, rejectedPrefix)
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, ok && err == nil && id > 0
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
		return statusLibrary
	case store.StatusRejected:
		return statusRejected
	case store.StatusPending:
		return "Waiting for review"
	case store.StatusDownloading:
		return statusDownloading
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
