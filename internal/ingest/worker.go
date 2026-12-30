package ingest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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

	wg sync.WaitGroup

	mu            sync.Mutex
	tasks         []workerTask // waiting for a worker, oldest first
	wake          *sync.Cond   // on mu, for workers without a task
	activeSources map[int64]bool
	activeItems   map[int64]bool
	ingesting     map[string]chan struct{} // by platform and item ID, closed once saved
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
	m := &Manager{
		store:           st,
		cfg:             cfg,
		logger:          logger,
		httpClient:      &http.Client{Timeout: 60 * time.Second},
		activeSources:   make(map[int64]bool),
		activeItems:     make(map[int64]bool),
		ingesting:       make(map[string]chan struct{}),
		previewCache:    make(map[string]cachedPreview),
		previewInflight: make(map[string]chan struct{}),
	}
	m.wake = sync.NewCond(&m.mu)
	return m
}

// Start launches the background worker goroutines until ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	context.AfterFunc(ctx, m.wakeWorkers)
	for range max(1, m.cfg.Workers) {
		m.wg.Go(func() {
			for {
				task, ok := m.nextTask(ctx)
				if !ok {
					return
				}
				m.handleTask(ctx, task)
			}
		})
	}
}

// Stop stops accepting tasks and waits for the workers to finish those they
// have, unless their context ended.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.wakeWorkers()
	m.wg.Wait()
}

// wakeWorkers has the workers without a task check whether to stop.
func (m *Manager) wakeWorkers() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wake.Broadcast()
}

// nextTask waits for a task. It returns false once the worker should stop.
func (m *Manager) nextTask(ctx context.Context) (workerTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.tasks) == 0 && !m.closed && ctx.Err() == nil {
		m.wake.Wait()
	}
	if len(m.tasks) == 0 || ctx.Err() != nil {
		return workerTask{}, false
	}
	task := m.tasks[0]
	m.tasks = m.tasks[1:]
	return task, true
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
// If a staged media file already exists on disk (all images and pre-staged videos,
// but not a ZIP file),
// it moves atomically into the approved library immediately.
// Otherwise (hybrid deferred video), it marks the item downloading and dispatches
// a background download job.
func (m *Manager) ApproveItem(ctx context.Context, itemID int64, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	if err := m.claimItems(itemID); err != nil {
		return store.Item{}, err
	}
	item, err := m.store.GetItem(ctx, itemID)
	if err == nil && (item.Status == store.StatusApproved || item.Status == store.StatusRejected) {
		err = ErrDecided
	}
	if err != nil {
		m.releaseItems(itemID)
		return store.Item{}, err
	}
	return m.approveClaimed(ctx, item, 0, categoryIDs, replaceCats)
}

// approveClaimed is ApproveItem for an item the caller has claimed, along with
// the one it replaces, if any, which is removed in the end. It releases them, or
// leaves that to the download.
func (m *Manager) approveClaimed(ctx context.Context, item store.Item, replaces int64, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	downloading := false
	defer func() {
		if !downloading {
			m.releaseItems(item.ID, replaces)
		}
	}()

	// Fast path: media is already staged locally. A web page that sift 0.11.2
	// staged for an expired link doesn't count, so that the item gets its file.
	// A ZIP file fails below.
	if item.StagedPath != "" && filepath.Ext(item.StagedPath) != ".zip" {
		if staged, err := media.ResolveContained(m.cfg.MediaDir, item.StagedPath); err == nil {
			if _, err := os.Stat(staged); err == nil && !savedNotMedia(staged) {
				approved, err := m.finalizeLocalFile(ctx, item, staged, "", categoryIDs, replaceCats)
				if err == nil {
					m.retireReplaced(ctx, replaces, item.ID)
				}
				return approved, err
			}
		}
	}

	// Deferred download path (hybrid videos or retry after failure).
	ctx = context.WithoutCancel(ctx) // an item that is marked needs its download
	if err := m.store.MarkItemDownloading(ctx, item.ID, categoryIDs, replaceCats); err != nil {
		return store.Item{}, err
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindDownload, item.CreatorID, item.SourceID, item.ID, fmt.Sprintf("Download %s", item.Title))
	if err != nil {
		_ = m.store.MarkItemFailed(ctx, item.ID, err.Error())
		return store.Item{}, err
	}
	if err := m.enqueue(workerTask{kind: taskDownloadItem, jobID: jobID, itemID: item.ID, replaceItemID: replaces}); err != nil {
		_ = m.store.MarkItemFailed(ctx, item.ID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue download", err.Error())
		return store.Item{}, err
	}
	downloading = true
	return m.store.GetItem(ctx, item.ID)
}

// ResumeDownloads queues the downloads a previous run did not finish. One that
// would have replaced a duplicate leaves both copies to be decided on again.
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

// retireReplaced removes the item that itemID replaces, if there is one.
func (m *Manager) retireReplaced(ctx context.Context, replaced, itemID int64) {
	if replaced <= 0 {
		return
	}
	if old, err := m.store.GetItem(ctx, replaced); err == nil {
		m.retireReplacedItem(ctx, old, itemID)
	}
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
		MediaType:    oldItem.MediaType, DurationSeconds: oldItem.DurationSeconds,
		CreatorID: oldItem.CreatorID, SourceID: oldItem.SourceID, RemoteMediaURL: oldItem.RemoteMediaURL,
	})
	if replacementID > 0 {
		_ = m.store.RepointDuplicates(ctx, oldItem.ID, replacementID)
	}
	if cleanup, err := m.store.DeleteItem(ctx, oldItem.ID); err == nil {
		m.cleanupFiles(ctx, cleanup)
	}
}

// RejectQueued rejects an item that waits for review. Unlike RejectItem, it
// leaves alone an item that was approved, or is being approved, in the
// meantime, and returns ErrDecided.
func (m *Manager) RejectQueued(ctx context.Context, itemID int64) error {
	if err := m.claimItems(itemID); err != nil {
		return err
	}
	defer m.releaseItems(itemID)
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
	m.cleanupFiles(ctx, cleanup)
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
	m.cleanupFiles(ctx, cleanup)
	return nil
}

// DeleteCreator removes a creator and deletes all local files belonging to its items.
func (m *Manager) DeleteCreator(ctx context.Context, creatorID int64) error {
	cleanups, err := m.store.DeleteCreator(ctx, creatorID)
	if err != nil {
		return err
	}
	for _, rc := range cleanups {
		m.cleanupFiles(ctx, rc)
	}
	return nil
}

// enqueue leaves a task to the workers. Any number can wait: each is only a few
// words, and what could not wait would have to fail.
func (m *Manager) enqueue(task workerTask) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("worker pool closed")
	}
	m.tasks = append(m.tasks, task)
	m.wake.Signal()
	return nil
}

func (m *Manager) clearActiveSource(id int64) {
	m.mu.Lock()
	delete(m.activeSources, id)
	m.mu.Unlock()
}

// claimItems reserves items for one decision at a time. It returns ErrDecided,
// and reserves none, if another decision or a download has one of them.
func (m *Manager) claimItems(ids ...int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("worker pool is stopping")
	}
	for _, id := range ids {
		if m.activeItems[id] {
			return ErrDecided
		}
	}
	for _, id := range ids {
		m.activeItems[id] = true
	}
	return nil
}

// PairHeld reports whether an item of a pair is being decided on or downloaded,
// here or as part of another pair. Nothing can be decided about it until then.
func (m *Manager) PairHeld(pair store.DuplicatePair) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return pair.LeftItem != nil && m.activeItems[pair.LeftItem.ID] || pair.RightItem != nil && m.activeItems[pair.RightItem.ID]
}

func (m *Manager) releaseItems(ids ...int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.activeItems, id)
	}
}

func (m *Manager) handleTask(ctx context.Context, task workerTask) {
	switch task.kind {
	case taskPullSource:
		defer m.clearActiveSource(task.sourceID)
		m.runPullSource(ctx, task.jobID, task.sourceID, task.fullRescan)
	case taskPullURL:
		m.runPullSingleURL(ctx, task)
	case taskDownloadItem:
		defer m.releaseItems(task.itemID, task.replaceItemID)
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
	retry bool // some of them failed for the first time
}

func (f *failedPosts) add(entry DiscoveredEntry, err error, firstTime bool) {
	f.count++
	f.retry = f.retry || firstTime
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
		_ = m.store.MarkSourcePulled(ctx, src, msg)
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, msg, msg)
		return
	}

	if err := ResolveCookies(m.cfg, src).missingProfile(); err != nil {
		_ = m.store.MarkSourcePulled(ctx, src, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "No cookies", err.Error())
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
				if ctx.Err() != nil {
					return ctx.Err()
				}
				m.logger.Warn("ingest entry failed", "source_id", sourceID, "item", entry.SourceItemID, "err", inErr)
				firstTime, err := m.store.RecordFailedPost(ctx, sourceID, entry.SourceItemID)
				if err != nil {
					return err
				}
				failed.add(entry, inErr, firstTime)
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
					}
					if knownPostStreak >= stopLimit && !entry.More {
						stoppedEarlyTargets++
						return ErrStopDiscovery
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
			if !slices.Contains(errs, dErr.Error()) { // each page of a site says so if the login is missing
				errs = append(errs, dErr.Error())
			}
			m.logger.Warn("discover failed", "source_id", sourceID, "url", target.URL, "err", dErr)
		}
	}

	next := "The next pull checks every post again."
	sourceErr := strings.Join(errs, "; ")
	if failed.count > 0 {
		errs = append(errs, failed.String())
		// Each post gets one more try. Otherwise, one that stays broken would make
		// every pull a full one.
		if failed.retry {
			sourceErr = strings.Join(errs, "; ")
		} else if sourceErr == "" {
			next = "Full Rescan tries the missing posts again."
		}
	}
	_ = m.store.MarkSourcePulled(ctx, src, sourceErr)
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

	if err := ResolveCookies(m.cfg, syntheticSrc).missingProfile(); err != nil {
		_ = m.store.FinishJob(ctx, task.jobID, store.JobFailed, 0, 0, 0, "No cookies", err.Error())
		return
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
			failed.add(entry, inErr, true)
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
//   - Videos/Shorts cache only a lightweight thumbnail unless src.StageVideos is true
//     or the video has to be made first, as for animations.
func (m *Manager) ingestDiscovered(ctx context.Context, src store.Source, entry DiscoveredEntry) (ingestResult, error) {
	// Two pulls can meet the same post, and would use the same file for it.
	key, saved := entry.Platform+" "+entry.SourceItemID, make(chan struct{})
	for {
		m.mu.Lock()
		other := m.ingesting[key]
		if other == nil {
			m.ingesting[key] = saved
		}
		m.mu.Unlock()
		if other == nil {
			break
		}
		select {
		case <-other:
		case <-ctx.Done():
			return ingestResult{}, ctx.Err()
		}
	}
	defer func() {
		m.mu.Lock()
		delete(m.ingesting, key)
		m.mu.Unlock()
		close(saved)
	}()

	known, err := m.isKnown(ctx, src, entry)
	if err != nil {
		return ingestResult{}, err
	}
	if known {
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
		SharesAddress:   entry.VideoID != "",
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

	case src.StageVideos, isAnimation(entry.item()):
		// Per-source override: download full video upfront into staging. An animation
		// always is, as nothing can show it before gallery-dl made a video of it.
		staged, probeRes, dlErr := m.stageVideo(ctx, src, entry)
		if dlErr != nil {
			return ingestResult{}, dlErr
		}
		stagedRel := staged.Path
		in.StagedPath = stagedRel
		in.ThumbPath = staged.Thumb
		in.PublishedAt = publishedAt(entry.Platform, entry.PublishedAt, staged.PublishedAt)
		applyProbeToInput(&in, probeRes)
		if abs, rErr := media.ResolveContained(m.cfg.MediaDir, stagedRel); rErr == nil {
			in.ContentSHA256, in.PHash, _ = media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, abs, entry.MediaType, in.DurationSeconds)
		}
		downloaded = true

	default:
		// Hybrid default for videos/shorts: cache thumbnail only; defer full video download until Approve.
		if thumbRel, tErr := m.cacheThumb(ctx, src, entry); tErr == nil {
			in.ThumbPath = thumbRel
			if abs, rErr := media.ResolveContained(m.cfg.MediaDir, thumbRel); rErr == nil {
				in.PHash, _ = media.ThumbPHash(ctx, m.cfg.FFmpegBin, abs)
			}
		} else {
			m.logger.Debug("thumbnail cache skipped", "item", entry.SourceItemID, "err", tErr)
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
				CreatorID:       src.CreatorID,
				SourceID:        src.ID,
				RemoteMediaURL:  entry.RemoteMediaURL,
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

// isKnown reports whether an entry was saved or rejected before, under the ID it
// has now, one that an older version gave it, or the same address.
func (m *Manager) isKnown(ctx context.Context, src store.Source, entry DiscoveredEntry) (bool, error) {
	if len(entry.Files) > 0 {
		if known, err := m.isKnownVideo(ctx, src, entry); known || err != nil {
			return known, err
		}
	}
	source, canonical := entry.SourceURL, entry.CanonicalURL
	if entry.VideoID != "" {
		source, canonical = "", "" // others can have had the same place on the page
	}
	rejected, exists, err := m.store.IsRejectedOrTracked(ctx, entry.Platform, entry.SourceItemID, source, canonical)
	if err != nil || rejected || exists {
		return err == nil, err
	}
	for _, old := range entry.oldIDs() {
		origins, err := m.store.Origins(ctx, entry.Platform, old)
		if err != nil {
			return false, err
		}
		hasSite := strings.HasPrefix(old, entry.Site+" ")
		if slices.ContainsFunc(origins, func(saved store.Origin) bool {
			return entry.hasFile(saved.File) && (hasSite || sameSite(saved, entry, src.InputURL))
		}) {
			return true, nil
		}
	}
	if entry.OldFile != "" {
		return m.readdress(ctx, entry)
	}
	isLink := entry.Number == 0 && len(entry.Files) == 0 && CanonicalizeURL(entry.Platform, strings.TrimPrefix(entry.RemoteMediaURL, "ytdl:")) == entry.CanonicalURL
	if entry.VideoID == "" && !isLink {
		return false, nil
	}
	saved, err := m.store.ItemsAt(ctx, entry.CanonicalURL)
	return slices.ContainsFunc(saved, func(item store.Item) bool {
		if isLink {
			_, file := readPageLink(item, "file") // one of the videos that the link leads to
			return file != ""
		}
		return item.CanonicalURL == entry.CanonicalURL && entry.mayBe(item)
	}), err
}

// isKnownVideo is the part of isKnown for a video that has no ID, but a file to
// know it by. An item that only had the position of the video gets its file if
// that lasts, so that it is still known when others are added to the page.
func (m *Manager) isKnownVideo(ctx context.Context, src store.Source, entry DiscoveredEntry) (bool, error) {
	saved, err := m.store.ItemsAt(ctx, CanonicalizeURL(entry.Platform, entry.SourceURL))
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(saved, func(item store.Item) bool { return entry.hasVideo(videoFile(item)) })
	hasFile := i >= 0
	if !hasFile {
		i = slices.IndexFunc(saved, entry.isVideo)
	}
	if i < 0 {
		return false, nil
	}
	// The item of another source can be a link to the page, and keeps its address.
	item := saved[i]
	now := item
	if entry.Number != 0 && (item.SourceID == src.ID || item.SourceID == 0) {
		now.CanonicalURL = entry.CanonicalURL
	}
	_, file := readPageLink(entry.item(), "file")
	_, byYTDLP := videoIDs(item) // what gallery-dl named has a file of its own
	if file != "" && byYTDLP && (!hasFile || now.CanonicalURL != item.CanonicalURL) {
		now.RemoteMediaURL = entry.RemoteMediaURL
		err = m.store.SetAddress(ctx, item, now)
	}
	return true, err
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

	file, dlErr := m.downloadApprovedMedia(ctx, src, item, tmpDir)
	if dlErr != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, dlErr.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Download failed", dlErr.Error())
		return
	}

	if date := publishedAt(item.Platform, item.PublishedAt, file.PublishedAt); date != item.PublishedAt {
		item.PublishedAt = date
		err = m.store.SetPublishedAt(ctx, item.ID, date)
	}
	if err == nil {
		_, err = m.finalizeLocalFile(ctx, item, file.Path, file.Thumb, nil, false)
	}
	if err != nil {
		_ = m.store.MarkItemFailed(ctx, itemID, err.Error())
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Finalize failed", err.Error())
		return
	}
	if item.StagedPath != "" { // the web page that approveClaimed didn't take
		_ = media.RemoveRel(m.cfg.MediaDir, item.StagedPath)
	}
	ctx = context.WithoutCancel(ctx) // the item is approved, so its copy has to go
	m.retireReplaced(ctx, replaceItemID, itemID)
	_ = m.store.FinishJob(ctx, jobID, store.JobCompleted, 0, 0, 1, fmt.Sprintf("Approved and downloaded %s", item.Title), "")
}

// publishedAt picks between the date in a listing and the one that came with the
// download. Only YouTube's listings are estimates. Elsewhere the download can be
// a video that the post links to, or a file with just the date of its upload.
func publishedAt(platform, listed, downloaded string) string {
	if platform == store.PlatformYouTube {
		return firstNonEmpty(downloaded, listed)
	}
	return firstNonEmpty(listed, downloaded)
}

// readdress looks for the entry among what older versions saved without its post,
// and gives that the ID and the addresses it has now. Its link may have expired.
func (m *Manager) readdress(ctx context.Context, entry DiscoveredEntry) (found bool, err error) {
	oldID, itemID, err := m.store.SavedFile(ctx, entry.Platform, entry.OldFile)
	if err != nil || oldID == "" {
		return false, err
	}
	if itemID > 0 {
		if err := m.claimItems(itemID); err != nil {
			return true, errors.New("it is being downloaded or decided on, so the next pull updates its links")
		}
		defer m.releaseItems(itemID)
	}
	return true, m.store.SetAddress(ctx, store.Item{Platform: entry.Platform, SourceItemID: oldID}, entry.item())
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

// fileInPost returns what tells an item apart from other files at the address of
// its post: its number, or DiscoveredEntry.File. The first file has nothing.
func fileInPost(item store.Item) string {
	file, ok := strings.CutPrefix(item.CanonicalURL, CanonicalizeURL(item.Platform, item.SourceURL)+"#")
	if !ok {
		return ""
	}
	return file
}

// fileNumber returns which file of its post an item is, counting from 1. It
// returns 0 if the site doesn't say.
func fileNumber(item store.Item) int {
	file := fileInPost(item)
	if file == "" {
		return 1
	}
	n, _ := strconv.Atoi(file)
	return n
}

// videoToOpen returns what yt-dlp has to open for an item. ok is false if it can't
// tell the item's video from others there.
func (m *Manager) videoToOpen(ctx context.Context, src store.Source, item store.Item) (video pageVideo, ok bool, err error) {
	if page, id := readPageLink(item, "id"); id != "" {
		return pageVideo{page: page, number: fileNumber(item), ids: []string{id}}, true, nil
	}
	if page, file := readPageLink(item, "file"); file != "" {
		return pageVideo{page: page, number: 1, file: file, alone: fileInPost(item) == ""}, true, nil
	}
	page, number, ok := videoPage(item)
	video = pageVideo{page: page, number: number}
	if isStreamURL(page) {
		video.referrer = itemSite(item, src)
	}
	address := CanonicalizeURL(item.Platform, item.SourceURL)
	if !ok || item.Platform != store.PlatformGeneric || CanonicalizeURL(item.Platform, page) != address {
		return video, ok, nil
	}

	// If gallery-dl gives no address of the post, the item has that of its own file,
	// and its ID ends in the number of the file in the post. An ID that yt-dlp gave
	// one of a page's videos can end like that too, so the number still counts if
	// there are several, or were. A stream is only one, even if two posts have it.
	byGalleryDL := strings.HasPrefix(item.RemoteMediaURL, "ytdl:") || ResolveExtractor(src) == store.ExtractorGalleryDL
	numbered := strings.TrimSuffix(item.SourceItemID, "#"+fileKey(item.RemoteMediaURL)) // see DiscoveredEntry.withFile
	saved, err := m.store.ItemsAt(ctx, address)
	if err != nil {
		return video, false, err
	}
	hasOther := slices.ContainsFunc(saved, func(other store.Item) bool { return other.SourceItemID != item.SourceItemID })
	video.alone = byGalleryDL && number > 1 && (!hasOther || isStreamURL(page)) && strings.HasSuffix(numbered, "_"+strconv.Itoa(number))
	if isFileURL(page) {
		return video, true, nil
	}

	// 0.11.5 and older didn't save whether the video is one of a page's own. The
	// first of a page can also be a link to it from elsewhere, which gets the first
	// video there. The ID of a link is often that of the whole post.
	ids, _ := videoIDs(item)
	name := ""
	if len(ids) == 0 {
		name, _ = strings.CutPrefix(item.SourceItemID, addressHash(item.CanonicalURL)+"-")
		if name == item.SourceItemID || strings.Contains(name, "?") {
			return video, true, nil // the ID says nothing, or can change with every pull
		}
	}
	if number == 1 && CanonicalizeURL(item.Platform, src.InputURL) != address {
		// What another source found there says nothing about this one.
		hasOthers := slices.ContainsFunc(saved, func(other store.Item) bool {
			return other.SourceItemID != item.SourceItemID && other.SourceID == item.SourceID && CanonicalizeURL(item.Platform, other.SourceURL) == address
		})
		// Without its source, an ID that isn't part of the address is hardly that of
		// a link.
		if !hasOthers && (src.InputURL != "" || len(ids) == 0 || strings.Contains(page, ids[len(ids)-1])) {
			return video, true, nil
		}
		video.isPost, video.alone = true, !hasOthers
	}
	video.ids, video.name = ids, name
	return video, true, nil
}

// videoPage returns the address yt-dlp takes for a video, and which of the
// videos there it is, counting from 1. ok is false if yt-dlp can't tell them apart
// by the number of the file in its post.
func videoPage(item store.Item) (page string, number int, ok bool) {
	number = fileNumber(item)
	linked, isLinked := strings.CutPrefix(item.RemoteMediaURL, "ytdl:")
	switch {
	case item.Platform == store.PlatformGeneric && item.RemoteMediaURL == item.SourceURL:
		if media.IsSupportedVideoExt(extFromURLOrDefault(item.SourceURL, "")) {
			number = 1 // the file itself, found by gallery-dl without a post
		}
		return item.SourceURL, number, true // found by yt-dlp
	case namelessStory(item), strings.Contains(item.SourceURL, "instagram.com/s/"):
		return "", 0, false // yt-dlp can't pick one story of a highlight
	case item.Platform == store.PlatformInstagram:
		return item.SourceURL, number, true
	case isLinked && linked != "" && (item.Platform == store.PlatformGeneric || DetectPlatform(linked) != item.Platform):
		if CanonicalizeURL(item.Platform, linked) != CanonicalizeURL(item.Platform, item.SourceURL) {
			number = 1 // the file, or a video on another site
		}
		return linked, number, number > 0
	case number != 1:
		return "", 0, false
	default:
		return firstNonEmpty(item.SourceURL, item.RemoteMediaURL), 1, true
	}
}

func isStory(item store.Item) bool {
	return item.Platform == store.PlatformInstagram &&
		(strings.Contains(item.SourceURL, "instagram.com/stories/") || strings.Contains(item.SourceURL, "instagram.com/s/"))
}

// namelessStory reports whether an item is an Instagram story that sift 0.7.0 or
// older saved. All it knows is the story's position among those online then,
// which now is another one's.
func namelessStory(item store.Item) bool {
	return isStory(item) && !strings.Contains(item.SourceURL, item.SourceItemID)
}

var errLinkExpired = errors.New("the link to this file expired and its post gave no new one")

// linkExpired explains an error of an extractor that found no file, because the
// post doesn't have the item's file anymore.
func linkExpired(err error) error {
	if errors.Is(err, errSeveralFiles) || errors.Is(err, errNoMedia) && !errors.Is(err, errVideoGone) {
		return fmt.Errorf("%w (%w)", errLinkExpired, err)
	}
	return err
}

// freshMediaURL looks an item's post up again for a new link to the item's own
// file, since such links expire while an item waits. It returns "" if there is
// none.
func (m *Manager) freshMediaURL(ctx context.Context, src store.Source, item store.Item) string {
	if ResolveExtractor(src) != store.ExtractorGalleryDL || item.SourceURL == "" {
		return ""
	}
	entries, _ := DiscoverGalleryDL(ctx, m.cfg, src, PullTarget{URL: item.SourceURL})
	for _, e := range entries {
		if e.is(item) {
			return e.RemoteMediaURL
		}
	}
	return ""
}

func (m *Manager) downloadApprovedMedia(ctx context.Context, src store.Source, item store.Item, tmpDir string) (Downloaded, error) {
	if savedAsZIP(item) {
		return Downloaded{}, errZIP
	}
	isImage := item.MediaType == store.MediaImage
	if isImage || isDirectVideoURL(item.RemoteMediaURL, item.SourceURL) {
		// The file's own address needs no request to the site, which could count
		// against its limits.
		if p, err := downloadOwnFile(ctx, src, item, item.RemoteMediaURL, tmpDir); err == nil {
			return Downloaded{Path: p}, nil
		}
		if p, err := downloadOwnFile(ctx, src, item, m.freshMediaURL(ctx, src, item), tmpDir); err == nil {
			return Downloaded{Path: p}, nil
		}
	}
	return m.downloadFromPost(ctx, src, item, tmpDir)
}

// downloadOwnFile downloads an item from link, the address of the file itself.
func downloadOwnFile(ctx context.Context, src store.Source, item store.Item, link, dir string) (string, error) {
	ext, maxBytes := "mp4", int64(maxVideoBytes)
	if item.MediaType == store.MediaImage {
		ext, maxBytes = "jpg", maxImageBytes
	}
	dst := filepath.Join(dir, media.SafeFilename(item.SourceItemID)+"."+extFromURLOrDefault(link, ext))
	return dst, DownloadDirect(ctx, link, dst, referrer(link, item, src), maxBytes)
}

// downloadFromPost has yt-dlp or gallery-dl download an item from the address of
// its post, which may hold other files too.
func (m *Manager) downloadFromPost(ctx context.Context, src store.Source, item store.Item, tmpDir string) (Downloaded, error) {
	if namelessStory(item) {
		return Downloaded{}, errLinkExpired
	}
	var ytdlpErr error
	if item.MediaType != store.MediaImage && !isAnimation(item) {
		video, ok, err := m.videoToOpen(ctx, src, item)
		if err != nil {
			return Downloaded{}, err
		}
		if ok {
			file, err := DownloadVideoYTDLP(ctx, m.cfg, src, video, filepath.Join(tmpDir, "yt-dlp"))
			if err == nil || video.file != "" || ResolveExtractor(src) != store.ExtractorGalleryDL { // gallery-dl has no filter for the file
				return file, linkExpired(err)
			}
			ytdlpErr = err
		}
	}
	file, err := DownloadMediaGalleryDL(ctx, m.cfg, src, item, filepath.Join(tmpDir, "gallery-dl"))
	if err != nil && errors.Is(ytdlpErr, errVideoGone) {
		return Downloaded{}, ytdlpErr
	}
	if err != nil && !errors.Is(err, errNoMedia) && !errors.Is(err, errSeveralFiles) && !errors.Is(ytdlpErr, errNoMedia) {
		err = cmp.Or(ytdlpErr, err)
	}
	return file, linkExpired(err)
}

// finalizeLocalFile moves an item's file into the library and marks the item
// approved. If it fails, the file is back where it was.
func (m *Manager) finalizeLocalFile(ctx context.Context, item store.Item, srcAbsPath, extraThumbAbs string, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	ext := strings.TrimPrefix(filepath.Ext(srcAbsPath), ".")
	libRel := media.LibraryRelPath(item.CreatorSlug, item.Platform, item.MediaType, item.PublishedAt, item.SourceItemID, item.Title, ext)
	libAbs, err := media.ResolveContained(m.cfg.MediaDir, libRel)
	if err != nil {
		return store.Item{}, err
	}

	probeRes := media.Probe(ctx, m.cfg.FFprobeBin, srcAbsPath)
	dur := probeRes.DurationSeconds
	if dur <= 0 {
		dur = item.DurationSeconds
	}
	shaHex := item.ContentSHA256
	phash := item.PHash
	// Always compute the full fingerprint of the final file, so hybrid videos
	// upgrade from thumbnail-only "t:" to 4-frame "v4:" + SHA-256.
	if shaHex == "" || phash == "" || (item.MediaType != store.MediaImage && strings.HasPrefix(phash, "t:")) {
		if s, p, fpErr := media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, srcAbsPath, item.MediaType, dur); fpErr == nil {
			shaHex, phash = firstNonEmpty(s, shaHex), firstNonEmpty(p, phash)
		}
	}
	thumbRel := libRel
	if item.MediaType != store.MediaImage {
		thumbRel = m.videoThumb(ctx, item, srcAbsPath, extraThumbAbs)
	}

	// The move and the database must not be torn apart by sift stopping.
	if err := ctx.Err(); err != nil {
		return store.Item{}, err
	}
	ctx = context.WithoutCancel(ctx)
	if err := media.MoveFile(srcAbsPath, libAbs); err != nil {
		return store.Item{}, fmt.Errorf("move to library: %w", err)
	}
	if err := m.store.MarkItemApproved(
		ctx, item.ID, libRel, thumbRel,
		probeRes.Width, probeRes.Height, probeRes.DurationSeconds,
		probeRes.FileSize, probeRes.MimeType,
		shaHex, phash,
		categoryIDs, replaceCats,
	); err != nil {
		if thumbRel != item.ThumbPath && thumbRel != libRel {
			_ = media.RemoveRel(m.cfg.MediaDir, thumbRel)
		}
		return store.Item{}, errors.Join(err, media.MoveFile(libAbs, srcAbsPath))
	}

	return m.store.GetItem(ctx, item.ID)
}

// videoThumb returns the thumbnail of a video under thumbs/. It takes the one
// the item has, else downloaded, else a frame of the video.
func (m *Manager) videoThumb(ctx context.Context, item store.Item, video, downloaded string) string {
	if item.ThumbPath != "" && m.ThumbFile(item) != "" {
		return item.ThumbPath
	}
	if downloaded != "" {
		rel := media.ThumbRelPath(item.CreatorSlug, item.Platform, item.SourceItemID, strings.TrimPrefix(filepath.Ext(downloaded), "."))
		if abs, err := media.ResolveContained(m.cfg.MediaDir, rel); err == nil && media.MoveFile(downloaded, abs) == nil {
			return rel
		}
	}
	rel := media.ThumbRelPath(item.CreatorSlug, item.Platform, item.SourceItemID, "jpg")
	if abs, err := media.ResolveContained(m.cfg.MediaDir, rel); err == nil && media.MakeVideoThumb(ctx, m.cfg.FFmpegBin, video, abs) == nil {
		return rel
	}
	return item.ThumbPath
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
		if err := DownloadDirect(ctx, entry.RemoteMediaURL, abs, referrer(entry.RemoteMediaURL, entry.item(), src), maxImageBytes); err == nil {
			return rel, media.Probe(ctx, m.cfg.FFprobeBin, abs), nil
		}
	}

	// Fallback to gallery-dl download when direct image URL requires cookies/headers.
	tmpDir, err := os.MkdirTemp(filepath.Join(m.cfg.MediaDir, "tmp"), "sift-img-*")
	if err != nil {
		return "", media.ProbeResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	file, err := m.downloadFromPost(ctx, src, entry.item(), tmpDir)
	if err != nil {
		return "", media.ProbeResult{}, err
	}
	realExt := strings.TrimPrefix(filepath.Ext(file.Path), ".")
	if realExt != "" {
		rel = media.StagedRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, realExt)
		abs, err = media.ResolveContained(m.cfg.MediaDir, rel)
		if err != nil {
			return "", media.ProbeResult{}, err
		}
	}
	if err := media.MoveFile(file.Path, abs); err != nil {
		return "", media.ProbeResult{}, err
	}
	return rel, media.Probe(ctx, m.cfg.FFprobeBin, abs), nil
}

// stageVideo downloads a video into staging/. The paths it returns are relative
// to the media folder.
func (m *Manager) stageVideo(ctx context.Context, src store.Source, entry DiscoveredEntry) (Downloaded, media.ProbeResult, error) {
	tmpDir, err := os.MkdirTemp(filepath.Join(m.cfg.MediaDir, "tmp"), "sift-vid-*")
	if err != nil {
		return Downloaded{}, media.ProbeResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var file Downloaded
	if isDirectVideoURL(entry.RemoteMediaURL, entry.SourceURL) {
		if own, err := downloadOwnFile(ctx, src, entry.item(), entry.RemoteMediaURL, tmpDir); err == nil {
			file.Path = own
		}
	}
	if file.Path == "" {
		if file, err = m.downloadFromPost(ctx, src, entry.item(), tmpDir); err != nil {
			return Downloaded{}, media.ProbeResult{}, err
		}
	}

	ext := strings.TrimPrefix(filepath.Ext(file.Path), ".")
	stagedRel := media.StagedRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, ext)
	stagedAbs, err := media.ResolveContained(m.cfg.MediaDir, stagedRel)
	if err != nil {
		return Downloaded{}, media.ProbeResult{}, err
	}
	if err := media.MoveFile(file.Path, stagedAbs); err != nil {
		return Downloaded{}, media.ProbeResult{}, err
	}

	item := entry.item()
	item.CreatorSlug = src.CreatorSlug
	file.Path, file.Thumb = stagedRel, m.videoThumb(ctx, item, stagedAbs, file.Thumb)
	return file, media.Probe(ctx, m.cfg.FFprobeBin, stagedAbs), nil
}

// posterTimeout limits making a thumbnail from a video that is still remote.
const posterTimeout = 30 * time.Second

// cacheThumb saves an entry's thumbnail under thumbs/, or a frame of its video
// if the site gave none, as with videos on X.
func (m *Manager) cacheThumb(ctx context.Context, src store.Source, entry DiscoveredEntry) (string, error) {
	ext := extFromURLOrDefault(entry.ThumbURL, "jpg")
	if !media.IsSupportedImageExt(ext) {
		ext = "jpg"
	}
	rel := media.ThumbRelPath(src.CreatorSlug, entry.Platform, entry.SourceItemID, ext)
	abs, err := media.ResolveContained(m.cfg.MediaDir, rel)
	if err != nil {
		return "", err
	}
	video := webAddress(firstNonEmpty(entry.VideoURL, entry.RemoteMediaURL))
	switch {
	case entry.ThumbURL != "":
		err = DownloadDirect(ctx, entry.ThumbURL, abs, referrer(entry.ThumbURL, entry.item(), src), maxThumbBytes)
	case isDirectVideoURL(video, ""), video != "" && entry.VideoURL != "" && media.IsSupportedVideoExt(entry.Ext):
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, posterTimeout)
		defer cancel()
		err = media.MakeVideoThumb(ctx, m.cfg.FFmpegBin, video, abs,
			"-protocol_whitelist", "http,https,tls,tcp", "-user_agent", userAgent, "-referer", referrer(video, entry.item(), src))
	default:
		err = errors.New("the site gave no thumbnail")
	}
	if err != nil {
		return "", err
	}
	return rel, nil
}

// cleanupFiles removes the files of an item that is gone, but none that another
// item has too. Until 0.11.2, items with similar IDs could share them.
func (m *Manager) cleanupFiles(ctx context.Context, rc store.RejectCleanup) {
	ctx = context.WithoutCancel(ctx) // nothing refers to them anymore
	for _, rel := range []string{rc.StagedPath, rc.LibraryPath, rc.ThumbPath} {
		if rel == "" {
			continue
		}
		used, err := m.store.FileInUse(ctx, rel)
		if err == nil && !used {
			err = media.RemoveRel(m.cfg.MediaDir, rel)
		}
		if err != nil {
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

// webAddress returns a site's address without its fragment, or nothing if it
// isn't valid. ffmpeg sends addresses as they are, so a line break in one would
// let a site add requests of its own.
func webAddress(raw string) string {
	raw, _, _ = strings.Cut(raw, "#") // parsing doesn't refuse line breaks there
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return raw
}

func isDirectVideoURL(remoteURL, sourceURL string) bool {
	if remoteURL == "" || remoteURL == sourceURL || strings.HasPrefix(remoteURL, "ytdl:") {
		return false
	}
	u, err := url.Parse(remoteURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return media.IsSupportedVideoExt(path.Ext(linkedPath(remoteURL)))
}

// isFileURL reports whether an address is that of a picture, video or animation
// itself.
func isFileURL(address string) bool {
	ext := extFromURLOrDefault(address, "")
	return media.IsSupportedImageExt(ext) || media.IsSupportedVideoExt(ext) || isUgoira(address)
}

func extFromURLOrDefault(rawURL, fallback string) string {
	if ext := strings.ToLower(strings.TrimPrefix(path.Ext(linkedPath(rawURL)), ".")); ext != "" && len(ext) <= 5 {
		return ext
	}
	return fallback
}

// linkedPath returns the path of the file that an address leads to. Those of the
// videos in Weibo's live photos have the file's own address in a parameter.
func linkedPath(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return cmp.Or(u.Query().Get("livephoto"), u.Path)
}
