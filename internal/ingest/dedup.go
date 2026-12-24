package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// DuplicateMatch describes an exact or perceptual match against an existing
// library/queue item or previously rejected source.
type DuplicateMatch struct {
	Exact      bool
	ItemID     int64
	RejectedID int64
	Score      int
	Reason     string
}

// ResolveResult summarizes the outcome of resolving a duplicate_pairs entry.
type ResolveResult struct {
	NeedsRefresh bool
	Message      string
}

// FindDuplicate searches fingerprint records for an exact SHA-256 match first,
// then the strongest perceptual match (preferring approved > pending > rejected).
func FindDuplicate(records []store.FingerprintRecord, selfItemID int64, sha256Hex, phash string, duration float64) (DuplicateMatch, bool) {
	if sha256Hex != "" {
		var best *store.FingerprintRecord
		bestRank := -1
		for i := range records {
			r := &records[i]
			if selfItemID > 0 && r.ItemID == selfItemID {
				continue
			}
			if r.ContentSHA256 == "" || r.ContentSHA256 != sha256Hex {
				continue
			}
			rank := recordStatusRank(r.Status)
			if best == nil || rank > bestRank {
				best = r
				bestRank = rank
			}
		}
		if best != nil {
			return DuplicateMatch{
				Exact:      true,
				ItemID:     best.ItemID,
				RejectedID: best.RejectedID,
				Score:      100,
				Reason:     "Exact SHA-256 duplicate",
			}, true
		}
	}

	if phash == "" {
		return DuplicateMatch{}, false
	}

	var bestMatch DuplicateMatch
	bestRank := -1
	found := false

	for i := range records {
		r := &records[i]
		if selfItemID > 0 && r.ItemID == selfItemID {
			continue
		}
		if r.PHash == "" {
			continue
		}
		ok, score, reason := media.ComparePerceptual(phash, duration, r.PHash, r.DurationSeconds)
		if !ok {
			continue
		}
		rank := recordStatusRank(r.Status)
		if !found || score > bestMatch.Score || (score == bestMatch.Score && rank > bestRank) {
			found = true
			bestRank = rank
			if r.RejectedID > 0 {
				reason = fmt.Sprintf("Matches rejected (%s)", reason)
			}
			bestMatch = DuplicateMatch{
				Exact:      false,
				ItemID:     r.ItemID,
				RejectedID: r.RejectedID,
				Score:      score,
				Reason:     reason,
			}
		}
	}
	return bestMatch, found
}

func recordStatusRank(status string) int {
	switch status {
	case store.StatusApproved:
		return 3
	case store.StatusPending, store.StatusDownloading:
		return 2
	default:
		return 1
	}
}

// EnqueueIndexLibrary queues a standard background fingerprint backfill and duplicate scan.
func (m *Manager) EnqueueIndexLibrary(ctx context.Context) (int64, error) {
	return m.EnqueueScanDuplicates(ctx, false)
}

// EnqueueScanDuplicates queues a background job to backfill missing hashes and
// scan both the approved library and pending queue for duplicate (and optionally
// visually similar) pairs.
func (m *Manager) EnqueueScanDuplicates(ctx context.Context, includeSimilar bool) (int64, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, fmt.Errorf("worker pool is stopping")
	}
	if m.activeIndex {
		m.mu.Unlock()
		return 0, nil
	}
	m.activeIndex = true
	m.mu.Unlock()

	msg := "Queued library fingerprint and duplicate scan"
	if includeSimilar {
		msg = "Queued library duplicate & similarity scan"
	}
	jobID, err := m.store.CreateJob(ctx, store.JobKindIndex, 0, 0, 0, msg)
	if err != nil {
		m.clearActiveIndex()
		return 0, err
	}
	if err := m.enqueue(workerTask{kind: taskIndexLibrary, jobID: jobID, includeSimilar: includeSimilar}); err != nil {
		m.clearActiveIndex()
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue scan job", err.Error())
		return 0, err
	}
	return jobID, nil
}

// EnqueueIndexLibraryIfNeeded starts a background fingerprint backfill job if
// any approved or pending items are missing hashes.
func (m *Manager) EnqueueIndexLibraryIfNeeded(ctx context.Context) {
	missing, err := m.store.ListItemsMissingFingerprints(ctx)
	if err != nil || len(missing) == 0 {
		return
	}
	if id, err := m.EnqueueScanDuplicates(ctx, false); err == nil && id > 0 {
		m.logger.Info("started background fingerprint backfill", "job_id", id, "missing", len(missing))
	}
}

// ResolveDuplicatePair applies a side-by-side decision on pairID:
// "keep_left", "keep_right", "keep_both", or "reject_both". It returns
// ErrDecided, and does nothing, if the pair is no longer in the state the user
// saw (see DuplicatePair.State), or one of its items is being decided on or
// downloaded.
func (m *Manager) ResolveDuplicatePair(ctx context.Context, pairID int64, action, seen string) (ResolveResult, error) {
	pair, err := m.store.GetDuplicatePair(ctx, pairID)
	if err != nil {
		return ResolveResult{}, err
	}
	// A scan that was running while an item was rejected can bring its pair back.
	rejected := func(item *store.Item) bool { return item != nil && item.Status == store.StatusRejected }
	if pair.LeftItem == nil || rejected(pair.LeftItem) || rejected(pair.RightItem) {
		_ = m.store.SetDuplicatePairStatus(ctx, pair.ID, store.DupStatusResolved)
		return ResolveResult{NeedsRefresh: true, Message: "Cleared stale duplicate pair"}, nil
	}
	claimed := []int64{pair.LeftItem.ID}
	if pair.RightItem != nil {
		claimed = append(claimed, pair.RightItem.ID)
	}
	if err := m.claimItems(claimed...); err != nil {
		return ResolveResult{}, err
	}
	defer func() { m.releaseItems(claimed...) }()
	// approve leaves the claims to approveClaimed.
	approve := func(item *store.Item, replaces int64, categoryIDs []int64) (store.Item, error) {
		claimed = slices.DeleteFunc(claimed, func(id int64) bool { return id == item.ID || id == replaces })
		return m.approveClaimed(ctx, *item, replaces, categoryIDs, len(categoryIDs) > 0)
	}
	// The pair can have changed until its items were claimed.
	if pair, err = m.store.GetDuplicatePair(ctx, pairID); err != nil {
		return ResolveResult{}, err
	}
	if pair.Status != store.DupStatusOpen || pair.State() != seen {
		return ResolveResult{}, ErrDecided
	}

	// othersShow reports whether another open pair shows one of items, which is
	// about to change. The page has to be loaded again for those.
	othersShow := func(items ...*store.Item) bool {
		for _, item := range items {
			if item != nil {
				if n, _ := m.store.CountOtherOpenPairsForItem(ctx, pair.ID, item.ID); n > 0 {
					return true
				}
			}
		}
		return false
	}

	switch action {
	case "keep_left":
		if pair.RightItem != nil {
			return m.resolveKeepOne(ctx, pair, pair.LeftItem, pair.RightItem, othersShow, approve)
		}
		// Queue item vs rejected source: user chose to keep the incoming item.
		if err := m.store.SetDuplicatePairStatus(ctx, pair.ID, store.DupStatusKeptBoth); err != nil {
			return ResolveResult{}, err
		}
		_ = m.store.ClearItemDuplicateFlags(ctx, pair.LeftItem.ID)
		if pair.LeftItem.Status == store.StatusApproved {
			return ResolveResult{Message: fmt.Sprintf("Kept %q", pair.LeftItem.Title)}, nil
		}
		refresh := othersShow(pair.LeftItem)
		if _, err := approve(pair.LeftItem, 0, nil); err != nil {
			return ResolveResult{}, err
		}
		return ResolveResult{NeedsRefresh: refresh, Message: fmt.Sprintf("Kept %q", pair.LeftItem.Title)}, nil

	case "keep_right":
		if pair.RightItem != nil {
			return m.resolveKeepOne(ctx, pair, pair.RightItem, pair.LeftItem, othersShow, approve)
		}
		// Queue item vs rejected source: user chose to reject the incoming item.
		refresh := othersShow(pair.LeftItem)
		if err := m.RejectItem(ctx, pair.LeftItem.ID); err != nil {
			return ResolveResult{}, err
		}
		return ResolveResult{NeedsRefresh: refresh, Message: fmt.Sprintf("Rejected %q", pair.LeftItem.Title)}, nil

	case "keep_both":
		if err := m.store.SetDuplicatePairStatus(ctx, pair.ID, store.DupStatusKeptBoth); err != nil {
			return ResolveResult{}, err
		}
		refresh := false
		for _, item := range []*store.Item{pair.LeftItem, pair.RightItem} {
			if item != nil {
				_ = m.store.ClearItemDuplicateFlags(ctx, item.ID)
			}
		}
		for _, item := range []*store.Item{pair.LeftItem, pair.RightItem} {
			if item == nil || item.Status == store.StatusApproved {
				continue
			}
			refresh = refresh || othersShow(item)
			if _, err := approve(item, 0, nil); err != nil {
				return ResolveResult{}, err
			}
		}
		return ResolveResult{NeedsRefresh: refresh, Message: "Kept both copies"}, nil

	case "reject_both":
		refresh := othersShow(pair.LeftItem, pair.RightItem)
		// Clear dup_of_item_id first so RejectItem records visual hashes into rejected_sources.
		_ = m.store.ClearItemDuplicateFlags(ctx, pair.LeftItem.ID)
		if err := m.RejectItem(ctx, pair.LeftItem.ID); err != nil {
			return ResolveResult{}, err
		}
		if pair.RightItem != nil {
			_ = m.store.ClearItemDuplicateFlags(ctx, pair.RightItem.ID)
			if err := m.RejectItem(ctx, pair.RightItem.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return ResolveResult{}, err
			}
		}
		return ResolveResult{NeedsRefresh: refresh, Message: "Rejected both copies"}, nil

	default:
		return ResolveResult{}, fmt.Errorf("unknown duplicate action %q", action)
	}
}

// maxIncoming is how many pairs IncomingDuplicates looks at.
const maxIncoming = 1000

// IncomingDuplicates lists the open pairs that f selects of a queued item and
// what is in the library or was rejected before, one for each queued item, and
// what to do to keep the other copy. It leaves out pairs that are only similar,
// that are being decided on, or whose copy in the library has lost its file.
func (m *Manager) IncomingDuplicates(ctx context.Context, f store.DuplicatePairFilter) ([]IncomingDuplicate, error) {
	if f.MatchKind == store.DupMatchSimilar || f.Scope == "library" {
		return nil, nil
	}
	f.Status, f.MatchKind, f.Scope, f.Limit = store.DupStatusOpen, store.DupMatchDuplicate, "queue", maxIncoming
	pairs, _, err := m.store.ListDuplicatePairs(ctx, f)
	if err != nil {
		return nil, err
	}
	var out []IncomingDuplicate
	seen := make(map[int64]bool)
	saved := func(item *store.Item) bool {
		return item != nil && item.Status == store.StatusApproved && !m.FileMissing(*item)
	}
	for _, pair := range pairs {
		left, right := pair.LeftItem, pair.RightItem
		var in IncomingDuplicate
		switch {
		case left == nil || m.PairHeld(pair):
			continue
		case left.Undecided() && (pair.RightRejected != nil || saved(right)):
			in = IncomingDuplicate{left.ID, pair, "keep_right"}
		case saved(left) && right != nil && right.Undecided():
			in = IncomingDuplicate{right.ID, pair, "keep_left"}
		default:
			continue
		}
		if !seen[in.ItemID] {
			seen[in.ItemID] = true
			out = append(out, in)
		}
	}
	return out, nil
}

// IncomingDuplicate is a queued item that is a copy of another one.
type IncomingDuplicate struct {
	ItemID int64
	pair   store.DuplicatePair
	action string
}

// RejectIncomingDuplicates rejects the queued items that IncomingDuplicates
// lists, and returns how many.
func (m *Manager) RejectIncomingDuplicates(ctx context.Context, f store.DuplicatePairFilter) (int, error) {
	incoming, err := m.IncomingDuplicates(ctx, f)
	if err != nil {
		return 0, err
	}
	rejected := 0
	for _, in := range incoming {
		if _, err := m.ResolveDuplicatePair(ctx, in.pair.ID, in.action, in.pair.State()); err == nil {
			rejected++
		}
	}
	return rejected, nil
}

func (m *Manager) resolveKeepOne(
	ctx context.Context, pair store.DuplicatePair, keep, drop *store.Item,
	othersShow func(items ...*store.Item) bool,
	approve func(item *store.Item, replaces int64, categoryIDs []int64) (store.Item, error),
) (ResolveResult, error) {
	refresh := othersShow(drop) || keep.Status != store.StatusApproved && othersShow(keep)
	mergedCats := mergeItemCategoryIDs(keep, drop)

	// Already approved: immediately merge categories and retire the dropped copy.
	if keep.Status == store.StatusApproved {
		if m.FileMissing(*keep) {
			return ResolveResult{}, errors.New("the file of the copy to keep is missing, and the other one would be deleted")
		}
		if len(mergedCats) > len(keep.Categories) {
			if err := m.store.SetItemCategories(ctx, keep.ID, mergedCats); err != nil {
				return ResolveResult{}, err
			}
		}
		_ = m.store.ClearItemDuplicateFlags(ctx, keep.ID)
		m.retireReplacedItem(ctx, *drop, keep.ID)
		return ResolveResult{
			NeedsRefresh: refresh,
			Message:      fmt.Sprintf("Kept #%d (%s) and removed #%d", keep.ID, keep.Title, drop.ID),
		}, nil
	}

	kept, err := approve(keep, drop.ID, mergedCats)
	if err != nil {
		return ResolveResult{}, err
	}
	if kept.Status == store.StatusApproved {
		return ResolveResult{
			NeedsRefresh: refresh,
			Message:      fmt.Sprintf("Approved #%d and removed #%d", keep.ID, drop.ID),
		}, nil
	}
	// The pair stays open until drop is gone, so that it is there to decide on
	// again if the download fails.
	return ResolveResult{
		NeedsRefresh: refresh,
		Message:      fmt.Sprintf("Queued download for #%d; #%d will be removed once finished", keep.ID, drop.ID),
	}, nil
}

func mergeItemCategoryIDs(primary, secondary *store.Item) []int64 {
	seen := make(map[int64]bool)
	var out []int64
	if primary != nil {
		for _, c := range primary.Categories {
			if !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c.ID)
			}
		}
	}
	if secondary != nil {
		for _, c := range secondary.Categories {
			if !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c.ID)
			}
		}
	}
	return out
}

func (m *Manager) runIndexLibrary(ctx context.Context, jobID int64, includeSimilar bool) {
	defer m.clearActiveIndex()

	missing, err := m.store.ListItemsMissingFingerprints(ctx)
	if err != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to query items for indexing", err.Error())
		return
	}
	if len(missing) > 0 {
		_ = m.store.StartJob(ctx, jobID, fmt.Sprintf("Fingerprinting %d item(s)", len(missing)))
	} else {
		_ = m.store.StartJob(ctx, jobID, "Scanning library and queue for duplicates")
	}

	var indexed atomic.Int64
	if len(missing) > 0 {
		workers := max(1, m.cfg.Workers)
		ch := make(chan store.Item, len(missing))
		for _, it := range missing {
			ch <- it
		}
		close(ch)

		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for it := range ch {
					if ctx.Err() != nil {
						return
					}
					if m.fingerprintExistingItem(ctx, it) {
						n := int(indexed.Add(1))
						if n%25 == 0 {
							_ = m.store.UpdateJobProgress(ctx, jobID, n, 0, 0, fmt.Sprintf("Fingerprinted %d / %d item(s)", n, len(missing)))
						}
					}
				}
			})
		}
		wg.Wait()
	}

	if ctx.Err() != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobCancelled, int(indexed.Load()), 0, 0, "Cancelled", ctx.Err().Error())
		return
	}

	totalIndexed := int(indexed.Load())
	_ = m.store.UpdateJobProgress(ctx, jobID, totalIndexed, 0, 0, "Comparing fingerprints across library and queue")

	newPairs := m.scanAllDuplicatePairs(ctx, includeSimilar)

	kindLabel := "duplicate"
	if includeSimilar {
		kindLabel = "duplicate/similar"
	}
	msg := fmt.Sprintf("Indexed %d item(s), found %d new %s pair(s)", totalIndexed, newPairs, kindLabel)
	_ = m.store.FinishJob(ctx, jobID, store.JobCompleted, totalIndexed, newPairs, 0, msg, "")
}

func (m *Manager) scanAllDuplicatePairs(ctx context.Context, includeSimilar bool) int {
	records, err := m.store.ListFingerprints(ctx)
	if err != nil || len(records) == 0 {
		return 0
	}

	var items []store.FingerprintRecord
	var rejected []store.FingerprintRecord
	for _, r := range records {
		if r.ItemID > 0 {
			items = append(items, r)
		} else if r.RejectedID > 0 {
			rejected = append(rejected, r)
		}
	}

	createdCount := 0

	// 1) Fast exact SHA-256 pass across all active items (including library-vs-library).
	bySHA := make(map[string][]store.FingerprintRecord)
	for _, it := range items {
		if it.ContentSHA256 != "" {
			bySHA[it.ContentSHA256] = append(bySHA[it.ContentSHA256], it)
		}
	}
	for _, group := range bySHA {
		if len(group) < 2 {
			continue
		}
		for i := range len(group) {
			for j := i + 1; j < len(group); j++ {
				if ctx.Err() != nil {
					return createdCount
				}
				if created, err := m.store.UpsertDuplicatePair(ctx, group[i].ItemID, group[j].ItemID, 0, 100, "Exact SHA-256 match", store.DupMatchExact); err == nil && created {
					createdCount++
				}
			}
		}
	}

	// 2) Perceptual pairwise pass across all active items (approved & pending).
	for i := range len(items) {
		if ctx.Err() != nil {
			return createdCount
		}
		a := items[i]
		if a.PHash == "" {
			continue
		}
		for j := i + 1; j < len(items); j++ {
			b := items[j]
			if b.PHash == "" {
				continue
			}
			if a.ContentSHA256 != "" && a.ContentSHA256 == b.ContentSHA256 {
				continue
			}
			ok, score, matchKind, reason := media.ComparePerceptualMode(a.PHash, a.DurationSeconds, b.PHash, b.DurationSeconds, includeSimilar)
			if !ok {
				continue
			}
			if created, err := m.store.UpsertDuplicatePair(ctx, a.ItemID, b.ItemID, 0, score, reason, matchKind); err == nil && created {
				createdCount++
			}
		}
	}

	// 3) Pending items vs rejected sources (standard duplicate threshold only).
	for _, a := range items {
		if ctx.Err() != nil {
			return createdCount
		}
		if a.Status == store.StatusApproved {
			continue
		}
		for _, rej := range rejected {
			if a.ContentSHA256 != "" && rej.ContentSHA256 != "" && a.ContentSHA256 == rej.ContentSHA256 {
				if created, err := m.store.UpsertDuplicatePair(ctx, a.ItemID, 0, rej.RejectedID, 100, "Matches rejected (Exact SHA-256)", store.DupMatchExact); err == nil && created {
					createdCount++
				}
				continue
			}
			if a.PHash == "" || rej.PHash == "" {
				continue
			}
			ok, score, reason := media.ComparePerceptual(a.PHash, a.DurationSeconds, rej.PHash, rej.DurationSeconds)
			if !ok {
				continue
			}
			if created, err := m.store.UpsertDuplicatePair(ctx, a.ItemID, 0, rej.RejectedID, score, fmt.Sprintf("Matches rejected (%s)", reason), store.DupMatchDuplicate); err == nil && created {
				createdCount++
			}
		}
	}

	return createdCount
}

func (m *Manager) fingerprintExistingItem(ctx context.Context, it store.Item) bool {
	rel := it.LibraryPath
	if rel == "" {
		rel = it.StagedPath
	}

	var shaHex, phash string
	var probeRes media.ProbeResult

	if rel != "" {
		abs, err := media.ResolveContained(m.cfg.MediaDir, rel)
		if err != nil {
			return false
		}
		if _, err := os.Stat(abs); err != nil {
			return false
		}
		dur := it.DurationSeconds
		if dur <= 0 || it.Width == 0 || it.FileSize == 0 {
			probeRes = media.Probe(ctx, m.cfg.FFprobeBin, abs)
			if dur <= 0 {
				dur = probeRes.DurationSeconds
			}
		}
		var fpErr error
		shaHex, phash, fpErr = media.ComputeFingerprint(ctx, m.cfg.FFmpegBin, abs, it.MediaType, dur)
		if fpErr != nil {
			m.logger.Debug("fingerprint item failed", "item_id", it.ID, "err", fpErr)
			return false
		}
	} else if it.ThumbPath != "" {
		abs, err := media.ResolveContained(m.cfg.MediaDir, it.ThumbPath)
		if err != nil {
			return false
		}
		var tErr error
		phash, tErr = media.ThumbPHash(ctx, m.cfg.FFmpegBin, abs)
		if tErr != nil {
			return false
		}
	} else {
		return false
	}

	if shaHex == "" && phash == "" {
		return false
	}
	if err := m.store.UpdateItemFingerprints(ctx, it.ID, shaHex, phash, probeRes.Width, probeRes.Height, probeRes.DurationSeconds, probeRes.FileSize); err != nil {
		m.logger.Warn("save fingerprints", "item_id", it.ID, "err", err)
		return false
	}
	return true
}

func (m *Manager) matchDuplicate(ctx context.Context, selfItemID int64, sha256Hex, phash string, duration float64) (DuplicateMatch, bool) {
	if sha256Hex == "" && phash == "" {
		return DuplicateMatch{}, false
	}
	records, err := m.store.ListFingerprints(ctx)
	if err != nil {
		m.logger.Warn("load fingerprints for dedup", "err", err)
		return DuplicateMatch{}, false
	}
	return FindDuplicate(records, selfItemID, sha256Hex, phash, duration)
}

func (m *Manager) clearActiveIndex() {
	m.mu.Lock()
	m.activeIndex = false
	m.mu.Unlock()
}
