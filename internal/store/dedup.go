package store

import (
	"context"
	"fmt"
	"strings"
)

// ListFingerprints loads lightweight fingerprint records for all non-rejected
// items and all rejected sources that carry a SHA-256 or perceptual hash.
func (s *Store) ListFingerprints(ctx context.Context) ([]FingerprintRecord, error) {
	var out []FingerprintRecord

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, creator_id, status, platform, media_type, duration_seconds, content_sha256, phash, title
		FROM items
		WHERE status <> ? AND (content_sha256 <> '' OR phash <> '')`, StatusRejected)
	if err != nil {
		return nil, fmt.Errorf("list item fingerprints: %w", err)
	}
	for rows.Next() {
		var r FingerprintRecord
		if err := rows.Scan(&r.ItemID, &r.CreatorID, &r.Status, &r.Platform, &r.MediaType, &r.DurationSeconds, &r.ContentSHA256, &r.PHash, &r.Title); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	rRows, err := s.db.QueryContext(ctx, `
		SELECT id, platform, media_type, duration_seconds, content_sha256, phash, title
		FROM rejected_sources
		WHERE content_sha256 <> '' OR phash <> ''`)
	if err != nil {
		return nil, fmt.Errorf("list rejected fingerprints: %w", err)
	}
	defer func() { _ = rRows.Close() }()
	for rRows.Next() {
		var r FingerprintRecord
		r.Status = StatusRejected
		if err := rRows.Scan(&r.RejectedID, &r.Platform, &r.MediaType, &r.DurationSeconds, &r.ContentSHA256, &r.PHash, &r.Title); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rRows.Err()
}

// ListItemsMissingFingerprints returns approved or pending items that have a
// local file (library, staged, or thumbnail) but are missing SHA-256 or phash.
func (s *Store) ListItemsMissingFingerprints(ctx context.Context) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.creator_id, c.name, c.slug, COALESCE(i.source_id, 0),
		       i.platform, i.source_item_id, i.source_url, i.canonical_url,
		       i.title, i.description, i.media_type, i.status,
		       i.published_at, i.fetched_at, i.decided_at,
		       i.staged_path, i.library_path, i.thumb_path, i.remote_media_url,
		       i.width, i.height, i.duration_seconds, i.file_size, i.mime_type, i.error_message,
		       i.content_sha256, i.phash,
		       COALESCE(i.dup_of_item_id, 0), COALESCE(i.dup_of_rejected_id, 0),
		       i.dup_score, i.dup_reason
		FROM items i
		JOIN creators c ON c.id = i.creator_id
		WHERE i.status IN (?, ?)
		  AND (
		      ((i.library_path <> '' OR i.staged_path <> '') AND (i.content_sha256 = '' OR i.phash = ''))
		      OR (i.library_path = '' AND i.staged_path = '' AND i.thumb_path <> '' AND i.phash = '')
		  )
		ORDER BY i.id ASC`, StatusApproved, StatusPending)
	if err != nil {
		return nil, fmt.Errorf("list items missing fingerprints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// UpdateItemFingerprints saves computed hashes and optional probed dimensions/duration.
func (s *Store) UpdateItemFingerprints(ctx context.Context, itemID int64, sha256Hex, phash string, width, height int, duration float64, fileSize int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE items SET
			content_sha256 = CASE WHEN ? <> '' THEN ? ELSE content_sha256 END,
			phash = CASE WHEN ? <> '' THEN ? ELSE phash END,
			width = CASE WHEN width = 0 AND ? > 0 THEN ? ELSE width END,
			height = CASE WHEN height = 0 AND ? > 0 THEN ? ELSE height END,
			duration_seconds = CASE WHEN duration_seconds = 0 AND ? > 0 THEN ? ELSE duration_seconds END,
			file_size = CASE WHEN file_size = 0 AND ? > 0 THEN ? ELSE file_size END
		WHERE id = ?`,
		sha256Hex, sha256Hex,
		phash, phash,
		width, width,
		height, height,
		duration, duration,
		fileSize, fileSize,
		itemID,
	)
	return err
}

// SetItemDuplicate flags an item as a possible duplicate of an item or rejected source.
func (s *Store) SetItemDuplicate(ctx context.Context, itemID, dupItemID, dupRejectedID int64, score int, reason string) error {
	var dItem, dRej any
	if dupItemID > 0 {
		dItem = dupItemID
	}
	if dupRejectedID > 0 {
		dRej = dupRejectedID
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE items SET dup_of_item_id = ?, dup_of_rejected_id = ?, dup_score = ?, dup_reason = ?
		WHERE id = ?`, dItem, dRej, score, strings.TrimSpace(reason), itemID)
	return err
}

// RepointDuplicates moves duplicate links pointing at oldItemID onto newItemID
// before oldItemID is removed during a replacement.
func (s *Store) RepointDuplicates(ctx context.Context, oldItemID, newItemID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE items SET dup_of_item_id = ? WHERE dup_of_item_id = ? AND id <> ?`,
		newItemID, oldItemID, newItemID,
	)
	return err
}

// RecordRejectedSource inserts a tombstone directly into rejected_sources
// (used when auto-skipping an exact SHA-256 duplicate before queuing it).
func (s *Store) RecordRejectedSource(ctx context.Context, r RejectedSource) error {
	now := nowUTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO rejected_sources (
			platform, source_item_id, source_url, canonical_url,
			title, creator_name, rejected_at,
			media_type, duration_seconds, content_sha256, phash
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, source_item_id) DO UPDATE SET
			source_url = excluded.source_url,
			canonical_url = excluded.canonical_url,
			title = excluded.title,
			creator_name = excluded.creator_name,
			rejected_at = excluded.rejected_at,
			media_type = CASE WHEN excluded.media_type <> '' THEN excluded.media_type ELSE rejected_sources.media_type END,
			duration_seconds = CASE WHEN excluded.duration_seconds > 0 THEN excluded.duration_seconds ELSE rejected_sources.duration_seconds END,
			content_sha256 = CASE WHEN excluded.content_sha256 <> '' THEN excluded.content_sha256 ELSE rejected_sources.content_sha256 END,
			phash = CASE WHEN excluded.phash <> '' THEN excluded.phash ELSE rejected_sources.phash END`,
		r.Platform, r.SourceItemID, r.SourceURL, r.CanonicalURL,
		strings.TrimSpace(r.Title), strings.TrimSpace(r.CreatorName), now,
		r.MediaType, r.DurationSeconds, r.ContentSHA256, r.PHash,
	)
	return err
}

// hydrateDuplicates populates DupItem and DupRejected on items that carry duplicate pointers.
func (s *Store) hydrateDuplicates(ctx context.Context, items []Item) error {
	itemIDs := make([]int64, 0)
	rejIDs := make([]int64, 0)
	seenItem := make(map[int64]bool)
	seenRej := make(map[int64]bool)

	for _, it := range items {
		if it.DupOfItemID > 0 && !seenItem[it.DupOfItemID] {
			seenItem[it.DupOfItemID] = true
			itemIDs = append(itemIDs, it.DupOfItemID)
		}
		if it.DupOfRejectedID > 0 && !seenRej[it.DupOfRejectedID] {
			seenRej[it.DupOfRejectedID] = true
			rejIDs = append(rejIDs, it.DupOfRejectedID)
		}
	}

	dupItems := make(map[int64]*DupItemSummary, len(itemIDs))
	if len(itemIDs) > 0 {
		ph := make([]string, len(itemIDs))
		args := make([]any, len(itemIDs))
		for i, id := range itemIDs {
			ph[i] = "?"
			args[i] = id
		}
		q := `
			SELECT i.id, c.name, i.platform, i.media_type, i.status, i.title, i.source_url,
			       i.thumb_path, i.library_path, i.staged_path, i.width, i.height, i.duration_seconds, i.file_size
			FROM items i
			JOIN creators c ON c.id = i.creator_id
			WHERE i.id IN (` + strings.Join(ph, ",") + `)`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("hydrate dup items: %w", err)
		}
		for rows.Next() {
			var d DupItemSummary
			if err := rows.Scan(&d.ID, &d.CreatorName, &d.Platform, &d.MediaType, &d.Status, &d.Title, &d.SourceURL,
				&d.ThumbPath, &d.LibraryPath, &d.StagedPath, &d.Width, &d.Height, &d.DurationSeconds, &d.FileSize); err != nil {
				_ = rows.Close()
				return err
			}
			dupItems[d.ID] = &d
		}
		_ = rows.Close()
	}

	dupRejs := make(map[int64]*RejectedSource, len(rejIDs))
	if len(rejIDs) > 0 {
		ph := make([]string, len(rejIDs))
		args := make([]any, len(rejIDs))
		for i, id := range rejIDs {
			ph[i] = "?"
			args[i] = id
		}
		q := `
			SELECT id, platform, source_item_id, source_url, canonical_url, title, creator_name, rejected_at,
			       media_type, duration_seconds, content_sha256, phash
			FROM rejected_sources
			WHERE id IN (` + strings.Join(ph, ",") + `)`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("hydrate dup rejected: %w", err)
		}
		for rows.Next() {
			var r RejectedSource
			if err := rows.Scan(&r.ID, &r.Platform, &r.SourceItemID, &r.SourceURL, &r.CanonicalURL, &r.Title, &r.CreatorName, &r.RejectedAt,
				&r.MediaType, &r.DurationSeconds, &r.ContentSHA256, &r.PHash); err != nil {
				_ = rows.Close()
				return err
			}
			dupRejs[r.ID] = &r
		}
		_ = rows.Close()
	}

	for i := range items {
		if items[i].DupOfItemID > 0 {
			items[i].DupItem = dupItems[items[i].DupOfItemID]
		}
		if items[i].DupOfRejectedID > 0 {
			items[i].DupRejected = dupRejs[items[i].DupOfRejectedID]
		}
	}
	return nil
}
