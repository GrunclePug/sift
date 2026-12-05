// Package views holds templ HTML templates and view helpers for sift.
package views

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

// LayoutData carries shared chrome state across pages.
type LayoutData struct {
	Title          string
	ActiveNav      string // queue, library, creators, categories, rejected, jobs
	Version        string
	Counts         store.Counts
	SpatialURL     string
	SpatialSession bool
	Notice         string
	Error          string
}

// QueuePageData backs /queue.
type QueuePageData struct {
	Layout         LayoutData
	Items          []store.Item
	Total          int
	HasMore        bool
	Chunks         []store.QueueChunk
	CategoryChunks []store.CategoryChunk
	Creators       []store.Creator
	Categories     []store.Category
	Filter         QueueFilterState
}

// QueueFilterState tracks active queue filters and view mode.
type QueueFilterState struct {
	Status     string
	View       string // "review" (default) or "list"
	CreatorID  int64
	CategoryID int64
	Platform   string
	MediaType  string
	Query      string
}

// DuplicatesPageData backs /duplicates.
type DuplicatesPageData struct {
	Layout     LayoutData
	Pairs      []store.DuplicatePair
	Total      int
	HasMore    bool
	PairCounts store.DuplicateCounts
	Creators   []store.Creator
	Filter     DuplicatesFilterState
}

// DuplicatesFilterState tracks active filters on /duplicates.
type DuplicatesFilterState struct {
	Kind      string // "", "duplicate", "similar"
	Scope     string // "", "library", "queue"
	CreatorID int64
	View      string // "deck" (default) or "list"
}

// LibraryPageData backs /library.
type LibraryPageData struct {
	Layout     LayoutData
	Items      []store.Item
	Total      int
	Creators   []store.Creator
	Categories []store.Category
	Filter     LibraryFilterState
	Page       int
	PerPage    int
}

// LibraryFilterState tracks active library filters.
type LibraryFilterState struct {
	CreatorID   int64
	Platform    string
	MediaType   string
	CategoryIDs []int64
	Query       string
	Sort        string
}

// ItemDetailData backs /library/{id}.
type ItemDetailData struct {
	Layout      LayoutData
	Item        store.Item
	Categories  []store.Category
	SpatialPath string
}

// CreatorsPageData backs /creators.
type CreatorsPageData struct {
	Layout        LayoutData
	Creators      []store.Creator
	Categories    []store.Category
	GlobalCookies string
}

// CategoriesPageData backs /categories.
type CategoriesPageData struct {
	Layout     LayoutData
	Categories []store.Category
}

// RejectedPageData backs /rejected.
type RejectedPageData struct {
	Layout     LayoutData
	Items      []store.RejectedSource
	Total      int
	HasMore    bool
	Chunks     []store.QueueChunk
	Creators   []store.Creator
	Categories []store.Category
	Filter     RejectedFilterState
}

// RejectedFilterState tracks active chunk, view mode, and filters on /rejected.
type RejectedFilterState struct {
	View          string // "review" (default) or "table"
	Platform      string
	MediaType     string
	CreatorName   string
	HideAutoDupes bool
	Query         string
}

// JobsPageData backs /jobs.
type JobsPageData struct {
	Layout        LayoutData
	Jobs          []store.Job
	Tools         []ingest.ToolCheck
	GlobalCookies string
}

// FormatDuration formats seconds as M:SS or H:MM:SS.
func FormatDuration(seconds float64) string {
	total := int(seconds + 0.5)
	if total <= 0 {
		return ""
	}
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// FormatBytes formats a byte count into a concise human-readable string.
func FormatBytes(n int64) string {
	if n <= 0 {
		return ""
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.0f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// FormatDate trims an RFC3339 timestamp to YYYY-MM-DD for compact display.
func FormatDate(ts string) string {
	ts = strings.TrimSpace(ts)
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}

// FormatDateTime trims an RFC3339 timestamp to YYYY-MM-DD HH:MM.
func FormatDateTime(ts string) string {
	ts = strings.TrimSpace(ts)
	if len(ts) >= 16 {
		return strings.Replace(ts[:16], "T", " ", 1)
	}
	return ts
}

// PlatformLabel returns a display label for a platform constant.
func PlatformLabel(p string) string {
	switch p {
	case store.PlatformYouTube:
		return "YouTube"
	case store.PlatformTwitter:
		return "Twitter / X"
	case store.PlatformInstagram:
		return "Instagram"
	default:
		return "Generic"
	}
}

// MediaTypeLabel returns a display label for a media type constant.
func MediaTypeLabel(mt string) string {
	switch mt {
	case store.MediaShort:
		return "Short"
	case store.MediaImage:
		return "Image"
	default:
		return "Video"
	}
}

// HasCategory reports whether catID is in cats.
func HasCategory(cats []store.Category, catID int64) bool {
	for _, c := range cats {
		if c.ID == catID {
			return true
		}
	}
	return false
}

// HasID reports whether id is in ids.
func HasID(ids []int64, id int64) bool {
	return slices.Contains(ids, id)
}

// ToggleCategoryURL builds a /library URL toggling catID on or off while keeping other filters.
func ToggleCategoryURL(f LibraryFilterState, catID int64) string {
	q := url.Values{}
	if f.CreatorID > 0 {
		q.Set("creator", strconv.FormatInt(f.CreatorID, 10))
	}
	if f.Platform != "" {
		q.Set("platform", f.Platform)
	}
	if f.MediaType != "" {
		q.Set("type", f.MediaType)
	}
	if f.Query != "" {
		q.Set("q", f.Query)
	}
	if f.Sort != "" {
		q.Set("sort", f.Sort)
	}
	toggled := false
	for _, id := range f.CategoryIDs {
		if id == catID {
			toggled = true
			continue
		}
		q.Add("cat", strconv.FormatInt(id, 10))
	}
	if !toggled {
		q.Add("cat", strconv.FormatInt(catID, 10))
	}
	if enc := q.Encode(); enc != "" {
		return "/library?" + enc
	}
	return "/library"
}

// LibraryPageURL builds a paginated /library URL preserving active filters.
func LibraryPageURL(f LibraryFilterState, page int) string {
	q := url.Values{}
	if f.CreatorID > 0 {
		q.Set("creator", strconv.FormatInt(f.CreatorID, 10))
	}
	if f.Platform != "" {
		q.Set("platform", f.Platform)
	}
	if f.MediaType != "" {
		q.Set("type", f.MediaType)
	}
	if f.Query != "" {
		q.Set("q", f.Query)
	}
	if f.Sort != "" {
		q.Set("sort", f.Sort)
	}
	for _, id := range f.CategoryIDs {
		q.Add("cat", strconv.FormatInt(id, 10))
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if enc := q.Encode(); enc != "" {
		return "/library?" + enc
	}
	return "/library"
}

// SpatialCommand returns the spatial_viewer CLI invocation for the active Spatial API.
func SpatialCommand(spatialURL string, session bool) string {
	if spatialURL == "" {
		return ""
	}
	if session {
		return fmt.Sprintf("spatial_viewer --api %s --session-vram-budget-mib 6144", spatialURL)
	}
	return fmt.Sprintf("spatial_viewer --api %s", spatialURL)
}

// PreviewKind returns "video" if the item has a local playable video file, otherwise "image".
func PreviewKind(it store.Item) string {
	if (it.MediaType == store.MediaVideo || it.MediaType == store.MediaShort) && (it.LibraryPath != "" || it.StagedPath != "") {
		return "video"
	}
	return "image"
}

// PreviewSrc returns the best local URL for lightbox preview of an item.
func PreviewSrc(it store.Item) string {
	if it.LibraryPath != "" || it.StagedPath != "" {
		return fmt.Sprintf("/media/%d/file", it.ID)
	}
	if it.ThumbPath != "" {
		return fmt.Sprintf("/media/%d/thumb", it.ID)
	}
	return ""
}

// FormatResolution returns WxH when both dimensions are known.
func FormatResolution(w, h int) string {
	if w > 0 && h > 0 {
		return fmt.Sprintf("%dx%d", w, h)
	}
	return ""
}

// FormatResolutionPretty returns a prominent W × H display string (or "Unknown" when unprobed).
func FormatResolutionPretty(w, h int) string {
	if w > 0 && h > 0 {
		return fmt.Sprintf("%d × %d", w, h)
	}
	return "Unknown res"
}

// PixelCount returns width * height for comparing item resolutions.
func PixelCount(w, h int) int {
	if w <= 0 || h <= 0 {
		return 0
	}
	return w * h
}

// ChunkLabel returns a friendly label for a (platform, media_type) queue chunk,
// such as "YouTube Shorts", "X Images", "Instagram Reels", or "Instagram Videos".
func ChunkLabel(platform, mediaType string) string {
	var pLabel string
	switch platform {
	case store.PlatformYouTube:
		pLabel = "YouTube"
	case store.PlatformTwitter:
		pLabel = "X"
	case store.PlatformInstagram:
		pLabel = "Instagram"
	default:
		pLabel = "Generic"
	}
	switch mediaType {
	case store.MediaShort:
		if platform == store.PlatformInstagram {
			return pLabel + " Reels"
		}
		return pLabel + " Shorts"
	case store.MediaImage:
		return pLabel + " Images"
	default:
		return pLabel + " Videos"
	}
}

// MediaTypeLabelForPlatform returns "Reel" for Instagram shorts and standard labels otherwise.
func MediaTypeLabelForPlatform(platform, mt string) string {
	if platform == store.PlatformInstagram && mt == store.MediaShort {
		return "Reel"
	}
	return MediaTypeLabel(mt)
}

// QueueURL builds a /queue URL applying overrides on top of f.
func QueueURL(f QueueFilterState, platform, mediaType string, categoryID int64, view string) string {
	q := url.Values{}
	if f.Status != "" && f.Status != "active" {
		q.Set("status", f.Status)
	}
	if view != "" && view != "review" {
		q.Set("view", view)
	}
	if f.CreatorID > 0 {
		q.Set("creator", strconv.FormatInt(f.CreatorID, 10))
	}
	if categoryID > 0 {
		q.Set("cat", strconv.FormatInt(categoryID, 10))
	}
	if platform != "" {
		q.Set("platform", platform)
	}
	if mediaType != "" {
		q.Set("type", mediaType)
	}
	if f.Query != "" {
		q.Set("q", f.Query)
	}
	if enc := q.Encode(); enc != "" {
		return "/queue?" + enc
	}
	return "/queue"
}

// DuplicatesURL builds a /duplicates URL applying filter overrides.
func DuplicatesURL(f DuplicatesFilterState, kind, scope, view string) string {
	q := url.Values{}
	if kind != "" {
		q.Set("kind", kind)
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	if f.CreatorID > 0 {
		q.Set("creator", strconv.FormatInt(f.CreatorID, 10))
	}
	if view != "" && view != "deck" {
		q.Set("view", view)
	}
	if enc := q.Encode(); enc != "" {
		return "/duplicates?" + enc
	}
	return "/duplicates"
}

// ItemMediaSrc returns the best direct preview URL for an Item (full file if staged/library, else thumb).
func ItemMediaSrc(it *store.Item) string {
	if it == nil {
		return ""
	}
	return PreviewSrc(*it)
}

// ItemPreviewKind returns "video" when the item has a playable local video file, else "image".
func ItemPreviewKind(it *store.Item) string {
	if it == nil {
		return "image"
	}
	return PreviewKind(*it)
}

// DupMatchBadge returns a concise uppercase label for a DuplicatePair.MatchKind.
func DupMatchBadge(kind string) string {
	switch kind {
	case store.DupMatchExact:
		return "Exact"
	case store.DupMatchSimilar:
		return "Similar"
	default:
		return "Duplicate"
	}
}

// RejectedURL builds a /rejected URL applying filter overrides.
func RejectedURL(f RejectedFilterState, platform, mediaType, view string, hideAutoDupes bool) string {
	q := url.Values{}
	if view != "" && view != "review" {
		q.Set("view", view)
	}
	if platform != "" {
		q.Set("platform", platform)
	}
	if mediaType != "" {
		q.Set("type", mediaType)
	}
	if f.CreatorName != "" {
		q.Set("creator", f.CreatorName)
	}
	if hideAutoDupes {
		q.Set("manual", "1")
	}
	if f.Query != "" {
		q.Set("q", f.Query)
	}
	if enc := q.Encode(); enc != "" {
		return "/rejected?" + enc
	}
	return "/rejected"
}
