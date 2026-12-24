package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ListFingerprints loads lightweight fingerprint records for all non-rejected
// items and all rejected sources that carry a SHA-256 or perceptual hash.
func (s *Store) ListFingerprints(ctx context.Context) ([]FingerprintRecord, error) {
	var out []FingerprintRecord

	rows, err := s.read.QueryContext(ctx, `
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

	rRows, err := s.read.QueryContext(ctx, `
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
	rows, err := s.read.QueryContext(ctx, `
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
	defer s.itemsChanged()
	_, err := s.write.ExecContext(ctx, `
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

// SetItemDuplicate flags an item as a possible duplicate of an item or rejected source
// and records an open pair in duplicate_pairs.
func (s *Store) SetItemDuplicate(ctx context.Context, itemID, dupItemID, dupRejectedID int64, score int, reason string) error {
	defer s.itemsChanged()
	var dItem, dRej any
	if dupItemID > 0 {
		dItem = dupItemID
	}
	if dupRejectedID > 0 {
		dRej = dupRejectedID
	}
	if _, err := s.write.ExecContext(ctx, `
		UPDATE items SET dup_of_item_id = ?, dup_of_rejected_id = ?, dup_score = ?, dup_reason = ?
		WHERE id = ?`, dItem, dRej, score, strings.TrimSpace(reason), itemID); err != nil {
		return err
	}
	kind := inferMatchKind(score, reason)
	if dupItemID > 0 && dupItemID != itemID {
		_, err := s.UpsertDuplicatePair(ctx, dupItemID, itemID, 0, score, reason, kind)
		return err
	}
	if dupRejectedID > 0 {
		_, err := s.UpsertDuplicatePair(ctx, itemID, 0, dupRejectedID, score, reason, kind)
		return err
	}
	return nil
}

// ClearItemDuplicateFlags removes legacy dup_of_* columns on an item (e.g. after Keep Both).
func (s *Store) ClearItemDuplicateFlags(ctx context.Context, itemID int64) error {
	defer s.itemsChanged()
	_, err := s.write.ExecContext(ctx, `
		UPDATE items SET dup_of_item_id = NULL, dup_of_rejected_id = NULL, dup_score = 0, dup_reason = ''
		WHERE id = ?`, itemID)
	return err
}

// RepointDuplicates moves duplicate links pointing at oldItemID onto newItemID
// before oldItemID is removed during a replacement.
func (s *Store) RepointDuplicates(ctx context.Context, oldItemID, newItemID int64) error {
	defer s.itemsChanged()
	if _, err := s.write.ExecContext(ctx,
		`UPDATE items SET dup_of_item_id = ? WHERE dup_of_item_id = ? AND id <> ?`,
		newItemID, oldItemID, newItemID,
	); err != nil {
		return err
	}
	return s.RepointDuplicatePairs(ctx, oldItemID, newItemID)
}

// RepointDuplicatePairs moves any other open duplicate_pairs touching oldItemID
// onto newItemID so 3-way duplicates stay visible after replacing oldItemID.
func (s *Store) RepointDuplicatePairs(ctx context.Context, oldItemID, newItemID int64) error {
	if oldItemID <= 0 || newItemID <= 0 || oldItemID == newItemID {
		return nil
	}
	rows, err := s.read.QueryContext(ctx, `
		SELECT id, left_item_id, COALESCE(right_item_id, 0), COALESCE(right_rejected_id, 0), score, reason, match_kind
		FROM duplicate_pairs
		WHERE status = ? AND (left_item_id = ? OR right_item_id = ?)`,
		DupStatusOpen, oldItemID, oldItemID,
	)
	if err != nil {
		return fmt.Errorf("query open pairs to repoint: %w", err)
	}
	type pairRef struct {
		id, leftID, rightID, rejID int64
		score                      int
		reason, kind               string
	}
	var refs []pairRef
	for rows.Next() {
		var r pairRef
		if err := rows.Scan(&r.id, &r.leftID, &r.rightID, &r.rejID, &r.score, &r.reason, &r.kind); err != nil {
			_ = rows.Close()
			return err
		}
		refs = append(refs, r)
	}
	_ = rows.Close()

	for _, r := range refs {
		if r.rejID > 0 {
			continue
		}
		otherID := r.leftID
		if otherID == oldItemID {
			otherID = r.rightID
		}
		if otherID <= 0 || otherID == newItemID {
			continue
		}
		_, _ = s.UpsertDuplicatePair(ctx, newItemID, otherID, 0, r.score, r.reason, r.kind)
	}
	return nil
}

// UpsertDuplicatePair inserts a new open duplicate/similar pair unless it was
// already resolved as kept_both (which is permanently remembered across rescans).
// For item-vs-item pairs, IDs are canonicalized so left_item_id < right_item_id.
func (s *Store) UpsertDuplicatePair(ctx context.Context, leftItemID, rightItemID, rightRejectedID int64, score int, reason, matchKind string) (bool, error) {
	if leftItemID <= 0 || leftItemID == rightItemID || (rightItemID <= 0 && rightRejectedID <= 0) {
		return false, nil
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	opened, err := upsertDuplicatePair(ctx, tx, leftItemID, rightItemID, rightRejectedID, score, reason, matchKind)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return opened, nil
}

func upsertDuplicatePair(ctx context.Context, tx *sql.Tx, leftItemID, rightItemID, rightRejectedID int64, score int, reason, matchKind string) (bool, error) {
	if matchKind == "" {
		matchKind = inferMatchKind(score, reason)
	}
	reason = strings.TrimSpace(reason)
	now := nowUTC()

	if rightItemID > 0 {
		if leftItemID > rightItemID {
			leftItemID, rightItemID = rightItemID, leftItemID
		}
		var existingID int64
		var existingStatus, existingKind string
		var existingScore int
		err := tx.QueryRowContext(ctx, `
			SELECT id, status, match_kind, score
			FROM duplicate_pairs
			WHERE left_item_id = ? AND right_item_id = ?`,
			leftItemID, rightItemID,
		).Scan(&existingID, &existingStatus, &existingKind, &existingScore)
		if err == nil {
			if existingStatus == DupStatusKeptBoth {
				return false, nil
			}
			// Re-open or refresh metadata if stronger match found.
			newKind := strongerMatchKind(existingKind, matchKind)
			newScore := max(existingScore, score)
			newReason := reason
			if newScore == existingScore && existingStatus == DupStatusOpen && newKind == existingKind {
				return false, nil
			}
			_, err = tx.ExecContext(ctx, `
				UPDATE duplicate_pairs
				SET score = ?, reason = ?, match_kind = ?, status = ?, updated_at = ?
				WHERE id = ?`,
				newScore, newReason, newKind, DupStatusOpen, now, existingID,
			)
			return existingStatus != DupStatusOpen, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO duplicate_pairs (
				left_item_id, right_item_id, score, reason, match_kind, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			leftItemID, rightItemID, score, reason, matchKind, DupStatusOpen, now, now,
		)
		return err == nil, err
	}

	if rightRejectedID > 0 {
		var existingID int64
		var existingStatus string
		err := tx.QueryRowContext(ctx, `
			SELECT id, status FROM duplicate_pairs
			WHERE left_item_id = ? AND right_rejected_id = ?`,
			leftItemID, rightRejectedID,
		).Scan(&existingID, &existingStatus)
		if err == nil {
			if existingStatus == DupStatusKeptBoth {
				return false, nil
			}
			if existingStatus == DupStatusOpen {
				return false, nil
			}
			_, err = tx.ExecContext(ctx, `
				UPDATE duplicate_pairs SET score = ?, reason = ?, match_kind = ?, status = ?, updated_at = ?
				WHERE id = ?`,
				score, reason, matchKind, DupStatusOpen, now, existingID,
			)
			return err == nil, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO duplicate_pairs (
				left_item_id, right_rejected_id, score, reason, match_kind, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			leftItemID, rightRejectedID, score, reason, matchKind, DupStatusOpen, now, now,
		)
		return err == nil, err
	}

	return false, nil
}

// GetDuplicatePair loads one duplicate_pairs row hydrated with full item details.
func (s *Store) GetDuplicatePair(ctx context.Context, id int64) (DuplicatePair, error) {
	var p DuplicatePair
	err := s.read.QueryRowContext(ctx, `
		SELECT id, left_item_id, COALESCE(right_item_id, 0), COALESCE(right_rejected_id, 0),
		       score, reason, match_kind, status, created_at, updated_at
		FROM duplicate_pairs WHERE id = ?`, id,
	).Scan(&p.ID, &p.LeftItemID, &p.RightItemID, &p.RightRejectedID,
		&p.Score, &p.Reason, &p.MatchKind, &p.Status, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DuplicatePair{}, ErrNotFound
	}
	if err != nil {
		return DuplicatePair{}, err
	}
	slice := []DuplicatePair{p}
	if err := s.hydrateDuplicatePairs(ctx, slice); err != nil {
		return DuplicatePair{}, err
	}
	return slice[0], nil
}

// pairOrderSQL puts the surest matches first.
const pairOrderSQL = `
	ORDER BY CASE dp.match_kind WHEN 'exact' THEN 0 WHEN 'duplicate' THEN 1 ELSE 2 END ASC,
	         dp.score DESC, dp.id ASC`

// pairsSQL is the open and the decided pairs with their items.
const pairsSQL = `
	FROM duplicate_pairs dp
	JOIN items li ON li.id = dp.left_item_id
	LEFT JOIN items ri ON ri.id = dp.right_item_id`

// where returns the condition on pairsSQL for the pairs that f selects, and its
// arguments.
func (f DuplicatePairFilter) where() (string, []any) {
	clauses := []string{"dp.status = ?"}
	args := []any{cmp.Or(f.Status, DupStatusOpen)}

	switch f.MatchKind {
	case DupMatchDuplicate:
		clauses = append(clauses, "dp.match_kind IN ('exact', 'duplicate')")
	case DupMatchExact:
		clauses = append(clauses, "dp.match_kind = 'exact'")
	case DupMatchSimilar:
		clauses = append(clauses, "dp.match_kind = 'similar'")
	}

	switch f.Scope {
	case "library":
		clauses = append(clauses, "li.status = 'approved' AND ri.status = 'approved'")
	case "queue":
		clauses = append(clauses, "(li.status <> 'approved' OR dp.right_rejected_id IS NOT NULL OR COALESCE(ri.status, '') <> 'approved')")
	}

	if f.CreatorID > 0 {
		clauses = append(clauses, "(li.creator_id = ? OR COALESCE(ri.creator_id, 0) = ?)")
		args = append(args, f.CreatorID, f.CreatorID)
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// ListDuplicatePairs queries duplicate_pairs matching f, hydrated with full items and categories.
func (s *Store) ListDuplicatePairs(ctx context.Context, f DuplicatePairFilter) ([]DuplicatePair, int, error) {
	whereSQL, args := f.where()

	var total int
	if err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) `+pairsSQL+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count duplicate pairs: %w", err)
	}

	qSQL := `
		SELECT dp.id, dp.left_item_id, COALESCE(dp.right_item_id, 0), COALESCE(dp.right_rejected_id, 0),
		       dp.score, dp.reason, dp.match_kind, dp.status, dp.created_at, dp.updated_at ` +
		pairsSQL + whereSQL + pairOrderSQL

	qArgs := slices.Clone(args)
	if f.Limit > 0 {
		qSQL += ` LIMIT ? OFFSET ?`
		qArgs = append(qArgs, f.Limit, max(0, f.Offset))
	}

	rows, err := s.read.QueryContext(ctx, qSQL, qArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list duplicate pairs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var pairs []DuplicatePair
	for rows.Next() {
		var p DuplicatePair
		if err := rows.Scan(&p.ID, &p.LeftItemID, &p.RightItemID, &p.RightRejectedID,
			&p.Score, &p.Reason, &p.MatchKind, &p.Status, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, 0, err
		}
		pairs = append(pairs, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(pairs) > 0 {
		if err := s.hydrateDuplicatePairs(ctx, pairs); err != nil {
			return nil, 0, err
		}
	}
	return pairs, total, nil
}

// OpenPairs returns the IDs of the pairs that wait for a decision, in the order
// of ListDuplicatePairs.
func (s *Store) OpenPairs(ctx context.Context) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT dp.id FROM duplicate_pairs dp
		JOIN items li ON li.id = dp.left_item_id
		WHERE dp.status = ?`+pairOrderSQL, DupStatusOpen)
	if err != nil {
		return nil, fmt.Errorf("list open pairs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DuplicatePairCounts returns open pair counts split by kind and scope for filter tabs.
func (s *Store) DuplicatePairCounts(ctx context.Context) (DuplicateCounts, error) {
	var c DuplicateCounts
	err := s.read.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN dp.match_kind IN ('exact', 'duplicate') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN dp.match_kind = 'similar' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN li.status = 'approved' AND COALESCE(ri.status, '') = 'approved' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN li.status <> 'approved' OR dp.right_rejected_id IS NOT NULL OR COALESCE(ri.status, '') <> 'approved' THEN 1 ELSE 0 END), 0)`+pairsSQL+`
		WHERE dp.status = ?`, DupStatusOpen,
	).Scan(&c.Total, &c.Duplicates, &c.Similar, &c.LibraryOnly, &c.Queue)
	return c, err
}

// SetDuplicatePairStatus updates a duplicate_pairs row's status (e.g. kept_both or resolved).
func (s *Store) SetDuplicatePairStatus(ctx context.Context, id int64, status string) error {
	res, err := s.write.ExecContext(ctx,
		`UPDATE duplicate_pairs SET status = ?, updated_at = ? WHERE id = ?`,
		status, nowUTC(), id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// clearable is where for the pairs that ClearOpenSimilarPairs takes.
func (f DuplicatePairFilter) clearable() (string, []any) {
	f.Status = DupStatusOpen
	whereSQL, args := f.where()
	return whereSQL + ` AND dp.match_kind = 'similar' AND 'downloading' NOT IN (li.status, COALESCE(ri.status, ''))`, args
}

// CountClearablePairs returns how many pairs ClearOpenSimilarPairs would delete.
func (s *Store) CountClearablePairs(ctx context.Context, f DuplicatePairFilter) (int, error) {
	whereSQL, args := f.clearable()
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) `+pairsSQL+whereSQL, args...).Scan(&n)
	return n, err
}

// ClearOpenSimilarPairs deletes the open 'similar' pairs that f selects without marking them kept_both.
// It leaves those that wait for a download, which are decided on already.
func (s *Store) ClearOpenSimilarPairs(ctx context.Context, f DuplicatePairFilter) (int64, error) {
	whereSQL, args := f.clearable()
	res, err := s.write.ExecContext(ctx, `DELETE FROM duplicate_pairs WHERE id IN (SELECT dp.id `+pairsSQL+whereSQL+`)`, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// CountOtherOpenPairsForItem reports how many OTHER open duplicate_pairs reference itemID.
func (s *Store) CountOtherOpenPairsForItem(ctx context.Context, excludePairID, itemID int64) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM duplicate_pairs
		WHERE status = ? AND id <> ? AND (left_item_id = ? OR right_item_id = ?)`,
		DupStatusOpen, excludePairID, itemID, itemID,
	).Scan(&n)
	return n, err
}

// QueueChunks returns non-duplicate active queue counts grouped by (platform, media_type)
// and by category so the approval queue can be worked one chunk at a time.
func (s *Store) QueueChunks(ctx context.Context, statuses []string, creatorID, categoryID int64) ([]QueueChunk, []CategoryChunk, error) {
	if len(statuses) == 0 {
		statuses = []string{StatusPending, StatusDownloading, StatusFailed}
	}
	ph := make([]string, len(statuses))
	baseArgs := make([]any, 0, len(statuses)+2)
	for i, st := range statuses {
		ph[i] = "?"
		baseArgs = append(baseArgs, st)
	}
	baseWhere := `
		WHERE i.status IN (` + strings.Join(ph, ",") + `)
		  AND NOT EXISTS (
		      SELECT 1 FROM duplicate_pairs dp
		      WHERE dp.status = 'open' AND (dp.left_item_id = i.id OR dp.right_item_id = i.id)
		  )`
	if creatorID > 0 {
		baseWhere += ` AND i.creator_id = ?`
		baseArgs = append(baseArgs, creatorID)
	}

	chunkWhere := baseWhere
	chunkArgs := slices.Clone(baseArgs)
	if categoryID > 0 {
		chunkWhere += ` AND EXISTS (SELECT 1 FROM item_categories ic WHERE ic.item_id = i.id AND ic.category_id = ?)`
		chunkArgs = append(chunkArgs, categoryID)
	}

	rows, err := s.read.QueryContext(ctx, `
		SELECT i.platform, i.media_type, COUNT(*)
		FROM items i`+chunkWhere+`
		GROUP BY i.platform, i.media_type
		ORDER BY
			CASE i.platform WHEN 'youtube' THEN 0 WHEN 'twitter' THEN 1 WHEN 'instagram' THEN 2 ELSE 3 END ASC,
			CASE i.media_type WHEN 'short' THEN 0 WHEN 'image' THEN 1 ELSE 2 END ASC`,
		chunkArgs...,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("queue chunks: %w", err)
	}
	var chunks []QueueChunk
	for rows.Next() {
		var qc QueueChunk
		if err := rows.Scan(&qc.Platform, &qc.MediaType, &qc.Count); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		chunks = append(chunks, qc)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()

	catRows, err := s.read.QueryContext(ctx, `
		SELECT cat.id, cat.name, cat.slug, cat.color, cat.created_at, COUNT(DISTINCT i.id)
		FROM categories cat
		JOIN item_categories ic ON ic.category_id = cat.id
		JOIN items i ON i.id = ic.item_id`+baseWhere+`
		GROUP BY cat.id
		ORDER BY LOWER(cat.name) ASC`,
		baseArgs...,
	)
	if err != nil {
		return chunks, nil, fmt.Errorf("queue category chunks: %w", err)
	}
	defer func() { _ = catRows.Close() }()

	var catChunks []CategoryChunk
	for catRows.Next() {
		var cc CategoryChunk
		if err := catRows.Scan(&cc.Category.ID, &cc.Category.Name, &cc.Category.Slug, &cc.Category.Color, &cc.Category.CreatedAt, &cc.Count); err != nil {
			return chunks, nil, err
		}
		catChunks = append(catChunks, cc)
	}
	return chunks, catChunks, catRows.Err()
}

func (s *Store) hydrateDuplicatePairs(ctx context.Context, pairs []DuplicatePair) error {
	itemIDs := make([]int64, 0, len(pairs)*2)
	rejIDs := make([]int64, 0)
	seenItem := make(map[int64]bool)
	seenRej := make(map[int64]bool)

	for _, p := range pairs {
		if p.LeftItemID > 0 && !seenItem[p.LeftItemID] {
			seenItem[p.LeftItemID] = true
			itemIDs = append(itemIDs, p.LeftItemID)
		}
		if p.RightItemID > 0 && !seenItem[p.RightItemID] {
			seenItem[p.RightItemID] = true
			itemIDs = append(itemIDs, p.RightItemID)
		}
		if p.RightRejectedID > 0 && !seenRej[p.RightRejectedID] {
			seenRej[p.RightRejectedID] = true
			rejIDs = append(rejIDs, p.RightRejectedID)
		}
	}

	itemsByID := make(map[int64]*Item, len(itemIDs))
	if len(itemIDs) > 0 {
		ph := make([]string, len(itemIDs))
		args := make([]any, len(itemIDs))
		for i, id := range itemIDs {
			ph[i] = "?"
			args[i] = id
		}
		q := `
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
			WHERE i.id IN (` + strings.Join(ph, ",") + `)`
		rows, err := s.read.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("hydrate pair items: %w", err)
		}
		for rows.Next() {
			it, err := scanItem(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			cp := it
			itemsByID[cp.ID] = &cp
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		catMap, err := s.loadCategoriesForItems(ctx, itemIDs)
		if err != nil {
			return err
		}
		for id, it := range itemsByID {
			it.Categories = catMap[id]
		}
	}

	rejsByID := make(map[int64]*RejectedSource, len(rejIDs))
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
		rows, err := s.read.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("hydrate pair rejected: %w", err)
		}
		for rows.Next() {
			var r RejectedSource
			if err := rows.Scan(&r.ID, &r.Platform, &r.SourceItemID, &r.SourceURL, &r.CanonicalURL, &r.Title, &r.CreatorName, &r.RejectedAt,
				&r.MediaType, &r.DurationSeconds, &r.ContentSHA256, &r.PHash); err != nil {
				_ = rows.Close()
				return err
			}
			cp := r
			rejsByID[cp.ID] = &cp
		}
		_ = rows.Close()
	}

	for i := range pairs {
		pairs[i].LeftItem = itemsByID[pairs[i].LeftItemID]
		if pairs[i].RightItemID > 0 {
			pairs[i].RightItem = itemsByID[pairs[i].RightItemID]
		}
		if pairs[i].RightRejectedID > 0 {
			pairs[i].RightRejected = rejsByID[pairs[i].RightRejectedID]
		}
	}
	return nil
}

func inferMatchKind(score int, reason string) string {
	lower := strings.ToLower(reason)
	if score >= 100 && strings.Contains(lower, "exact") {
		return DupMatchExact
	}
	if strings.Contains(lower, "similar") {
		return DupMatchSimilar
	}
	return DupMatchDuplicate
}

func strongerMatchKind(a, b string) string {
	rank := func(k string) int {
		switch k {
		case DupMatchExact:
			return 3
		case DupMatchDuplicate:
			return 2
		default:
			return 1
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// RecordRejectedSource inserts a tombstone directly into rejected_sources
// (used when auto-skipping an exact SHA-256 duplicate before queuing it).
func (s *Store) RecordRejectedSource(ctx context.Context, r RejectedSource) error {
	now := nowUTC()
	_, err := s.write.ExecContext(ctx, `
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
		rows, err := s.read.QueryContext(ctx, q, args...)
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
		rows, err := s.read.QueryContext(ctx, q, args...)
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
