package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const rejectedEffectiveMediaTypeSQL = `COALESCE(
	NULLIF(r.media_type, ''),
	NULLIF(i.media_type, ''),
	CASE
		WHEN LOWER(r.source_url) LIKE '%/shorts/%' OR LOWER(r.source_url) LIKE '%/reel/%' THEN 'short'
		ELSE 'video'
	END
)`

// GetRejectedSource loads one rejected_sources row joined with any retained
// items metadata (remote_media_url, dimensions, creator_id, source_id).
func (s *Store) GetRejectedSource(ctx context.Context, id int64) (RejectedSource, error) {
	var r RejectedSource
	err := s.read.QueryRowContext(ctx, `
		SELECT r.id, r.platform, r.source_item_id, r.source_url, r.canonical_url,
		       r.title, r.creator_name, r.rejected_at,
		       `+rejectedEffectiveMediaTypeSQL+`,
		       CASE WHEN r.duration_seconds > 0 THEN r.duration_seconds ELSE COALESCE(i.duration_seconds, 0) END,
		       r.content_sha256, r.phash,
		       COALESCE(i.id, 0), COALESCE(i.creator_id, 0), COALESCE(i.source_id, 0),
		       COALESCE(i.remote_media_url, ''), COALESCE(i.width, 0), COALESCE(i.height, 0),
		       COALESCE(i.published_at, ''), COALESCE(i.description, '')
		FROM rejected_sources r
		LEFT JOIN items i ON i.platform = r.platform AND i.source_item_id = r.source_item_id
		WHERE r.id = ?`, id,
	).Scan(
		&r.ID, &r.Platform, &r.SourceItemID, &r.SourceURL, &r.CanonicalURL,
		&r.Title, &r.CreatorName, &r.RejectedAt,
		&r.MediaType, &r.DurationSeconds,
		&r.ContentSHA256, &r.PHash,
		&r.ItemID, &r.CreatorID, &r.SourceID,
		&r.RemoteMediaURL, &r.Width, &r.Height,
		&r.PublishedAt, &r.Description,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RejectedSource{}, ErrNotFound
	}
	return r, err
}

// ListRejectedFiltered returns rejected tombstones matching f (enriched with
// retained items metadata) and the total matching count.
func (s *Store) ListRejectedFiltered(ctx context.Context, f RejectedFilter) ([]RejectedSource, int, error) {
	where, args := buildRejectedWhere(f)
	fromSQL := `
		FROM rejected_sources r
		LEFT JOIN items i ON i.platform = r.platform AND i.source_item_id = r.source_item_id`

	var total int
	if err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) `+fromSQL+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count rejected sources: %w", err)
	}

	qSQL := `
		SELECT r.id, r.platform, r.source_item_id, r.source_url, r.canonical_url,
		       r.title, r.creator_name, r.rejected_at,
		       ` + rejectedEffectiveMediaTypeSQL + `,
		       CASE WHEN r.duration_seconds > 0 THEN r.duration_seconds ELSE COALESCE(i.duration_seconds, 0) END,
		       r.content_sha256, r.phash,
		       COALESCE(i.id, 0), COALESCE(i.creator_id, 0), COALESCE(i.source_id, 0),
		       COALESCE(i.remote_media_url, ''), COALESCE(i.width, 0), COALESCE(i.height, 0),
		       COALESCE(i.published_at, ''), COALESCE(i.description, '') ` +
		fromSQL + where + `
		ORDER BY r.rejected_at DESC, r.id DESC`

	qArgs := slices.Clone(args)
	if f.Limit > 0 {
		qSQL += ` LIMIT ? OFFSET ?`
		qArgs = append(qArgs, f.Limit, max(0, f.Offset))
	}

	rows, err := s.read.QueryContext(ctx, qSQL, qArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list rejected filtered: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []RejectedSource
	for rows.Next() {
		var r RejectedSource
		if err := rows.Scan(
			&r.ID, &r.Platform, &r.SourceItemID, &r.SourceURL, &r.CanonicalURL,
			&r.Title, &r.CreatorName, &r.RejectedAt,
			&r.MediaType, &r.DurationSeconds,
			&r.ContentSHA256, &r.PHash,
			&r.ItemID, &r.CreatorID, &r.SourceID,
			&r.RemoteMediaURL, &r.Width, &r.Height,
			&r.PublishedAt, &r.Description,
		); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// RejectedChunks returns rejected tombstone counts grouped by (platform, media_type)
// so users can review one chunk of the deny list at a time (e.g. Instagram Images).
func (s *Store) RejectedChunks(ctx context.Context, creatorName string, hideAutoDupes bool) ([]QueueChunk, error) {
	where, args := buildRejectedWhere(RejectedFilter{
		CreatorName:   creatorName,
		HideAutoDupes: hideAutoDupes,
	})
	rows, err := s.read.QueryContext(ctx, `
		SELECT r.platform, `+rejectedEffectiveMediaTypeSQL+` AS mt, COUNT(*)
		FROM rejected_sources r
		LEFT JOIN items i ON i.platform = r.platform AND i.source_item_id = r.source_item_id`+where+`
		GROUP BY r.platform, mt
		ORDER BY
			CASE r.platform WHEN 'youtube' THEN 0 WHEN 'twitter' THEN 1 WHEN 'instagram' THEN 2 ELSE 3 END ASC,
			CASE mt WHEN 'short' THEN 0 WHEN 'image' THEN 1 ELSE 2 END ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("rejected chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var chunks []QueueChunk
	for rows.Next() {
		var qc QueueChunk
		if err := rows.Scan(&qc.Platform, &qc.MediaType, &qc.Count); err != nil {
			return nil, err
		}
		chunks = append(chunks, qc)
	}
	return chunks, rows.Err()
}

// PrepareRejectedForApproval atomically removes the rejected_sources tombstone
// and restores (or inserts) the corresponding items row ready for ApproveItem,
// without deleting existing item metadata or failing on sibling carousel URLs.
func (s *Store) PrepareRejectedForApproval(ctx context.Context, rej RejectedSource, creatorID int64, title, remoteMediaURL string) (int64, error) {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM rejected_sources WHERE id = ?`, rej.ID)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return 0, ErrNotFound
	}

	remote := strings.TrimSpace(remoteMediaURL)
	if rej.ItemID > 0 {
		upd, err := tx.ExecContext(ctx, `
			UPDATE items SET
				status = ?,
				error_message = '',
				remote_media_url = CASE WHEN ? <> '' THEN ? ELSE remote_media_url END
			WHERE id = ?`,
			StatusPending, remote, remote, rej.ItemID,
		)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		if n, _ := upd.RowsAffected(); n > 0 {
			if err := tx.Commit(); err != nil {
				return 0, err
			}
			return rej.ItemID, nil
		}
	}

	now := nowUTC()
	var srcID any
	if rej.SourceID > 0 {
		srcID = rej.SourceID
	}
	mediaType := rej.MediaType
	if mediaType == "" {
		mediaType = MediaVideo
	}
	ins, err := tx.ExecContext(ctx, `
		INSERT INTO items (
			creator_id, source_id, platform, source_item_id,
			source_url, canonical_url, title, description,
			media_type, status, published_at, fetched_at,
			remote_media_url, width, height, duration_seconds
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		creatorID, srcID, rej.Platform, rej.SourceItemID,
		rej.SourceURL, rej.CanonicalURL, strings.TrimSpace(title), strings.TrimSpace(rej.Description),
		mediaType, StatusPending, strings.TrimSpace(rej.PublishedAt), now,
		remote, rej.Width, rej.Height, rej.DurationSeconds,
	)
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("insert restored rejected item: %w", err)
	}
	itemID, err := ins.LastInsertId()
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO item_categories (item_id, category_id)
		SELECT ?, category_id FROM creator_categories WHERE creator_id = ?`, itemID, creatorID); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return itemID, nil
}

// FindCreatorByName looks up a creator case-insensitively by name.
func (s *Store) FindCreatorByName(ctx context.Context, name string) (Creator, error) {
	var id int64
	err := s.read.QueryRowContext(ctx, `SELECT id FROM creators WHERE LOWER(name) = LOWER(?) LIMIT 1`, strings.TrimSpace(name)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Creator{}, ErrNotFound
	}
	if err != nil {
		return Creator{}, err
	}
	return s.GetCreator(ctx, id)
}

func buildRejectedWhere(f RejectedFilter) (string, []any) {
	var clauses []string
	var args []any

	if f.Platform != "" {
		clauses = append(clauses, "r.platform = ?")
		args = append(args, normalizePlatform(f.Platform))
	}
	if f.MediaType != "" {
		clauses = append(clauses, rejectedEffectiveMediaTypeSQL+" = ?")
		args = append(args, f.MediaType)
	}
	if cn := strings.TrimSpace(f.CreatorName); cn != "" {
		clauses = append(clauses, "LOWER(r.creator_name) = LOWER(?)")
		args = append(args, cn)
	}
	if f.HideAutoDupes {
		clauses = append(clauses, "r.title NOT LIKE '[Exact duplicate]%' AND r.title NOT LIKE '[Replaced by higher-quality copy]%'")
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, `(r.title LIKE ? OR r.creator_name LIKE ? OR r.source_url LIKE ? OR r.source_item_id LIKE ?)`)
		args = append(args, like, like, like, like)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}
