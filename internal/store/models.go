package store

import "fmt"

// Platform identifiers for creator sources.
const (
	PlatformYouTube   = "youtube"
	PlatformTwitter   = "twitter"
	PlatformInstagram = "instagram"
	PlatformGeneric   = "generic"
)

// Extractor identifiers for source ingestion.
const (
	ExtractorAuto      = "auto"
	ExtractorYTDLP     = "yt-dlp"
	ExtractorGalleryDL = "gallery-dl"
)

// MediaType identifiers stored per item.
const (
	MediaVideo = "video"
	MediaShort = "short"
	MediaImage = "image"
)

// ItemStatus values across the approval lifecycle.
const (
	StatusPending     = "pending"
	StatusDownloading = "downloading"
	StatusApproved    = "approved"
	StatusRejected    = "rejected"
	StatusFailed      = "failed"
)

// JobKind and JobStatus values for background pull/download/index runs.
const (
	JobKindPull     = "pull"
	JobKindDownload = "download"
	JobKindIndex    = "index"

	JobQueued    = "queued"
	JobRunning   = "running"
	JobCompleted = "completed"
	JobFailed    = "failed"
	JobCancelled = "cancelled"
)

// Duplicate match kinds and review statuses for duplicate_pairs.
const (
	DupMatchExact     = "exact"
	DupMatchDuplicate = "duplicate"
	DupMatchSimilar   = "similar"

	DupStatusOpen     = "open"
	DupStatusKeptBoth = "kept_both"
	DupStatusResolved = "resolved"
)

// Creator represents a content creator tracked by sift.
type Creator struct {
	ID            int64
	Name          string
	Slug          string
	Notes         string
	CreatedAt     string
	UpdatedAt     string
	Sources       []Source
	Categories    []Category
	PendingCount  int
	ApprovedCount int
}

// Source represents one platform feed/channel/profile belonging to a Creator.
type Source struct {
	ID                 int64
	CreatorID          int64
	CreatorName        string
	CreatorSlug        string
	Platform           string
	Label              string
	InputURL           string
	IncludeVideos      bool
	IncludeShorts      bool
	IncludeImages      bool
	StageVideos        bool
	MaxVideoHeight     int
	CookiesFromBrowser string
	CookiesFile        string
	Extractor          string
	Enabled            bool
	LastPulledAt       string
	LastError          string
	CreatedAt          string
	UpdatedAt          string
}

// Category is a user-defined tag/category attached to creators and items.
type Category struct {
	ID            int64
	Name          string
	Slug          string
	Color         string
	CreatedAt     string
	ApprovedCount int
	TotalCount    int
}

// DupItemSummary carries comparison fields for a flagged duplicate's matched item.
type DupItemSummary struct {
	ID              int64
	CreatorName     string
	Platform        string
	MediaType       string
	Status          string
	Title           string
	SourceURL       string
	ThumbPath       string
	LibraryPath     string
	StagedPath      string
	Width           int
	Height          int
	DurationSeconds float64
	FileSize        int64
}

// Item represents a single pulled media piece (video, short, or image).
type Item struct {
	ID              int64
	CreatorID       int64
	CreatorName     string
	CreatorSlug     string
	SourceID        int64
	Platform        string
	SourceItemID    string
	SourceURL       string
	CanonicalURL    string
	Title           string
	Description     string
	MediaType       string
	Status          string
	PublishedAt     string
	FetchedAt       string
	DecidedAt       string
	StagedPath      string
	LibraryPath     string
	ThumbPath       string
	RemoteMediaURL  string
	Width           int
	Height          int
	DurationSeconds float64
	FileSize        int64
	MimeType        string
	ErrorMessage    string
	ContentSHA256   string
	PHash           string
	DupOfItemID     int64
	DupOfRejectedID int64
	DupScore        int
	DupReason       string
	DupItem         *DupItemSummary
	DupRejected     *RejectedSource
	Categories      []Category
}

// Undecided reports whether the item waits to be approved or rejected.
func (i Item) Undecided() bool {
	return i.Status == StatusPending || i.Status == StatusFailed
}

// RejectedSource records a rejected item so future pulls skip it permanently
// unless explicitly restored.
type RejectedSource struct {
	ID              int64
	Platform        string
	SourceItemID    string
	SourceURL       string
	CanonicalURL    string
	Title           string
	CreatorName     string
	RejectedAt      string
	MediaType       string
	DurationSeconds float64
	ContentSHA256   string
	PHash           string
	// Optional metadata joined from items when the rejected row still exists.
	ItemID         int64
	CreatorID      int64
	SourceID       int64
	RemoteMediaURL string
	Width          int
	Height         int
	PublishedAt    string
	Description    string
}

// RejectedFilter filters /rejected listings and chunked review decks.
type RejectedFilter struct {
	Platform      string
	MediaType     string
	CreatorName   string
	HideAutoDupes bool
	Query         string
	Limit         int
	Offset        int
}

// FingerprintRecord is a lightweight row used for fast cross-platform duplicate matching.
type FingerprintRecord struct {
	ItemID          int64
	RejectedID      int64
	CreatorID       int64
	Status          string
	Platform        string
	MediaType       string
	DurationSeconds float64
	ContentSHA256   string
	PHash           string
	Title           string
}

// Job records a pull or deferred-download task.
type Job struct {
	ID           int64
	Kind         string
	CreatorID    int64
	CreatorName  string
	SourceID     int64
	SourceLabel  string
	ItemID       int64
	ItemTitle    string
	Status       string
	Discovered   int
	Skipped      int
	Downloaded   int
	Message      string
	ErrorMessage string
	CreatedAt    string
	StartedAt    string
	FinishedAt   string
}

// DuplicatePair represents a pair of suspected duplicate or similar items
// (or a pending item matching a previously rejected source) awaiting review.
type DuplicatePair struct {
	ID              int64
	LeftItemID      int64
	RightItemID     int64
	RightRejectedID int64
	Score           int
	Reason          string
	MatchKind       string // exact, duplicate, similar
	Status          string // open, kept_both, resolved
	CreatedAt       string
	UpdatedAt       string
	LeftItem        *Item
	RightItem       *Item
	RightRejected   *RejectedSource
}

// State describes the pair and its items, so that a decision made on an old page
// is not applied to something else.
func (p DuplicatePair) State() string {
	state := p.Status
	for _, item := range []*Item{p.LeftItem, p.RightItem} {
		if item != nil {
			state += fmt.Sprintf(" %d:%s", item.ID, item.Status)
		}
	}
	return state
}

// Downloading reports whether an item of the pair is being downloaded, so that
// nothing can be decided about the pair for now.
func (p DuplicatePair) Downloading() bool {
	return p.LeftItem != nil && p.LeftItem.Status == StatusDownloading ||
		p.RightItem != nil && p.RightItem.Status == StatusDownloading
}

// DuplicatePairFilter filters /duplicates listings.
type DuplicatePairFilter struct {
	Status    string // defaults to open
	MatchKind string // "", "duplicate" (exact+duplicate), "similar"
	Scope     string // "", "library" (both approved), "queue" (involves non-approved)
	CreatorID int64
	Limit     int
	Offset    int
}

// DuplicateCounts summarizes open duplicate pairs across match kinds and scopes.
type DuplicateCounts struct {
	Total       int
	Duplicates  int
	Similar     int
	LibraryOnly int
	Queue       int
}

// QueueChunk counts non-duplicate active queue items for one (platform, media_type) bucket.
type QueueChunk struct {
	Platform  string
	MediaType string
	Count     int
}

// CategoryChunk counts non-duplicate active queue items belonging to one category.
type CategoryChunk struct {
	Category Category
	Count    int
}

// ItemFilter filters queue or library item listings.
type ItemFilter struct {
	Statuses          []string
	CreatorID         int64
	CreatorSlug       string
	Platform          string
	MediaType         string
	CategoryIDs       []int64
	Category          string // category slug
	Query             string
	AfterID           int64  // only items with a higher ID; pages through Sort "id"
	Sort              string // newest, approved, oldest, title, creator, fetched, id
	OnlyDuplicates    bool
	ExcludeDuplicates bool
	Limit             int
	Offset            int
}

// UpsertItemInput holds metadata discovered for a new incoming item.
type UpsertItemInput struct {
	CreatorID       int64
	SourceID        int64
	Platform        string
	SourceItemID    string
	SourceURL       string
	CanonicalURL    string
	Title           string
	Description     string
	MediaType       string
	PublishedAt     string
	StagedPath      string
	ThumbPath       string
	RemoteMediaURL  string
	Width           int
	Height          int
	DurationSeconds float64
	FileSize        int64
	MimeType        string
	ContentSHA256   string
	PHash           string
	DupOfItemID     int64
	DupOfRejectedID int64
	DupScore        int
	DupReason       string
}

// Counts summarizes item counts across statuses for navigation badges.
type Counts struct {
	Pending            int
	Downloading        int
	Approved           int
	Failed             int
	Rejected           int
	QueueClean         int
	OpenDuplicatePairs int
	FlaggedDuplicates  int
	Creators           int
	Sources            int
	Categories         int
}

// RejectCleanup lists relative paths under MEDIA_DIR to remove after rejection.
type RejectCleanup struct {
	StagedPath  string
	LibraryPath string
	ThumbPath   string
}
