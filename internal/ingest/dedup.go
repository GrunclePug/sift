package ingest

import (
	"context"
	"fmt"
	"os"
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

// EnqueueIndexLibrary queues a background job to backfill SHA-256 and perceptual
// fingerprints for existing media and scan pending queue items for duplicates.
func (m *Manager) EnqueueIndexLibrary(ctx context.Context) (int64, error) {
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

	jobID, err := m.store.CreateJob(ctx, store.JobKindIndex, 0, 0, 0, "Queued library fingerprint and duplicate scan")
	if err != nil {
		m.clearActiveIndex()
		return 0, err
	}
	if err := m.enqueue(workerTask{kind: taskIndexLibrary, jobID: jobID}); err != nil {
		m.clearActiveIndex()
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to enqueue index job", err.Error())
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
	if id, err := m.EnqueueIndexLibrary(ctx); err == nil && id > 0 {
		m.logger.Info("started background fingerprint backfill", "job_id", id, "missing", len(missing))
	}
}

func (m *Manager) runIndexLibrary(ctx context.Context, jobID int64) {
	defer m.clearActiveIndex()

	missing, err := m.store.ListItemsMissingFingerprints(ctx)
	if err != nil {
		_ = m.store.FinishJob(ctx, jobID, store.JobFailed, 0, 0, 0, "Failed to query items for indexing", err.Error())
		return
	}
	_ = m.store.StartJob(ctx, jobID, fmt.Sprintf("Fingerprinting %d item(s)", len(missing)))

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

	// Scan pending items that are not yet flagged against the updated fingerprint table.
	flagged := 0
	records, err := m.store.ListFingerprints(ctx)
	if err == nil && len(records) > 0 {
		pending, _, pErr := m.store.ListItems(ctx, store.ItemFilter{
			Statuses: []string{store.StatusPending},
			Limit:    5000,
		})
		if pErr == nil {
			for _, it := range pending {
				if it.DupOfItemID > 0 || it.DupOfRejectedID > 0 {
					continue
				}
				if match, ok := FindDuplicate(records, it.ID, it.ContentSHA256, it.PHash, it.DurationSeconds); ok {
					// Avoid symmetric flagging between two pending items by pointing newer -> older.
					if match.ItemID > it.ID {
						continue
					}
					if err := m.store.SetItemDuplicate(ctx, it.ID, match.ItemID, match.RejectedID, match.Score, match.Reason); err == nil {
						flagged++
					}
				}
			}
		}
	}

	totalIndexed := int(indexed.Load())
	msg := fmt.Sprintf("Indexed %d item(s), flagged %d possible duplicate(s)", totalIndexed, flagged)
	_ = m.store.FinishJob(ctx, jobID, store.JobCompleted, totalIndexed, flagged, 0, msg, "")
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
