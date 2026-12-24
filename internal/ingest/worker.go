package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

const (
	maxThumbBytes               = 8 * 1024 * 1024
	maxImageBytes               = 64 * 1024 * 1024
	maxVideoBytes               = 4 * 1024 * 1024 * 1024
	defaultIncrementalStopPosts = 15
)

type taskKind int

const (
	taskPullSource taskKind = iota
	taskDownloadItem
	taskPullURL
	taskIndexLibrary
)

type workerTask struct {
	kind           taskKind
	jobID          int64
	sourceID       int64
	creatorID      int64
	itemID         int64
	replaceItemID  int64
	rawURL         string
	stageVideo     bool
	fullRescan     bool
	includeSimilar bool
}

type ingestResult struct {
	added          bool
	skipped        bool
	downloaded     bool
	alreadyTracked bool
}

// Manager runs bounded background pull and download workers and coordinates
// hybrid approval / rejection transitions.
type Manager struct {
	store                *store.Store
	cfg                  config.Config
	logger               *slog.Logger
	httpClient           *http.Client
	incrementalStopPosts int

	tasks chan workerTask
	wg    sync.WaitGroup

	mu            sync.Mutex
	activeSources map[int64]bool
	activeItems   map[int64]bool
	activeIndex   bool
	closed        bool

	previewMu       sync.Mutex
	previewCache    map[string]cachedPreview
	previewInflight map[string]chan struct{}
}

// ErrDecided reports an item that no longer waits for review.
var ErrDecided = errors.New("item was already decided")

// NewManager creates a Manager ready to be started with Start(ctx).
func NewManager(st *store.Store, cfg config.Config, logger *slog.Logger) *Manager {
	return &Manager{
		store:           st,
		cfg:             cfg,
		logger:          logger,
		httpClient:      &http.Client{Timeout: 60 * time.Second},
		tasks:           make(chan workerTask, 256),
		activeSources:   make(map[int64]bool),
		activeItems:     make(map[int64]bool),
		previewCache:    make(map[string]cachedPreview),
		previewInflight: make(map[string]chan struct{}),
	}
}

// Start launches the background worker goroutines until ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	workers := max(1, m.cfg.Workers)
	for range workers {
		m.wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task, ok := <-m.tasks:
					if !ok {
						return
					}
					m.handleTask(ctx, task)
				}
			}
		})
	}
}

// Stop stops accepting tasks and waits for in-flight workers to finish.
func (m *Manager) Stop() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.tasks)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// EnqueuePullSource queues a background pull for one creator source.
// When the source has already been pulled cleanly before, it runs incrementally
// and stops once it reaches already-known posts.
func (m *Manager) EnqueuePullSource(ctx context.Context, sourceID int64) (int64, error) {
	return m.enqueuePullSource(ctx, sourceID, false)
}

// EnqueuePullSourceFull queues a full historical rescan for one creator source,
// bypassing incremental early-stop.
func (m *Manager) EnqueuePullSourceFull(ctx context.Context, sourceID int64) (int64, error) {
	return m.enqueuePullSource(ctx, sourceID, true)
}

func (m *Manager) enqueuePullSource(ctx context.Context, sourceID int64, fullRescan bool) (int64, error) {
	src, err := m.store.GetSource(ctx, sourceID)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, errors.New("worker pool is stopping")
	}
	if m.activeSources[sourceID] {
		m.mu.Unlock()
		return 0, nil
	}
	m.activeSources[sourceID] = true
	m.mu.Unlock()

	label := "Queued pull"
	if fullRescan {
		label = "Queued full rescan"
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindPull, src.CreatorID, src.ID, 0, fmt.Sprintf("%s for %s (%s)", label, src.CreatorName, src.Platform))
	if err != nil {
		m.clearActiveSource(sourceID)
		return 0, err
	}
	if err := m.enqueue(workerTask{kind: taskPullSource, jobID: jobID, sourceID: sourceID, fullRescan: fullRescan}); err != nil {
		m.clearActiveSource(sourceID)
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue pull", err.Error())
		return 0, err
	}
	return jobID, nil
}

// EnqueuePullCreator queues pulls for all enabled sources of creatorID.
func (m *Manager) EnqueuePullCreator(ctx context.Context, creatorID int64) (int, error) {
	sources, err := m.store.ListSourcesByCreator(ctx, creatorID)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, src := range sources {
		if !src.Enabled {
			continue
		}
		if id, err := m.EnqueuePullSource(ctx, src.ID); err == nil && id > 0 {
			queued++
		}
	}
	return queued, nil
}

// EnqueuePullAll queues pulls for every enabled source across all creators.
func (m *Manager) EnqueuePullAll(ctx context.Context) (int, error) {
	sources, err := m.store.ListEnabledSources(ctx)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, src := range sources {
		if id, err := m.EnqueuePullSource(ctx, src.ID); err == nil && id > 0 {
			queued++
		}
	}
	return queued, nil
}

// EnqueueSingleURL queues a one-off pull of rawURL attached to creatorID.
func (m *Manager) EnqueueSingleURL(ctx context.Context, creatorID int64, rawURL string, stageVideo bool) (int64, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return 0, errors.New("URL is required")
	}
	creator, err := m.store.GetCreator(ctx, creatorID)
	if err != nil {
		return 0, err
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindPull, creator.ID, 0, 0, fmt.Sprintf("Queued URL pull for %s", creator.Name))
	if err != nil {
		return 0, err
	}
	if err := m.enqueue(workerTask{
		kind:       taskPullURL,
		jobID:      jobID,
		creatorID:  creator.ID,
		rawURL:     rawURL,
		stageVideo: stageVideo,
	}); err != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue URL pull", err.Error())
		return 0, err
	}
	return jobID, nil
}

// ApproveItem approves a queued/failed item.
// If a staged media file already exists on disk (all images and pre-staged videos),
// it moves atomically into the approved library immediately.
// Otherwise (hybrid deferred video), it marks the item downloading and dispatches
// a background download job.
func (m *Manager) ApproveItem(ctx context.Context, itemID int64, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	claimed, err := m.claimItem(itemID)
	if err != nil {
		return store.Item{}, err
	}
	if !claimed {
		return m.store.GetItem(ctx, itemID)
	}
	downloading := false
	defer func() {
		if !downloading {
			m.clearActiveItem(itemID)
		}
	}()
	item, err := m.store.GetItem(ctx, itemID)
	if err != nil {
		return store.Item{}, err
	}
	if item.Status == store.StatusRejected {
		return store.Item{}, ErrDecided
	}
	if item.Status == store.StatusApproved {
		if replaceCats {
			if err := m.store.SetItemCategories(ctx, itemID, categoryIDs); err != nil {
				return store.Item{}, err
			}
		}
		return m.store.GetItem(ctx, itemID)
	}

	// Fast path: media is already staged locally.
	if item.StagedPath != "" {
		stagedAbs, err := media.ResolveContained(m.cfg.MediaDir, item.StagedPath)
		if err == nil {
			if _, stErr := os.Stat(stagedAbs); stErr == nil {
				return m.finalizeLocalFile(ctx, item, stagedAbs, "", categoryIDs, replaceCats)
			}
		}
	}

	// Deferred download path (hybrid videos or retry after failure).
	if err := m.store.MarkItemDownloading(ctx, itemID, categoryIDs, replaceCats); err != nil {
		return store.Item{}, err
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindDownload, item.CreatorID, item.SourceID, item.ID, fmt.Sprintf("Download %s", item.Title))
	if err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		return store.Item{}, err
	}
	if err := m.enqueue(workerTask{kind: taskDownloadItem, jobID: jobID, itemID: itemID}); err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue download", err.Error())
		return store.Item{}, err
	}
	downloading = true
	return m.store.GetItem(ctx, itemID)
}

// ResumeDownloads queues the downloads a previous run did not finish. One that
// would have replaced a duplicate now keeps both copies.
func (m *Manager) ResumeDownloads(ctx context.Context) error {
	items, _, err := m.store.ListItems(ctx, store.ItemFilter{
		Statuses: []string{store.StatusDownloading}, Sort: "id",
	})
	if err != nil {
		return err
	}
	for _, item := range items {
		if _, err := m.ApproveItem(ctx, item.ID, nil, false); err != nil {
			m.logger.Warn("resume download", "item", item.ID, "err", err)
			if err := m.store.MarkItemFailed(ctx, item.ID, err.Error()); err != nil {
				return err
			}
		}
	}
	return nil
}

// ReplaceDuplicateItem approves itemID and replaces the matched existing
// approved item (item.DupOfItemID), inheriting the existing item's categories
// and tombstoning the replaced item's URL (without its perceptual hash so the
// replacement copy stays unmatched). For hybrid un-staged videos, the old copy
// is removed only after the new copy finishes downloading.
func (m *Manager) ReplaceDuplicateItem(ctx context.Context, itemID int64, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	item, err := m.store.GetItem(ctx, itemID)
	if err != nil {
		return store.Item{}, err
	}
	if item.DupOfItemID <= 0 {
		return m.ApproveItem(ctx, itemID, categoryIDs, replaceCats)
	}
	oldItem, err := m.store.GetItem(ctx, item.DupOfItemID)
	if err != nil {
		return m.ApproveItem(ctx, itemID, categoryIDs, replaceCats)
	}

	claimed, err := m.claimItem(itemID)
	if err != nil {
		return store.Item{}, err
	}
	if !claimed {
		return m.store.GetItem(ctx, itemID)
	}
	downloading := false
	defer func() {
		if !downloading {
			m.clearActiveItem(itemID)
		}
	}()
	if item, err = m.store.GetItem(ctx, itemID); err != nil {
		return store.Item{}, err
	}
	if item.Status == store.StatusApproved || item.Status == store.StatusRejected {
		return store.Item{}, ErrDecided
	}

	mergedCats := categoryIDs
	if !replaceCats {
		seen := make(map[int64]bool)
		for _, c := range oldItem.Categories {
			if !seen[c.ID] {
				seen[c.ID] = true
				mergedCats = append(mergedCats, c.ID)
			}
		}
		for _, c := range item.Categories {
			if !seen[c.ID] {
				seen[c.ID] = true
				mergedCats = append(mergedCats, c.ID)
			}
		}
		replaceCats = len(mergedCats) > 0
	}

	// Fast path: staged file already on disk.
	if item.StagedPath != "" {
		if stagedAbs, err := media.ResolveContained(m.cfg.MediaDir, item.StagedPath); err == nil {
			if _, stErr := os.Stat(stagedAbs); stErr == nil {
				approved, err := m.finalizeLocalFile(ctx, item, stagedAbs, "", mergedCats, replaceCats)
				if err != nil {
					return store.Item{}, err
				}
				m.retireReplacedItem(ctx, oldItem, approved.ID)
				return approved, nil
			}
		}
	}

	// Deferred download path: retire oldItem only once download succeeds.
	if err := m.store.MarkItemDownloading(ctx, itemID, mergedCats, replaceCats); err != nil {
		return store.Item{}, err
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindDownload, item.CreatorID, item.SourceID, item.ID, fmt.Sprintf("Download replacement %s", item.Title))
	if err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		return store.Item{}, err
	}
	if err := m.enqueue(workerTask{kind: taskDownloadItem, jobID: jobID, itemID: itemID, replaceItemID: oldItem.ID}); err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue replacement download", err.Error())
		return store.Item{}, err
	}
	downloading = true
	return m.store.GetItem(ctx, itemID)
}

func (m *Manager) retireReplacedItem(ctx context.Context, oldItem store.Item, replacementID int64) {
	// Tombstone the old platform link without its visual hash so the lower-quality
	// source won't re-pull while the higher-quality replacement stays clean.
	_ = m.store.RecordRejectedSource(ctx, store.RejectedSource{
		Platform:     oldItem.Platform,
		SourceItemID: oldItem.SourceItemID,
		SourceURL:    oldItem.SourceURL,
		CanonicalURL: oldItem.CanonicalURL,
		Title:        "[Replaced by higher-quality copy] " + oldItem.Title,
		CreatorName:  oldItem.CreatorName,
	})
	if replacementID > 0 {
		_ = m.store.RepointDuplicates(ctx, oldItem.ID, replacementID)
	}
	if cleanup, err := m.store.DeleteItem(ctx, oldItem.ID); err == nil {
		m.cleanupFiles(cleanup)
	}
}

// RejectQueued rejects an item that waits for review. Unlike RejectItem, it
// leaves alone an item that was approved, or is being approved, in the
// meantime, and returns ErrDecided.
func (m *Manager) RejectQueued(ctx context.Context, itemID int64) error {
	claimed, err := m.claimItem(itemID)
	if err != nil {
		return err
	}
	if !claimed {
		return ErrDecided
	}
	defer m.clearActiveItem(itemID)
	item, err := m.store.GetItem(ctx, itemID)
	if err != nil {
		return err
	}
	if !item.Undecided() {
		return ErrDecided
	}
	return m.RejectItem(ctx, itemID)
}

// RejectItem tombstones the item in rejected_sources and deletes any local files.
func (m *Manager) RejectItem(ctx context.Context, itemID int64) error {
	cleanup, err := m.store.RejectItem(ctx, itemID)
	if err != nil {
		return err
	}
	m.cleanupFiles(cleanup)
	return nil
}

// DeleteItem deletes an item from the database and removes its local files.
// When rememberReject is true, the item is also tombstoned in rejected_sources.
func (m *Manager) DeleteItem(ctx context.Context, itemID int64, rememberReject bool) error {
	if rememberReject {
		return m.RejectItem(ctx, itemID)
	}
	cleanup, err := m.store.DeleteItem(ctx, itemID)
	if err != nil {
		return err
	}
	m.cleanupFiles(cleanup)
	return nil
}

// DeleteCreator removes a creator and deletes all local files belonging to its items.
func (m *Manager) DeleteCreator(ctx context.Context, creatorID int64) error {
	cleanups, err := m.store.DeleteCreator(ctx, creatorID)
	if err != nil {
		return err
	}
	for _, rc := range cleanups {
		m.cleanupFiles(rc)
	}
	return nil
}

func (m *Manager) enqueue(task workerTask) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("worker pool closed")
	}
	select {
	case m.tasks <- task:
		return nil
	default:
		return errors.New("worker queue is full; try again shortly")
	}
}

func (m *Manager) clearActiveSource(id int64) {
	m.mu.Lock()
	delete(m.activeSources, id)
	m.mu.Unlock()
}

// claimItem reserves an item for one decision at a time. It reports false when
// another decision or a download has it. clearActiveItem releases it.
func (m *Manager) claimItem(id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false, errors.New("worker pool is stopping")
	}
	if m.activeItems[id] {
		return false, nil
	}
	m.activeItems[id] = true
	return true, nil
}

func (m *Manager) clearActiveItem(id int64) {
	m.mu.Lock()
	delete(m.activeItems, id)
	m.mu.Unlock()
}

func (m *Manager) handleTask(ctx context.Context, task workerTask) {
	switch task.kind {
	case taskPullSource:
		defer m.clearActiveSource(task.sourceID)
		m.runPullSource(ctx, task.jobID, task.sourceID, task.fullRescan)
	case taskPullURL:
		m.runPullSingleURL(ctx, task)
	case taskDownloadItem:
		defer m.clearActiveItem(task.itemID)
		m.runDownloadItem(ctx, task.jobID, task.itemID, task.replaceItemID)
	case taskIndexLibrary:
		m.runIndexLibrary(ctx, task.jobID, task.includeSimilar)
	}
}

func (m *Manager) incrementalStopLimit() int {
	if m.incrementalStopPosts > 0 {
		return m.incrementalStopPosts
	}
	return defaultIncrementalStopPosts
}

// failedPosts counts the posts that a pull found but could not save.
type failedPosts struct {
	count int
	first string
}

func (f *failedPosts) add(entry DiscoveredEntry, err error) {
	f.count++
	if f.first == "" {
		f.first = fmt.Sprintf("%s: %v", entry.SourceURL, err)
	}
}

func (f *failedPosts) String() string {
	return fmt.Sprintf("%d item(s) could not be saved, the first being %s", f.count, f.first)
}

func (m *Manager) runPullSource(ctx context.Context, jobID, sourceID int64, fullRescan bool) {
	src, err := m.store.GetSource(ctx, sourceID)
	if err != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Source lookup failed", err.Error())
		return
	}
	targets := BuildPullTargets(src)
	if len(targets) == 0 {
		msg := "No pull targets enabled for source (enable videos, shorts, or images)"
		_ = m.store.MarkSourcePulled(ctx, sourceID, msg)
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, msg, msg)
		return
	}

	incremental := !fullRescan && src.LastPulledAt != "" && src.LastError == ""
	modeLabel := "full"
	if incremental {
		modeLabel = "incremental"
	}
	_ = m.store.StartJob(ctx, jobID, fmt.Sprintf("Pulling %s (%s, %s)", src.CreatorName, src.Label, modeLabel))
	extractor := ResolveExtractor(src)

	var (
		discovered          int
		skipped             int
		downloaded          int
		stoppedEarlyTargets int
		errs                []string
		failed              failedPosts
		addedThisJob        = make(map[string]bool)
		lastProgress        = time.Now()
	)

	for idx, target := range targets {
		if ctx.Err() != nil {
			_ = m.store.FinishJob(ctx, jobID, store.JobCancelled, discovered, skipped, downloaded, "Cancelled", ctx.Err().Error())
			return
		}
		targetTag := shortTargetLabel(target.URL)
		if len(targets) > 1 {
			_ = m.store.UpdateJobProgress(ctx, jobID, discovered, skipped, downloaded,
				fmt.Sprintf("Scanning %d/%d (%s) — %d queued, %d skipped", idx+1, len(targets), targetTag, discovered, skipped))
		}

		seenPostKeys := make(map[string]bool)
		knownPostStreak := 0
		stopLimit := m.incrementalStopLimit()

		onEntry := func(entry DiscoveredEntry) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !sourceAllowsMediaType(src, entry.MediaType) {
				return nil
			}
			res, inErr := m.ingestDiscovered(ctx, src, entry)
			if inErr != nil {
				m.logger.Warn("ingest entry failed", "source_id", sourceID, "item", entry.SourceItemID, "err", inErr)
				failed.add(entry, inErr)
				return nil
			}
			if res.skipped {
				skipped++
			}
			if res.added {
				discovered++
				addedThisJob[entry.SourceItemID] = true
				if entry.PostKey != "" {
					addedThisJob[entry.PostKey] = true
				}
			}
			if res.downloaded {
				downloaded++
			}

			totalSeen := discovered + skipped
			if totalSeen == 1 || totalSeen%5 == 0 || time.Since(lastProgress) >= 2*time.Second {
				lastProgress = time.Now()
				_ = m.store.UpdateJobProgress(ctx, jobID, discovered, skipped, downloaded,
					fmt.Sprintf("Pulling %s — %d queued, %d skipped, %d staged", targetTag, discovered, skipped, downloaded))
			}

			if incremental && !entry.Pinned {
				postKey := entry.PostKey
				if postKey == "" {
					postKey = entry.SourceItemID
				}
				if res.added {
					knownPostStreak = 0
					seenPostKeys[postKey] = true
				} else if res.alreadyTracked && !addedThisJob[entry.SourceItemID] && !addedThisJob[postKey] {
					if !seenPostKeys[postKey] {
						seenPostKeys[postKey] = true
						knownPostStreak++
						if knownPostStreak >= stopLimit {
							stoppedEarlyTargets++
							return ErrStopDiscovery
						}
					}
				}
			}
			return nil
		}

		var dErr error
		if extractor == store.ExtractorGalleryDL {
			dErr = StreamGalleryDL(ctx, m.cfg, src, target, onEntry)
		} else {
			dErr = StreamYTDLP(ctx, m.cfg, src, target, onEntry)
		}
		if ctx.Err() != nil {
			_ = m.store.FinishJob(ctx, jobID, store.JobCancelled, discovered, skipped, downloaded, "Cancelled", ctx.Err().Error())
			return
		}
		if dErr != nil {
			errs = append(errs, dErr.Error())
			m.logger.Warn("discover failed", "source_id", sourceID, "url", target.URL, "err", dErr)
		}
	}

	next := "The next pull checks every post again."
	sourceErr := strings.Join(errs, "; ")
	if failed.count > 0 {
		errs = append(errs, failed.String())
		if sourceErr == "" && src.LastError != "" {
			// This was already the second try. Without a limit, one broken post
			// would make every pull a full one.
			next = "Full Rescan tries the missing posts again."
		} else {
			sourceErr = strings.Join(errs, "; ")
		}
	}
	_ = m.store.MarkSourcePulled(ctx, sourceID, sourceErr)
	errSummary := strings.Join(errs, "; ")
	if len(errs) > 0 && discovered == 0 && skipped == 0 {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, discovered, skipped, downloaded, "Pull failed", errSummary)
		return
	}
	msg := fmt.Sprintf("Pull finished: %d queued, %d skipped, %d staged", discovered, skipped, downloaded)
	switch {
	case errSummary != "":
		msg = fmt.Sprintf("Pull incomplete: %d queued, %d skipped, %d staged. %s", discovered, skipped, downloaded, next)
	case stoppedEarlyTargets > 0:
		msg += " (caught up)"
	}
	_ = m.store.FinishJob(ctx, jobID, store.JobCompleted, discovered, skipped, downloaded, msg, errSummary)
}

func (m *Manager) runPullSingleURL(ctx context.Context, task workerTask) {
	creator, err := m.store.GetCreator(ctx, task.creatorID)
	if err != nil {
		_ = m.store.FinishJob(ctx, task.jobID, store.JobFailed, 0, 0, 0, "Creator not found", err.Error())
		return
	}
	platform := DetectPlatform(task.rawURL)
	norm := NormalizeSourceInput(platform, task.rawURL)
	syntheticSrc := store.Source{
		CreatorID:     creator.ID,
		CreatorName:   creator.Name,
		CreatorSlug:   creator.Slug,
		Platform:      platform,
		Label:         norm,
		InputURL:      norm,
		IncludeVideos: true,
		IncludeShorts: true,
		IncludeImages: true,
		StageVideos:   task.stageVideo,
		Extractor:     store.ExtractorAuto,
		Enabled:       true,
	}

	_ = m.store.StartJob(ctx, task.jobID, fmt.Sprintf("Pulling %s", norm))
	extractor := ResolveExtractor(syntheticSrc)
	targets := BuildPullTargets(syntheticSrc)
	if len(targets) == 0 {
		targets = []PullTarget{{URL: norm}}
	}

	discovered, skipped, downloaded := 0, 0, 0
	var errs []string
	var failed failedPosts
	lastProgress := time.Now()
	onEntry := func(entry DiscoveredEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		res, inErr := m.ingestDiscovered(ctx, syntheticSrc, entry)
		if inErr != nil {
			m.logger.Warn("ingest single url entry", "url", norm, "err", inErr)
			failed.add(entry, inErr)
			return nil
		}
		if res.skipped {
			skipped++
		}
		if res.added {
			discovered++
		}
		if res.downloaded {
			downloaded++
		}
		totalSeen := discovered + skipped
		if totalSeen == 1 || totalSeen%5 == 0 || time.Since(lastProgress) >= 2*time.Second {
			lastProgress = time.Now()
			_ = m.store.UpdateJobProgress(ctx, task.jobID, discovered, skipped, downloaded,
				fmt.Sprintf("Pulling %s — %d queued, %d skipped, %d staged", shortTargetLabel(norm), discovered, skipped, downloaded))
		}
		return nil
	}

	for _, target := range targets {
		if ctx.Err() != nil {
			_ = m.store.FinishJob(ctx, task.jobID, store.JobCancelled, discovered, skipped, downloaded, "Cancelled", ctx.Err().Error())
			return
		}
		var tErr error
		if extractor == store.ExtractorGalleryDL {
			tErr = StreamGalleryDL(ctx, m.cfg, syntheticSrc, target, onEntry)
		} else {
			tErr = StreamYTDLP(ctx, m.cfg, syntheticSrc, target, onEntry)
		}
		if tErr != nil {
			errs = append(errs, tErr.Error())
		}
	}
	if ctx.Err() != nil {
		_ = m.store.FinishJob(ctx, task.jobID, store.JobCancelled, discovered, skipped, downloaded, "Cancelled", ctx.Err().Error())
		return
	}
	if failed.count > 0 {
		errs = append(errs, failed.String())
	}
	errSummary := strings.Join(errs, "; ")
	if len(errs) > 0 && discovered == 0 && skipped == 0 {
		_ = m.store.FinishJob(ctx, task.jobID, store.JobFailed, 0, 0, 0, "URL pull failed", errSummary)
		return
	}
	outcome := "finished"
	if errSummary != "" {
		outcome = "incomplete"
	}
	_ = m.store.FinishJob(ctx, task.jobID, store.JobCompleted, discovered, skipped, downloaded,
		fmt.Sprintf("URL pull %s: %d queued, %d skipped, %d staged", outcome, discovered, skipped, downloaded), errSummary)
}

// ingestDiscovered applies rejection memory and the hybrid staging model:
//   - Rejected or already tracked items are skipped before downloading anything.
//   - Images are staged directly into MEDIA_DIR/staging/ on pull.
//   - Videos/Shorts cache only a lightweight thumbnail unless src.StageVideos is true.
func (m *Manager) ingestDiscovered(ctx context.Context, src store.Source, entry DiscoveredEntry) (ingestResult, error) {
	rejected, exists, err := m.store.IsRejectedOrTracked(ctx, entry.Platform, entry.SourceItemID, entry.SourceURL, entry.CanonicalURL)
	if err != nil {
		return ingestResult{}, err
	}
	if rejected || exists {
		return ingestResult{skipped: true, alreadyTracked: true}, nil
	}

	in := store.UpsertItemInput{
		CreatorID:       src.CreatorID,
		SourceID:        src.ID,
		Platform:        entry.Platform,
		SourceItemID:    entry.SourceItemID,
		SourceURL:       entry.SourceURL,
		CanonicalURL:    entry.CanonicalURL,
		Title:           entry.Title,
		Description:     entry.Description,
		MediaType:       entry.MediaType,
		PublishedAt:     entry.PublishedAt,
		RemoteMediaURL:  entry.RemoteMediaURL,
		Width:           entry.Width,
		Height:          entry.Height,
		DurationSeconds: entry.DurationSeconds,
	}

	downloaded := false
	switch {
	case entry.MediaType == store.MediaImage:
		// Hybrid model: download images immediately into staging so social CDN links never expire before triage.
		stagedRel, probeRes, dlErr := m.stageImage(ctx, src, entry)
		if dlErr != nil {
			return ingestResult{}, dlErr
		}
		in.StagedPath = stagedRel
		in.ThumbPath = stagedRel
		applyProbeToInput(&in, probeRes)
		if abs, rErr := media.ResolveContained(m.cfg.MediaDir, stagedRel); rErr == nil {
			in.ContentSHA256, in.PHash, _ = media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, abs, store.MediaImage, 0)
		}
		downloaded = true

	case src.StageVideos:
		// Per-source override: download full video upfront into staging.
		stagedRel, thumbRel, probeRes, dlErr := m.stageVideo(ctx, src, entry)
		if dlErr != nil {
			return ingestResult{}, dlErr
		}
		in.StagedPath = stagedRel
		in.ThumbPath = thumbRel
		applyProbeToInput(&in, probeRes)
		if abs, rErr := media.ResolveContained(m.cfg.MediaDir, stagedRel); rErr == nil {
			in.ContentSHA256, in.PHash, _ = media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, abs, entry.MediaType, in.DurationSeconds)
		}
		downloaded = true

	default:
		// Hybrid default for videos/shorts: cache thumbnail only; defer full video download until Approve.
		if entry.ThumbURL != "" {
			if thumbRel, tErr := m.cacheThumb(ctx, src.CreatorSlug, entry); tErr == nil {
				in.ThumbPath = thumbRel
				if abs, rErr := media.ResolveContained(m.cfg.MediaDir, thumbRel); rErr == nil {
					in.PHash, _ = media.ThumbPHash(ctx, m.cfg.FFmpegBin, abs)
				}
			} else {
				m.logger.Debug("thumbnail cache skipped", "item", entry.SourceItemID, "err", tErr)
			}
		}
	}

	// Cross-platform deduplication:
	// - Exact SHA-256 byte matches are auto-skipped and tombstoned so future pulls skip before downloading.
	// - Perceptual matches are queued with duplicate metadata for side-by-side review or bulk reject.
	if match, ok := m.matchDuplicate(ctx, 0, in.ContentSHA256, in.PHash, in.DurationSeconds); ok {
		if match.Exact {
			if in.StagedPath != "" {
				_ = media.RemoveRel(m.cfg.MediaDir, in.StagedPath)
			}
			if in.ThumbPath != "" && in.ThumbPath != in.StagedPath {
				_ = media.RemoveRel(m.cfg.MediaDir, in.ThumbPath)
			}
			_ = m.store.RecordRejectedSource(ctx, store.RejectedSource{
				Platform:        entry.Platform,
				SourceItemID:    entry.SourceItemID,
				SourceURL:       entry.SourceURL,
				CanonicalURL:    entry.CanonicalURL,
				Title:           "[Exact duplicate] " + entry.Title,
				CreatorName:     src.CreatorName,
				MediaType:       entry.MediaType,
				DurationSeconds: in.DurationSeconds,
			})
			return ingestResult{skipped: true}, nil
		}
		in.DupOfItemID = match.ItemID
		in.DupOfRejectedID = match.RejectedID
		in.DupScore = match.Score
		in.DupReason = match.Reason
	}

	_, created, err := m.store.InsertPendingItem(ctx, in)
	if err != nil {
		if in.StagedPath != "" {
			_ = media.RemoveRel(m.cfg.MediaDir, in.StagedPath)
		}
		if in.ThumbPath != "" && in.ThumbPath != in.StagedPath {
			_ = media.RemoveRel(m.cfg.MediaDir, in.ThumbPath)
		}
		return ingestResult{}, err
	}
	if !created {
		if in.StagedPath != "" {
			_ = media.RemoveRel(m.cfg.MediaDir, in.StagedPath)
		}
		return ingestResult{skipped: true, alreadyTracked: true}, nil
	}
	return ingestResult{added: true, downloaded: downloaded}, nil
}

func shortTargetLabel(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return u.Host
	}
	return u.Host + p
}

func (m *Manager) runDownloadItem(ctx context.Context, jobID, itemID, replaceItemID int64) {
	item, err := m.store.GetItem(ctx, itemID)
	if err != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Item not found", err.Error())
		return
	}
	_ = m.store.StartJob(ctx, jobID, fmt.Sprintf("Downloading %s", item.Title))

	src := m.itemSource(ctx, item)

	tmpDir, err := os.MkdirTemp(filepath.Join(m.cfg.MediaDir, "tmp"), "sift-approve-*")
	if err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Temp dir creation failed", err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	downloadedPath, downloadedThumb, dlErr := m.downloadApprovedMedia(ctx, src, item, tmpDir)
	if dlErr != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, dlErr.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Download failed", dlErr.Error())
		return
	}

	if _, err := m.finalizeLocalFile(ctx, item, downloadedPath, downloadedThumb, nil, false); err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Finalize failed", err.Error())
		return
	}
	if replaceItemID > 0 {
		if oldItem, err := m.store.GetItem(ctx, replaceItemID); err == nil {
			m.retireReplacedItem(ctx, oldItem, itemID)
		}
	}
	_ = m.store.FinishJob(ctx, jobID, store.JobCompleted, 0, 0, 1, fmt.Sprintf("Approved and downloaded %s", item.Title), "")
}

// itemSource returns the source an item came from, or what is known of it when
// the source was deleted.
func (m *Manager) itemSource(ctx context.Context, item store.Item) store.Source {
	if item.SourceID > 0 {
		if src, err := m.store.GetSource(ctx, item.SourceID); err == nil {
			return src
		}
	}
	return store.Source{Platform: item.Platform, CreatorID: item.CreatorID, CreatorSlug: item.CreatorSlug}
}

// videoPageURL returns the address yt-dlp takes for a video.
func videoPageURL(item store.Item) string {
	if after, ok := strings.CutPrefix(item.RemoteMediaURL, "ytdl:"); ok {
		return firstNonEmpty(after, item.SourceURL)
	}
	return firstNonEmpty(item.SourceURL, item.RemoteMediaURL)
}

var errLinkExpired = errors.New("the link to this file expired and its post gave no new one")

// freshMediaURL looks an item's post up again for a new link to the item's own
// file, since such links expire while an item waits. It returns "" if there is
// none.
func (m *Manager) freshMediaURL(ctx context.Context, src store.Source, item store.Item) string {
	if ResolveExtractor(src) != store.ExtractorGalleryDL || item.SourceURL == "" {
		return ""
	}
	entries, _ := DiscoverGalleryDL(ctx, m.cfg, src, PullTarget{URL: item.SourceURL})
	for _, e := range entries {
		if e.SourceItemID == item.SourceItemID && !strings.HasPrefix(e.RemoteMediaURL, "ytdl:") {
			return e.RemoteMediaURL
		}
	}
	return ""
}

// laterInPost reports whether an item is the second or a later file of its
// post. The post's address then leads to a different file.
func laterInPost(item store.Item) bool {
	return strings.Contains(item.CanonicalURL, "#")
}

func (m *Manager) downloadApprovedMedia(ctx context.Context, src store.Source, item store.Item, tmpDir string) (string, string, error) {
	if item.MediaType == store.MediaImage {
		if item.RemoteMediaURL != "" && !strings.HasPrefix(item.RemoteMediaURL, "ytdl:") {
			ext := extFromURLOrDefault(item.RemoteMediaURL, "jpg")
			dst := filepath.Join(tmpDir, media.SafeFilename(item.SourceItemID)+"."+ext)
			if _, err := DownloadDirect(ctx, m.httpClient, item.RemoteMediaURL, dst, item.SourceURL, maxImageBytes); err == nil {
				return dst, "", nil
			}
		}
		if fresh := m.freshMediaURL(ctx, src, item); fresh != "" {
			ext := extFromURLOrDefault(fresh, "jpg")
			dst := filepath.Join(tmpDir, media.SafeFilename(item.SourceItemID)+"."+ext)
			if _, err := DownloadDirect(ctx, m.httpClient, fresh, dst, item.SourceURL, maxImageBytes); err == nil {
				return dst, "", nil
			}
		}
		return DownloadMediaGalleryDL(ctx, m.cfg, src, item.SourceURL, tmpDir)
	}

	// If gallery-dl discovered a direct CDN video URL (for example video.twimg.com),
	// download it directly first to avoid redundant API hits and rate limits.
	if isDirectVideoURL(item.RemoteMediaURL, item.SourceURL) {
		ext := extFromURLOrDefault(item.RemoteMediaURL, "mp4")
		dst := filepath.Join(tmpDir, media.SafeFilename(item.SourceItemID)+"."+ext)
		if _, dErr := DownloadDirect(ctx, m.httpClient, item.RemoteMediaURL, dst, item.SourceURL, maxVideoBytes); dErr == nil {
			return dst, "", nil
		}
		if fresh := m.freshMediaURL(ctx, src, item); fresh != "" {
			if _, dErr := DownloadDirect(ctx, m.httpClient, fresh, dst, item.SourceURL, maxVideoBytes); dErr == nil {
				return dst, "", nil
			}
		}
		if laterInPost(item) {
			return "", "", errLinkExpired
		}
	}

	// Video or Short: use yt-dlp (supports format caps, audio/video muxing, cookies).
	if p, t, err := DownloadVideoYTDLP(ctx, m.cfg, src, videoPageURL(item), tmpDir); err == nil {
		return p, t, nil
	} else {
		if ResolveExtractor(src) == store.ExtractorGalleryDL {
			if p2, t2, gErr := DownloadMediaGalleryDL(ctx, m.cfg, src, item.SourceURL, tmpDir); gErr == nil {
				return p2, t2, nil
			}
		}
		return "", "", err
	}
}

func (m *Manager) finalizeLocalFile(ctx context.Context, item store.Item, srcAbsPath, extraThumbAbs string, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	ext := strings.TrimPrefix(filepath.Ext(srcAbsPath), ".")
	libRel := media.LibraryRelPath(item.CreatorSlug, item.Platform, item.MediaType, item.PublishedAt, item.SourceItemID, item.Title, ext)
	libAbs, err := media.ResolveContained(m.cfg.MediaDir, libRel)
	if err != nil {
		return store.Item{}, err
	}
	if err := media.MoveFile(srcAbsPath, libAbs); err != nil {
		return store.Item{}, fmt.Errorf("move to library: %w", err)
	}

	probeRes := media.Probe(ctx, m.cfg.FFprobeBin, libAbs)
	dur := probeRes.DurationSeconds
	if dur <= 0 {
		dur = item.DurationSeconds
	}
	shaHex := item.ContentSHA256
	phash := item.PHash
	// Always compute full video/image fingerprints on the finalized library file
	// so hybrid videos upgrade from thumbnail-only "t:" to 4-frame "v4:" + SHA-256.
	if shaHex == "" || phash == "" || (item.MediaType != store.MediaImage && strings.HasPrefix(phash, "t:")) {
		if s, p, fpErr := media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, libAbs, item.MediaType, dur); fpErr == nil {
			if s != "" {
				shaHex = s
			}
			if p != "" {
				phash = p
			}
		}
	}

	thumbRel := item.ThumbPath
	// If the item is an image and previously used staged_path as thumb, point thumb_path to library_path.
	if item.MediaType == store.MediaImage {
		thumbRel = libRel
	} else {
		// Ensure video has a persistent thumbnail under thumbs/.
		hasThumb := false
		if thumbRel != "" {
			if tAbs, tErr := media.ResolveContained(m.cfg.MediaDir, thumbRel); tErr == nil {
				if _, sErr := os.Stat(tAbs); sErr == nil {
					hasThumb = true
				}
			}
		}
		if !hasThumb && extraThumbAbs != "" {
			tExt := strings.TrimPrefix(filepath.Ext(extraThumbAbs), ".")
			targetRel := media.ThumbRelPath(item.CreatorSlug, item.Platform, item.SourceItemID, tExt)
			if targetAbs, tErr := media.ResolveContained(m.cfg.MediaDir, targetRel); tErr == nil {
				if mvErr := media.MoveFile(extraThumbAbs, targetAbs); mvErr == nil {
					thumbRel = targetRel
					hasThumb = true
				}
			}
		}
		if !hasThumb {
			targetRel := media.ThumbRelPath(item.CreatorSlug, item.Platform, item.SourceItemID, "jpg")
			if targetAbs, tErr := media.ResolveContained(m.cfg.MediaDir, targetRel); tErr == nil {
				if fErr := media.MakeVideoThumb(ctx, m.cfg.FFmpegBin, libAbs, targetAbs); fErr == nil {
					thumbRel = targetRel
				}
			}
		}
	}

	if err := m.store.MarkItemApproved(
		ctx, item.ID, libRel, thumbRel,
		probeRes.Width, probeRes.Height, probeRes.DurationSeconds,
		probeRes.FileSize, probeRes.MimeType,
		shaHex, phash,
		categoryIDs, replaceCats,
	); err != nil {
		return store.Item{}, err
	}

	return m.store.GetItem(ctx, item.ID)
}

func (m *Manager) stageImage(ctx context.Context, src store.Source, entry DiscoveredEntry) (string, media.ProbeResult, error) {
	ext := entry.Ext
	if ext == "" {
		ext = extFromURLOrDefault(entry.RemoteMediaURL, "jpg")
	}
	rel := media.StagedRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, ext)
	abs, err := media.ResolveContained(m.cfg.MediaDir, rel)
	if err != nil {
		return "", media.ProbeResult{}, err
	}

	if entry.RemoteMediaURL != "" {
		if _, err := DownloadDirect(ctx, m.httpClient, entry.RemoteMediaURL, abs, entry.SourceURL, maxImageBytes); err == nil {
			return rel, media.Probe(ctx, m.cfg.FFprobeBin, abs), nil
		}
	}

	// Fallback to gallery-dl download when direct image URL requires cookies/headers.
	tmpDir, err := os.MkdirTemp(filepath.Join(m.cfg.MediaDir, "tmp"), "sift-img-*")
	if err != nil {
		return "", media.ProbeResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	p, _, err := DownloadMediaGalleryDL(ctx, m.cfg, src, entry.SourceURL, tmpDir)
	if err != nil {
		return "", media.ProbeResult{}, err
	}
	realExt := strings.TrimPrefix(filepath.Ext(p), ".")
	if realExt != "" {
		rel = media.StagedRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, realExt)
		abs, err = media.ResolveContained(m.cfg.MediaDir, rel)
		if err != nil {
			return "", media.ProbeResult{}, err
		}
	}
	if err := media.MoveFile(p, abs); err != nil {
		return "", media.ProbeResult{}, err
	}
	return rel, media.Probe(ctx, m.cfg.FFprobeBin, abs), nil
}

func (m *Manager) stageVideo(ctx context.Context, src store.Source, entry DiscoveredEntry) (string, string, media.ProbeResult, error) {
	tmpDir, err := os.MkdirTemp(filepath.Join(m.cfg.MediaDir, "tmp"), "sift-vid-*")
	if err != nil {
		return "", "", media.ProbeResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var p, t string
	if isDirectVideoURL(entry.RemoteMediaURL, entry.SourceURL) {
		ext := entry.Ext
		if ext == "" {
			ext = extFromURLOrDefault(entry.RemoteMediaURL, "mp4")
		}
		dst := filepath.Join(tmpDir, media.SafeFilename(entry.SourceItemID)+"."+ext)
		if _, dErr := DownloadDirect(ctx, m.httpClient, entry.RemoteMediaURL, dst, entry.SourceURL, maxVideoBytes); dErr == nil {
			p = dst
		}
	}
	if p == "" {
		dlURL := firstNonEmpty(entry.SourceURL, strings.TrimPrefix(entry.RemoteMediaURL, "ytdl:"))
		p, t, err = DownloadVideoYTDLP(ctx, m.cfg, src, dlURL, tmpDir)
		if err != nil {
			if ResolveExtractor(src) == store.ExtractorGalleryDL {
				if p2, t2, gErr := DownloadMediaGalleryDL(ctx, m.cfg, src, entry.SourceURL, tmpDir); gErr == nil {
					p, t, err = p2, t2, nil
				}
			}
			if err != nil {
				return "", "", media.ProbeResult{}, err
			}
		}
	}

	ext := strings.TrimPrefix(filepath.Ext(p), ".")
	stagedRel := media.StagedRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, ext)
	stagedAbs, err := media.ResolveContained(m.cfg.MediaDir, stagedRel)
	if err != nil {
		return "", "", media.ProbeResult{}, err
	}
	if err := media.MoveFile(p, stagedAbs); err != nil {
		return "", "", media.ProbeResult{}, err
	}

	var thumbRel string
	if t != "" {
		tExt := strings.TrimPrefix(filepath.Ext(t), ".")
		candRel := media.ThumbRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, tExt)
		if candAbs, tErr := media.ResolveContained(m.cfg.MediaDir, candRel); tErr == nil {
			if mvErr := media.MoveFile(t, candAbs); mvErr == nil {
				thumbRel = candRel
			}
		}
	}
	if thumbRel == "" {
		candRel := media.ThumbRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, "jpg")
		if candAbs, tErr := media.ResolveContained(m.cfg.MediaDir, candRel); tErr == nil {
			if fErr := media.MakeVideoThumb(ctx, m.cfg.FFmpegBin, stagedAbs, candAbs); fErr == nil {
				thumbRel = candRel
			}
		}
	}

	return stagedRel, thumbRel, media.Probe(ctx, m.cfg.FFprobeBin, stagedAbs), nil
}

func (m *Manager) cacheThumb(ctx context.Context, creatorSlug string, entry DiscoveredEntry) (string, error) {
	ext := extFromURLOrDefault(entry.ThumbURL, "jpg")
	if !media.IsSupportedImageExt(ext) {
		ext = "jpg"
	}
	rel := media.ThumbRelPath(creatorSlug, entry.Platform, entry.SourceItemID, ext)
	abs, err := media.ResolveContained(m.cfg.MediaDir, rel)
	if err != nil {
		return "", err
	}
	if _, err := DownloadDirect(ctx, m.httpClient, entry.ThumbURL, abs, entry.SourceURL, maxThumbBytes); err != nil {
		return "", err
	}
	return rel, nil
}

func (m *Manager) cleanupFiles(rc store.RejectCleanup) {
	for _, rel := range []string{rc.StagedPath, rc.LibraryPath, rc.ThumbPath} {
		if rel == "" {
			continue
		}
		if err := media.RemoveRel(m.cfg.MediaDir, rel); err != nil {
			m.logger.Warn("remove media file", "path", rel, "err", err)
		}
	}
}

func sourceAllowsMediaType(src store.Source, mediaType string) bool {
	switch mediaType {
	case store.MediaVideo:
		return src.IncludeVideos
	case store.MediaShort:
		return src.IncludeShorts
	case store.MediaImage:
		return src.IncludeImages
	default:
		return true
	}
}

func applyProbeToInput(in *store.UpsertItemInput, pr media.ProbeResult) {
	if pr.Width > 0 {
		in.Width = pr.Width
	}
	if pr.Height > 0 {
		in.Height = pr.Height
	}
	if pr.DurationSeconds > 0 {
		in.DurationSeconds = pr.DurationSeconds
	}
	if pr.FileSize > 0 {
		in.FileSize = pr.FileSize
	}
	if pr.MimeType != "" {
		in.MimeType = pr.MimeType
	}
}

func isDirectVideoURL(remoteURL, sourceURL string) bool {
	if remoteURL == "" || remoteURL == sourceURL || strings.HasPrefix(remoteURL, "ytdl:") {
		return false
	}
	u, err := url.Parse(remoteURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return media.IsSupportedVideoExt(path.Ext(u.Path))
}

func extFromURLOrDefault(rawURL, fallback string) string {
	if u, err := url.Parse(rawURL); err == nil {
		if ext := strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), ".")); ext != "" && len(ext) <= 5 {
			return ext
		}
	}
	return fallback
}
