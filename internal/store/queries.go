package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Counts returns high-level entity and queue counters.
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	rows, err := s.read.QueryContext(ctx, `SELECT status, COUNT(*) FROM items GROUP BY status`)
	if err != nil {
		return c, fmt.Errorf("count items by status: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return c, fmt.Errorf("scan item count: %w", err)
		}
		switch status {
		case StatusPending:
			c.Pending = n
		case StatusDownloading:
			c.Downloading = n
		case StatusApproved:
			c.Approved = n
		case StatusFailed:
			c.Failed = n
		}
	}
	if err := rows.Err(); err != nil {
		return c, err
	}
	_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM rejected_sources`).Scan(&c.Rejected)
	_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM duplicate_pairs WHERE status = ?`, DupStatusOpen).Scan(&c.OpenDuplicatePairs)
	_ = s.read.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM items i
		WHERE i.status IN ('pending','downloading','failed')
		  AND NOT EXISTS (
		      SELECT 1 FROM duplicate_pairs dp
		      WHERE dp.status = 'open' AND (dp.left_item_id = i.id OR dp.right_item_id = i.id)
		  )`).Scan(&c.QueueClean)
	_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM creators`).Scan(&c.Creators)
	_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources`).Scan(&c.Sources)
	_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM categories`).Scan(&c.Categories)
	return c, nil
}

// --- Creators ---

// CreateCreator inserts a new creator with optional default categories.
func (s *Store) CreateCreator(ctx context.Context, name, notes string, categoryIDs []int64) (Creator, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Creator{}, errors.New("creator name is required")
	}
	slug, err := s.uniqueSlug(ctx, "creators", Slugify(name), 0)
	if err != nil {
		return Creator{}, err
	}
	now := nowUTC()

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return Creator{}, fmt.Errorf("begin create creator: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO creators (name, slug, notes, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		name, slug, strings.TrimSpace(notes), now, now,
	)
	if err != nil {
		_ = tx.Rollback()
		return Creator{}, fmt.Errorf("insert creator: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		_ = tx.Rollback()
		return Creator{}, err
	}
	for _, catID := range categoryIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO creator_categories (creator_id, category_id) VALUES (?, ?)`,
			id, catID,
		); err != nil {
			_ = tx.Rollback()
			return Creator{}, fmt.Errorf("attach creator category: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Creator{}, fmt.Errorf("commit create creator: %w", err)
	}
	return s.GetCreator(ctx, id)
}

// UpdateCreator updates a creator's name, notes, and default categories.
func (s *Store) UpdateCreator(ctx context.Context, id int64, name, notes string, categoryIDs []int64) error {
	defer s.itemsChanged()
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("creator name is required")
	}
	slug, err := s.uniqueSlug(ctx, "creators", Slugify(name), id)
	if err != nil {
		return err
	}
	now := nowUTC()

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE creators SET name = ?, slug = ?, notes = ?, updated_at = ? WHERE id = ?`,
		name, slug, strings.TrimSpace(notes), now, id,
	)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("update creator: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM creator_categories WHERE creator_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, catID := range categoryIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO creator_categories (creator_id, category_id) SELECT ?, id FROM categories WHERE id = ?`,
			id, catID,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// DeleteCreator removes a creator and returns relative file paths of its items
// so the caller can remove files from disk. Rejected source tombstones persist.
func (s *Store) DeleteCreator(ctx context.Context, id int64) ([]RejectCleanup, error) {
	defer s.itemsChanged()
	rows, err := s.read.QueryContext(ctx, `SELECT staged_path, library_path, thumb_path FROM items WHERE creator_id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("list creator files: %w", err)
	}
	var cleanups []RejectCleanup
	for rows.Next() {
		var rc RejectCleanup
		if err := rows.Scan(&rc.StagedPath, &rc.LibraryPath, &rc.ThumbPath); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cleanups = append(cleanups, rc)
	}
	_ = rows.Close()

	res, err := s.write.ExecContext(ctx, `DELETE FROM creators WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("delete creator: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return cleanups, nil
}

// GetCreator loads a creator with its sources and default categories.
func (s *Store) GetCreator(ctx context.Context, id int64) (Creator, error) {
	var c Creator
	err := s.read.QueryRowContext(ctx, `
		SELECT c.id, c.name, c.slug, c.notes, c.created_at, c.updated_at,
		       COALESCE((SELECT COUNT(*) FROM items i WHERE i.creator_id = c.id AND i.status IN ('pending','downloading','failed')), 0),
		       COALESCE((SELECT COUNT(*) FROM items i WHERE i.creator_id = c.id AND i.status = 'approved'), 0)
		FROM creators c
		WHERE c.id = ?`, id).
		Scan(&c.ID, &c.Name, &c.Slug, &c.Notes, &c.CreatedAt, &c.UpdatedAt, &c.PendingCount, &c.ApprovedCount)
	if errors.Is(err, sql.ErrNoRows) {
		return Creator{}, ErrNotFound
	}
	if err != nil {
		return Creator{}, fmt.Errorf("get creator: %w", err)
	}
	sources, err := s.ListSourcesByCreator(ctx, c.ID)
	if err != nil {
		return Creator{}, err
	}
	c.Sources = sources
	cats, err := s.ListCreatorCategories(ctx, c.ID)
	if err != nil {
		return Creator{}, err
	}
	c.Categories = cats
	return c, nil
}

// ListCreators returns all creators sorted by name with their sources and categories.
func (s *Store) ListCreators(ctx context.Context) ([]Creator, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT c.id, c.name, c.slug, c.notes, c.created_at, c.updated_at,
		       COALESCE((SELECT COUNT(*) FROM items i WHERE i.creator_id = c.id AND i.status IN ('pending','downloading','failed')), 0),
		       COALESCE((SELECT COUNT(*) FROM items i WHERE i.creator_id = c.id AND i.status = 'approved'), 0)
		FROM creators c
		ORDER BY LOWER(c.name) ASC`)
	if err != nil {
		return nil, fmt.Errorf("list creators: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var creators []Creator
	for rows.Next() {
		var c Creator
		if err := rows.Scan(&c.ID, &c.Name, &c.Slug, &c.Notes, &c.CreatedAt, &c.UpdatedAt, &c.PendingCount, &c.ApprovedCount); err != nil {
			return nil, fmt.Errorf("scan creator: %w", err)
		}
		creators = append(creators, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range creators {
		sources, err := s.ListSourcesByCreator(ctx, creators[i].ID)
		if err != nil {
			return nil, err
		}
		creators[i].Sources = sources
		cats, err := s.ListCreatorCategories(ctx, creators[i].ID)
		if err != nil {
			return nil, err
		}
		creators[i].Categories = cats
	}
	return creators, nil
}

// ListCreatorCategories returns default categories attached to a creator.
func (s *Store) ListCreatorCategories(ctx context.Context, creatorID int64) ([]Category, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT cat.id, cat.name, cat.slug, cat.color, cat.created_at
		FROM categories cat
		JOIN creator_categories cc ON cc.category_id = cat.id
		WHERE cc.creator_id = ?
		ORDER BY LOWER(cat.name) ASC`, creatorID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Category
	for rows.Next() {
		var c Category
		if err := rows.Scan(&c.ID, &c.Name, &c.Slug, &c.Color, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Sources ---

// CreateSource adds a platform feed/channel/profile to a creator.
func (s *Store) CreateSource(ctx context.Context, src Source) (Source, error) {
	src.Platform = normalizePlatform(src.Platform)
	src.InputURL = strings.TrimSpace(src.InputURL)
	if src.InputURL == "" {
		return Source{}, errors.New("source URL or handle is required")
	}
	if src.Extractor == "" {
		src.Extractor = ExtractorAuto
	}
	if src.Label == "" {
		src.Label = src.InputURL
	}
	now := nowUTC()
	res, err := s.write.ExecContext(ctx, `
		INSERT INTO sources (
			creator_id, platform, label, input_url,
			include_videos, include_shorts, include_images,
			stage_videos, max_video_height,
			cookies_from_browser, cookies_file, extractor, enabled,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		src.CreatorID, src.Platform, strings.TrimSpace(src.Label), src.InputURL,
		boolToInt(src.IncludeVideos), boolToInt(src.IncludeShorts), boolToInt(src.IncludeImages),
		boolToInt(src.StageVideos), src.MaxVideoHeight,
		strings.TrimSpace(src.CookiesFromBrowser), strings.TrimSpace(src.CookiesFile),
		src.Extractor, boolToInt(src.Enabled), now, now,
	)
	if err != nil {
		return Source{}, fmt.Errorf("insert source: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Source{}, err
	}
	return s.GetSource(ctx, id)
}

// UpdateSource updates an existing source's settings.
func (s *Store) UpdateSource(ctx context.Context, src Source) error {
	src.Platform = normalizePlatform(src.Platform)
	src.InputURL = strings.TrimSpace(src.InputURL)
	if src.InputURL == "" {
		return errors.New("source URL or handle is required")
	}
	if src.Extractor == "" {
		src.Extractor = ExtractorAuto
	}
	// Pulls stop at posts sift already has, so posts that the new settings let in
	// need a pull like the first one.
	res, err := s.write.ExecContext(ctx, `
		UPDATE sources SET
			last_pulled_at = CASE
				WHEN input_url <> ? OR include_videos < ? OR include_shorts < ? OR include_images < ? THEN ''
				ELSE last_pulled_at
			END,
			platform = ?, label = ?, input_url = ?,
			include_videos = ?, include_shorts = ?, include_images = ?,
			stage_videos = ?, max_video_height = ?,
			cookies_from_browser = ?, cookies_file = ?, extractor = ?, enabled = ?,
			updated_at = ?
		WHERE id = ?`,
		src.InputURL, boolToInt(src.IncludeVideos), boolToInt(src.IncludeShorts), boolToInt(src.IncludeImages),
		src.Platform, strings.TrimSpace(src.Label), src.InputURL,
		boolToInt(src.IncludeVideos), boolToInt(src.IncludeShorts), boolToInt(src.IncludeImages),
		boolToInt(src.StageVideos), src.MaxVideoHeight,
		strings.TrimSpace(src.CookiesFromBrowser), strings.TrimSpace(src.CookiesFile),
		src.Extractor, boolToInt(src.Enabled), nowUTC(), src.ID,
	)
	if err != nil {
		return fmt.Errorf("update source: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSource deletes a source by ID (existing items keep their creator link).
func (s *Store) DeleteSource(ctx context.Context, id int64) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM sources WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete source: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetSource loads one source joined with its creator name and slug.
func (s *Store) GetSource(ctx context.Context, id int64) (Source, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT s.id, s.creator_id, c.name, c.slug, s.platform, s.label, s.input_url,
		       s.include_videos, s.include_shorts, s.include_images,
		       s.stage_videos, s.max_video_height,
		       s.cookies_from_browser, s.cookies_file, s.extractor, s.enabled,
		       s.last_pulled_at, s.last_error, s.created_at, s.updated_at
		FROM sources s
		JOIN creators c ON c.id = s.creator_id
		WHERE s.id = ?`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Source{}, ErrNotFound
	}
	return src, err
}

// ListSourcesByCreator returns all sources for a creator.
func (s *Store) ListSourcesByCreator(ctx context.Context, creatorID int64) ([]Source, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT s.id, s.creator_id, c.name, c.slug, s.platform, s.label, s.input_url,
		       s.include_videos, s.include_shorts, s.include_images,
		       s.stage_videos, s.max_video_height,
		       s.cookies_from_browser, s.cookies_file, s.extractor, s.enabled,
		       s.last_pulled_at, s.last_error, s.created_at, s.updated_at
		FROM sources s
		JOIN creators c ON c.id = s.creator_id
		WHERE s.creator_id = ?
		ORDER BY s.id ASC`, creatorID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// ListEnabledSources returns every enabled source across all creators.
func (s *Store) ListEnabledSources(ctx context.Context) ([]Source, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT s.id, s.creator_id, c.name, c.slug, s.platform, s.label, s.input_url,
		       s.include_videos, s.include_shorts, s.include_images,
		       s.stage_videos, s.max_video_height,
		       s.cookies_from_browser, s.cookies_file, s.extractor, s.enabled,
		       s.last_pulled_at, s.last_error, s.created_at, s.updated_at
		FROM sources s
		JOIN creators c ON c.id = s.creator_id
		WHERE s.enabled = 1
		ORDER BY c.name ASC, s.id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// MarkSourcePulled records the outcome of a pull of a source, given as it was
// when the pull started. If it asks for more by now, the next pull is a full one.
func (s *Store) MarkSourcePulled(ctx context.Context, pulled Source, errMsg string) error {
	_, err := s.write.ExecContext(ctx, `
		UPDATE sources SET
			last_pulled_at = CASE
				WHEN input_url <> ? OR include_videos > ? OR include_shorts > ? OR include_images > ? THEN ''
				ELSE ?
			END,
			last_error = ?, updated_at = ?
		WHERE id = ?`,
		pulled.InputURL, boolToInt(pulled.IncludeVideos), boolToInt(pulled.IncludeShorts), boolToInt(pulled.IncludeImages),
		nowUTC(), strings.TrimSpace(errMsg), nowUTC(), pulled.ID,
	)
	return err
}

// RecordFailedPost remembers that a pull could not save a post of a source, and
// reports whether that is the first time.
func (s *Store) RecordFailedPost(ctx context.Context, sourceID int64, sourceItemID string) (bool, error) {
	res, err := s.write.ExecContext(ctx,
		`INSERT OR IGNORE INTO failed_posts (source_id, source_item_id) VALUES (?, ?)`, sourceID, sourceItemID)
	if err != nil {
		return false, fmt.Errorf("record failed post: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- Categories ---

// CreateCategory adds a named category/tag.
func (s *Store) CreateCategory(ctx context.Context, name, color string) (Category, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Category{}, errors.New("category name is required")
	}
	color = sanitizeColor(color)
	slug, err := s.uniqueSlug(ctx, "categories", Slugify(name), 0)
	if err != nil {
		return Category{}, err
	}
	now := nowUTC()
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO categories (name, slug, color, created_at) VALUES (?, ?, ?, ?)`,
		name, slug, color, now,
	)
	if err != nil {
		return Category{}, categoryError("insert category", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Category{}, err
	}
	return Category{ID: id, Name: name, Slug: slug, Color: color, CreatedAt: now}, nil
}

// UpdateCategory renames or recolors a category.
func (s *Store) UpdateCategory(ctx context.Context, id int64, name, color string) error {
	defer s.itemsChanged()
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("category name is required")
	}
	slug, err := s.uniqueSlug(ctx, "categories", Slugify(name), id)
	if err != nil {
		return err
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE categories SET name = ?, slug = ?, color = ? WHERE id = ?`,
		name, slug, sanitizeColor(color), id,
	)
	if err != nil {
		return categoryError("update category", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// categoryError says in plain words that a name is taken.
func categoryError(doing string, err error) error {
	var dbErr *sqlite.Error
	if errors.As(err, &dbErr) && dbErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return errors.New("there is already a category with this name")
	}
	return fmt.Errorf("%s: %w", doing, err)
}

// DeleteCategory removes a category and its item/creator associations.
func (s *Store) DeleteCategory(ctx context.Context, id int64) error {
	defer s.itemsChanged()
	res, err := s.write.ExecContext(ctx, `DELETE FROM categories WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete category: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListCategories returns all categories with approved and total item counts.
func (s *Store) ListCategories(ctx context.Context) ([]Category, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT cat.id, cat.name, cat.slug, cat.color, cat.created_at,
		       COALESCE((SELECT COUNT(*) FROM item_categories ic JOIN items i ON i.id = ic.item_id WHERE ic.category_id = cat.id AND i.status = 'approved'), 0),
		       COALESCE((SELECT COUNT(*) FROM item_categories ic WHERE ic.category_id = cat.id), 0)
		FROM categories cat
		ORDER BY LOWER(cat.name) ASC`)
	if err != nil {
		return nil, fmt.Errorf("list categories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Category
	for rows.Next() {
		var c Category
		if err := rows.Scan(&c.ID, &c.Name, &c.Slug, &c.Color, &c.CreatedAt, &c.ApprovedCount, &c.TotalCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Rejection memory & Items ---

// IsRejectedOrTracked checks whether an item was previously rejected (by
// platform+source_item_id or canonical URL) or already exists in items.
func (s *Store) IsRejectedOrTracked(ctx context.Context, platform, sourceItemID, sourceURL, canonicalURL string) (rejected bool, exists bool, err error) {
	return isRejectedOrTracked(ctx, s.read, platform, sourceItemID, sourceURL, canonicalURL)
}

func isRejectedOrTracked(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, platform, sourceItemID, sourceURL, canonicalURL string) (rejected bool, exists bool, err error) {
	var found int
	err = db.QueryRowContext(ctx, `
		SELECT 1 FROM rejected_sources
		WHERE (platform = ? AND source_item_id = ?)
		   OR (canonical_url <> '' AND canonical_url = ?)
		   OR (canonical_url = '' AND source_url <> '' AND source_url = ?)
		LIMIT 1`, platform, sourceItemID, canonicalURL, sourceURL).Scan(&found)
	if err == nil {
		return true, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, false, fmt.Errorf("check rejected_sources: %w", err)
	}

	err = db.QueryRowContext(ctx, `
		SELECT 1 FROM items
		WHERE (platform = ? AND source_item_id = ?)
		   OR (canonical_url <> '' AND canonical_url = ?)
		LIMIT 1`, platform, sourceItemID, canonicalURL).Scan(&found)
	if err == nil {
		return false, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, false, fmt.Errorf("check items: %w", err)
	}
	return false, false, nil
}

// Origin says where an item was found.
type Origin struct {
	Address string // of its post, or of the file if there was none
	IsFile  bool   // whether Address is known to be that of the file
	File    string // the address of the file, as far as it is known
	Source  string // the address of the source that found it, if it still exists
}

// Origins returns where the items with this ID were found, rejected or not.
func (s *Store) Origins(ctx context.Context, platform, sourceItemID string) ([]Origin, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(i.source_url, ''), i.canonical_url), i.media_type = 'image' AND i.source_url = i.remote_media_url,
			COALESCE(NULLIF(i.remote_media_url, ''), i.source_url), COALESCE(s.input_url, '')
		FROM items i
		LEFT JOIN sources s ON s.id = i.source_id
		WHERE i.platform = ? AND i.source_item_id = ?
		UNION
		SELECT COALESCE(NULLIF(r.source_url, ''), r.canonical_url), r.media_type = 'image' AND r.source_url = r.remote_media_url,
			COALESCE(NULLIF(r.remote_media_url, ''), r.source_url), COALESCE(s.input_url, '')`+rejectedFromSQL+`
		LEFT JOIN sources s ON s.id = COALESCE(i.source_id, r.source_id)
		WHERE r.platform = ? AND r.source_item_id = ?`, platform, sourceItemID, platform, sourceItemID)
	if err != nil {
		return nil, fmt.Errorf("find items by ID: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Origin
	for rows.Next() {
		var o Origin
		if err := rows.Scan(&o.Address, &o.IsFile, &o.File, &o.Source); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ItemsAt returns the items that were found at an address, rejected or not: the
// one that has it, and those that have it with the number of a file behind. Only
// their IDs, addresses and sources are set.
func (s *Store) ItemsAt(ctx context.Context, canonicalURL string) ([]Item, error) {
	const columns = "SELECT platform, source_item_id, source_url, canonical_url, remote_media_url, COALESCE(source_id, 0) FROM "
	const at = " WHERE canonical_url = ?1 OR canonical_url > ?1 || '#' AND canonical_url < ?1 || '$'" // $ comes after #
	rows, err := s.read.QueryContext(ctx, columns+"items"+at+" UNION "+columns+"rejected_sources"+at, canonicalURL)
	if err != nil {
		return nil, fmt.Errorf("find items by address: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		var item Item
		if err := rows.Scan(&item.Platform, &item.SourceItemID, &item.SourceURL, &item.CanonicalURL, &item.RemoteMediaURL, &item.SourceID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// SavedFile returns the ID of what was saved with the address of its file as its
// ID, if that has name in it. itemID is its row in items, or 0 if it was rejected
// on arrival. Of several copies, an approved one comes first and a rejected last.
func (s *Store) SavedFile(ctx context.Context, platform, name string) (sourceItemID string, itemID int64, err error) {
	const where = " WHERE platform = ?1 AND source_item_id GLOB 'http*://*' AND instr(source_item_id, ?2) > 0"
	err = s.read.QueryRowContext(ctx, `
		SELECT source_item_id, id FROM (
			SELECT source_item_id, id, status FROM items`+where+`
			UNION ALL
			SELECT source_item_id, 0, 'rejected' FROM rejected_sources`+where+`
		) ORDER BY status = 'rejected', status <> 'approved', id DESC LIMIT 1`, platform, name).Scan(&sourceItemID, &itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("find item by its file: %w", err)
	}
	return sourceItemID, itemID, nil
}

// SetAddress gives an item, rejected or not, the ID, the addresses and the link of
// now. One that is being downloaded stays as it is.
func (s *Store) SetAddress(ctx context.Context, item, now Item) error {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"items", "rejected_sources"} {
		query := "UPDATE " + table + " SET source_item_id = ?, source_url = ?, canonical_url = ?, remote_media_url = ? WHERE platform = ? AND source_item_id = ?"
		if table == "items" {
			query += " AND status <> '" + StatusDownloading + "'"
		}
		if _, err := tx.ExecContext(ctx, query, now.SourceItemID, now.SourceURL, now.CanonicalURL, now.RemoteMediaURL, item.Platform, item.SourceItemID); err != nil {
			return fmt.Errorf("set address in %s: %w", table, err)
		}
	}
	return tx.Commit()
}

// InsertPendingItem inserts a newly discovered item into the approval queue and
// attaches the creator's default categories. Returns (item, created, err); if the
// item already exists or was rejected, created is false.
func (s *Store) InsertPendingItem(ctx context.Context, in UpsertItemInput) (Item, bool, error) {
	defer s.itemsChanged()
	now := nowUTC()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	source, canonical := in.SourceURL, in.CanonicalURL
	if in.SharesAddress {
		source, canonical = "", ""
	}
	rejected, exists, err := isRejectedOrTracked(ctx, tx, in.Platform, in.SourceItemID, source, canonical)
	if err != nil || rejected || exists {
		return Item{}, false, err
	}

	var srcID, dupItemID, dupRejID any
	if in.SourceID > 0 {
		srcID = in.SourceID
	}
	if in.DupOfItemID > 0 {
		dupItemID = in.DupOfItemID
	}
	if in.DupOfRejectedID > 0 {
		dupRejID = in.DupOfRejectedID
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO items (
			creator_id, source_id, platform, source_item_id,
			source_url, canonical_url, title, description,
			media_type, status, published_at, fetched_at,
			staged_path, thumb_path, remote_media_url,
			width, height, duration_seconds, file_size, mime_type,
			content_sha256, phash, dup_of_item_id, dup_of_rejected_id, dup_score, dup_reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.CreatorID, srcID, in.Platform, in.SourceItemID,
		in.SourceURL, in.CanonicalURL, strings.TrimSpace(in.Title), strings.TrimSpace(in.Description),
		in.MediaType, StatusPending, strings.TrimSpace(in.PublishedAt), now,
		in.StagedPath, in.ThumbPath, in.RemoteMediaURL,
		in.Width, in.Height, in.DurationSeconds, in.FileSize, in.MimeType,
		in.ContentSHA256, in.PHash, dupItemID, dupRejID, in.DupScore, strings.TrimSpace(in.DupReason),
	)
	if err != nil {
		return Item{}, false, fmt.Errorf("insert pending item: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Item{}, false, err
	}

	// Copy creator default categories onto the new item.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO item_categories (item_id, category_id)
		SELECT ?, category_id FROM creator_categories WHERE creator_id = ?`, id, in.CreatorID); err != nil {
		return Item{}, false, fmt.Errorf("apply default categories: %w", err)
	}

	// Mirror any initial duplicate match into the unified duplicate_pairs table.
	if in.DupOfItemID > 0 && in.DupOfItemID != id {
		leftID, rightID := in.DupOfItemID, id
		if leftID > rightID {
			leftID, rightID = rightID, leftID
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO duplicate_pairs (
				left_item_id, right_item_id, score, reason, match_kind, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			leftID, rightID, in.DupScore, strings.TrimSpace(in.DupReason), inferMatchKind(in.DupScore, in.DupReason), DupStatusOpen, now, now,
		); err != nil {
			return Item{}, false, fmt.Errorf("record duplicate pair: %w", err)
		}
	} else if in.DupOfRejectedID > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO duplicate_pairs (
				left_item_id, right_rejected_id, score, reason, match_kind, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, in.DupOfRejectedID, in.DupScore, strings.TrimSpace(in.DupReason), inferMatchKind(in.DupScore, in.DupReason), DupStatusOpen, now, now,
		); err != nil {
			return Item{}, false, fmt.Errorf("record rejected duplicate pair: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Item{}, false, err
	}
	item, err := s.GetItem(ctx, id)
	return item, err == nil, err
}

// GetItem fetches a single item with creator details, categories, and duplicate link info.
func (s *Store) GetItem(ctx context.Context, id int64) (Item, error) {
	row := s.read.QueryRowContext(ctx, `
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
		WHERE i.id = ?`, id)
	it, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, err
	}
	cats, err := s.ListItemCategories(ctx, it.ID)
	if err != nil {
		return Item{}, err
	}
	it.Categories = cats
	return it, nil
}

// ListItems queries items matching f, returning the page and total count.
func (s *Store) ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	where, args := buildItemWhere(f)

	var total int
	countSQL := `SELECT COUNT(*) FROM items i JOIN creators c ON c.id = i.creator_id` + where
	if err := s.read.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count items: %w", err)
	}

	orderBy := ` ORDER BY COALESCE(NULLIF(i.published_at, ''), i.fetched_at) DESC, i.id DESC`
	switch f.Sort {
	case "approved":
		orderBy = ` ORDER BY COALESCE(NULLIF(i.decided_at, ''), i.fetched_at) DESC, i.id DESC`
	case "oldest":
		orderBy = ` ORDER BY COALESCE(NULLIF(i.published_at, ''), i.fetched_at) ASC, i.id ASC`
	case "title":
		orderBy = ` ORDER BY LOWER(i.title) ASC, i.id ASC`
	case "creator":
		orderBy = ` ORDER BY LOWER(c.name) ASC, COALESCE(NULLIF(i.published_at, ''), i.fetched_at) DESC, i.id DESC`
	case "fetched": // after what still needs a decision comes what is downloading
		orderBy = ` ORDER BY i.status = 'downloading' ASC, i.fetched_at DESC, i.id DESC`
	case "id":
		orderBy = ` ORDER BY i.id ASC`
	case "tried": // the longest ago first
		orderBy = ` ORDER BY i.decided_at ASC, i.id ASC`
	}

	querySQL := `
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
		JOIN creators c ON c.id = i.creator_id` + where + orderBy

	qArgs := slices.Clone(args)
	if f.Limit > 0 {
		querySQL += ` LIMIT ? OFFSET ?`
		qArgs = append(qArgs, f.Limit, max(0, f.Offset))
	}

	rows, err := s.read.QueryContext(ctx, querySQL, qArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []Item
	ids := make([]int64, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, it)
		ids = append(ids, it.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(ids) > 0 {
		catMap, err := s.loadCategoriesForItems(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
		for i := range items {
			items[i].Categories = catMap[items[i].ID]
		}
	}
	return items, total, nil
}

// SetItemCategories replaces the category assignments for an item.
func (s *Store) SetItemCategories(ctx context.Context, itemID int64, categoryIDs []int64) error {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := replaceItemCategories(ctx, tx, itemID, categoryIDs); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// CategorizeItems puts items in a category or takes them out of it. It skips
// items and categories that were deleted in the meantime.
func (s *Store) CategorizeItems(ctx context.Context, itemIDs []int64, categoryID int64, in bool) error {
	defer s.itemsChanged()
	change := `DELETE FROM item_categories WHERE item_id = ? AND category_id = ?`
	if in {
		change = `
			INSERT OR IGNORE INTO item_categories (item_id, category_id)
			SELECT i.id, c.id FROM items i, categories c WHERE i.id = ? AND c.id = ?`
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, id := range itemIDs {
		if _, err := tx.ExecContext(ctx, change, id, categoryID); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("categorize item %d: %w", id, err)
		}
	}
	return tx.Commit()
}

// replaceItemCategories skips categories that were deleted in the meantime.
func replaceItemCategories(ctx context.Context, tx *sql.Tx, itemID int64, categoryIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_categories WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for _, id := range categoryIDs {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO item_categories (item_id, category_id)
			SELECT ?, id FROM categories WHERE id = ?`, itemID, id); err != nil {
			return err
		}
	}
	return nil
}

// ListItemCategories loads categories for a single item.
func (s *Store) ListItemCategories(ctx context.Context, itemID int64) ([]Category, error) {
	m, err := s.loadCategoriesForItems(ctx, []int64{itemID})
	if err != nil {
		return nil, err
	}
	return m[itemID], nil
}

// MarkItemDownloading marks a queued/failed item as downloading and optionally
// replaces its category selection.
func (s *Store) MarkItemDownloading(ctx context.Context, itemID int64, categoryIDs []int64, replaceCats bool) error {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE items SET status = ?, error_message = '', decided_at = ? WHERE id = ? AND status <> ?`,
		StatusDownloading, nowUTC(), itemID, StatusRejected,
	)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if replaceCats {
		if err := replaceItemCategories(ctx, tx, itemID, categoryIDs); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// MarkItemApproved finalizes an item as approved with its library path, probed
// metadata, and fingerprints. It returns ErrNotFound if the item was rejected in
// the meantime.
func (s *Store) MarkItemApproved(ctx context.Context, itemID int64, libraryPath, thumbPath string, width, height int, duration float64, fileSize int64, mimeType, sha256Hex, phash string, categoryIDs []int64, replaceCats bool) error {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE items SET
			status = ?,
			decided_at = ?,
			staged_path = '',
			library_path = ?,
			thumb_path = CASE WHEN ? <> '' THEN ? ELSE thumb_path END,
			width = CASE WHEN ? > 0 THEN ? ELSE width END,
			height = CASE WHEN ? > 0 THEN ? ELSE height END,
			duration_seconds = CASE WHEN ? > 0 THEN ? ELSE duration_seconds END,
			file_size = CASE WHEN ? > 0 THEN ? ELSE file_size END,
			mime_type = CASE WHEN ? <> '' THEN ? ELSE mime_type END,
			content_sha256 = CASE WHEN ? <> '' THEN ? ELSE content_sha256 END,
			phash = CASE WHEN ? <> '' THEN ? ELSE phash END,
			dup_of_item_id = NULL,
			dup_of_rejected_id = NULL,
			dup_score = 0,
			dup_reason = '',
			error_message = ''
		WHERE id = ? AND status <> ?`,
		StatusApproved, nowUTC(), libraryPath,
		thumbPath, thumbPath,
		width, width,
		height, height,
		duration, duration,
		fileSize, fileSize,
		mimeType, mimeType,
		sha256Hex, sha256Hex,
		phash, phash,
		itemID, StatusRejected,
	)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("mark item approved: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	// To approve it is to keep it despite a rejected copy.
	if _, err := tx.ExecContext(ctx, `
		UPDATE duplicate_pairs SET status = ?, updated_at = ?
		WHERE status = ? AND left_item_id = ? AND right_rejected_id IS NOT NULL`,
		DupStatusKeptBoth, nowUTC(), DupStatusOpen, itemID,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("close pairs with rejected sources: %w", err)
	}
	if replaceCats {
		if err := replaceItemCategories(ctx, tx, itemID, categoryIDs); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// SetPublishedAt corrects when an item was published.
func (s *Store) SetPublishedAt(ctx context.Context, itemID int64, publishedAt string) error {
	defer s.itemsChanged()
	_, err := s.write.ExecContext(ctx, `UPDATE items SET published_at = ? WHERE id = ?`, publishedAt, itemID)
	return err
}

// MarkItemFailed records a download failure on an item so the user can retry or
// reject it. It leaves an item that was rejected in the meantime alone.
func (s *Store) MarkItemFailed(ctx context.Context, itemID int64, errMsg string) error {
	defer s.itemsChanged()
	_, err := s.write.ExecContext(ctx,
		`UPDATE items SET status = ?, error_message = ? WHERE id = ? AND status <> ?`,
		StatusFailed, strings.TrimSpace(errMsg), itemID, StatusRejected,
	)
	return err
}

// RejectItem marks an item rejected, inserts a persistent tombstone into
// rejected_sources, clears its stored paths, and returns the paths to remove from disk.
func (s *Store) RejectItem(ctx context.Context, itemID int64) (RejectCleanup, error) {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return RejectCleanup{}, err
	}
	var (
		rej         RejectedSource
		dupOfItemID int64
		cleanup     RejectCleanup
	)
	err = tx.QueryRowContext(ctx, `
		SELECT i.platform, i.source_item_id, i.source_url, i.canonical_url, i.title, c.name,
		       i.media_type, i.duration_seconds, i.content_sha256, i.phash,
		       i.creator_id, COALESCE(i.source_id, 0), i.remote_media_url, COALESCE(i.dup_of_item_id, 0),
		       i.staged_path, i.library_path, i.thumb_path
		FROM items i
		JOIN creators c ON c.id = i.creator_id
		WHERE i.id = ?`, itemID).
		Scan(&rej.Platform, &rej.SourceItemID, &rej.SourceURL, &rej.CanonicalURL, &rej.Title, &rej.CreatorName,
			&rej.MediaType, &rej.DurationSeconds, &rej.ContentSHA256, &rej.PHash,
			&rej.CreatorID, &rej.SourceID, &rej.RemoteMediaURL, &dupOfItemID,
			&cleanup.StagedPath, &cleanup.LibraryPath, &cleanup.ThumbPath)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return RejectCleanup{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return RejectCleanup{}, fmt.Errorf("load item for rejection: %w", err)
	}
	// When rejecting an item that was flagged as a duplicate of an existing library/queue
	// copy, tombstone its URL/ID without saving its visual hashes so future cross-posts
	// continue to match the kept item rather than showing as "Matches rejected".
	if dupOfItemID > 0 {
		rej.ContentSHA256, rej.PHash = "", ""
	}
	if err := recordRejectedSource(ctx, tx, rej); err != nil {
		_ = tx.Rollback()
		return RejectCleanup{}, fmt.Errorf("record rejected source: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE items SET status = ?, decided_at = ?, staged_path = '', library_path = '', thumb_path = '',
		                 dup_of_item_id = NULL, dup_of_rejected_id = NULL, dup_score = 0, dup_reason = '', error_message = ''
		WHERE id = ?`, StatusRejected, nowUTC(), itemID); err != nil {
		_ = tx.Rollback()
		return RejectCleanup{}, fmt.Errorf("mark item rejected: %w", err)
	}
	// A copy of it is no longer a duplicate, and the queue hides duplicates.
	if _, err := tx.ExecContext(ctx, `
		UPDATE items SET dup_of_item_id = NULL, dup_score = 0, dup_reason = '' WHERE dup_of_item_id = ?`, itemID); err != nil {
		_ = tx.Rollback()
		return RejectCleanup{}, fmt.Errorf("release copies of rejected item: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM duplicate_pairs
		WHERE status = ? AND (left_item_id = ? OR right_item_id = ?)`,
		DupStatusOpen, itemID, itemID,
	); err != nil {
		_ = tx.Rollback()
		return RejectCleanup{}, fmt.Errorf("clear duplicate pairs on reject: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return RejectCleanup{}, err
	}
	return cleanup, nil
}

// FileInUse reports whether an item has rel as its library file or thumbnail.
func (s *Store) FileInUse(ctx context.Context, rel string) (bool, error) {
	var used bool
	err := s.read.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM items WHERE library_path = ?1 OR thumb_path = ?1)`, rel).Scan(&used)
	return used, err
}

// DeleteItem removes an item row without tombstoning (allowing future pulls)
// and returns its file paths for cleanup.
func (s *Store) DeleteItem(ctx context.Context, itemID int64) (RejectCleanup, error) {
	defer s.itemsChanged()
	var cleanup RejectCleanup
	err := s.read.QueryRowContext(ctx, `SELECT staged_path, library_path, thumb_path FROM items WHERE id = ?`, itemID).
		Scan(&cleanup.StagedPath, &cleanup.LibraryPath, &cleanup.ThumbPath)
	if errors.Is(err, sql.ErrNoRows) {
		return RejectCleanup{}, ErrNotFound
	}
	if err != nil {
		return RejectCleanup{}, err
	}
	if _, err := s.write.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, itemID); err != nil {
		return RejectCleanup{}, err
	}
	return cleanup, nil
}

// ListRejected returns rejected source tombstones filtered by optional search query.
func (s *Store) ListRejected(ctx context.Context, query string, limit int) ([]RejectedSource, error) {
	var args []any
	q := `SELECT id, platform, source_item_id, source_url, canonical_url, title, creator_name, rejected_at,
	             media_type, duration_seconds, content_sha256, phash
	      FROM rejected_sources`
	if sQuery := strings.TrimSpace(query); sQuery != "" {
		like := "%" + sQuery + "%"
		q += ` WHERE title LIKE ? OR creator_name LIKE ? OR source_url LIKE ? OR source_item_id LIKE ?`
		args = append(args, like, like, like, like)
	}
	q += ` ORDER BY rejected_at DESC, id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RejectedSource
	for rows.Next() {
		var r RejectedSource
		if err := rows.Scan(&r.ID, &r.Platform, &r.SourceItemID, &r.SourceURL, &r.CanonicalURL, &r.Title, &r.CreatorName, &r.RejectedAt,
			&r.MediaType, &r.DurationSeconds, &r.ContentSHA256, &r.PHash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Unreject removes a tombstone from rejected_sources and deletes any matching
// rejected item row so future pulls can discover the link again.
func (s *Store) Unreject(ctx context.Context, rejectedID int64) error {
	defer s.itemsChanged()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var platform, sourceItemID string
	err = tx.QueryRowContext(ctx, `SELECT platform, source_item_id FROM rejected_sources WHERE id = ?`, rejectedID).
		Scan(&platform, &sourceItemID)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rejected_sources WHERE id = ?`, rejectedID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE platform = ? AND source_item_id = ? AND status = ?`, platform, sourceItemID, StatusRejected); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// --- Jobs ---

// CreateJob inserts a queued background job.
func (s *Store) CreateJob(ctx context.Context, kind string, creatorID, sourceID, itemID int64, msg string) (int64, error) {
	var cID, sID, iID any
	if creatorID > 0 {
		cID = creatorID
	}
	if sourceID > 0 {
		sID = sourceID
	}
	if itemID > 0 {
		iID = itemID
	}
	res, err := s.write.ExecContext(ctx, `
		INSERT INTO jobs (kind, creator_id, source_id, item_id, status, message, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		kind, cID, sID, iID, JobQueued, strings.TrimSpace(msg), nowUTC(),
	)
	if err != nil {
		return 0, fmt.Errorf("create job: %w", err)
	}
	return res.LastInsertId()
}

// StartJob transitions a job to running.
func (s *Store) StartJob(ctx context.Context, jobID int64, msg string) error {
	_, err := s.write.ExecContext(ctx,
		`UPDATE jobs SET status = ?, message = ?, started_at = ? WHERE id = ?`,
		JobRunning, strings.TrimSpace(msg), nowUTC(), jobID,
	)
	return err
}

// UpdateJobProgress updates counters and status message for an in-flight job.
func (s *Store) UpdateJobProgress(ctx context.Context, jobID int64, discovered, skipped, downloaded int, msg string) error {
	_, err := s.write.ExecContext(ctx,
		`UPDATE jobs SET discovered = ?, skipped = ?, downloaded = ?, message = ? WHERE id = ?`,
		discovered, skipped, downloaded, strings.TrimSpace(msg), jobID,
	)
	return err
}

// FinishJob marks a job completed, failed, or cancelled.
func (s *Store) FinishJob(ctx context.Context, jobID int64, status string, discovered, skipped, downloaded int, msg, errMsg string) error {
	_, err := s.write.ExecContext(ctx, `
		UPDATE jobs SET status = ?, discovered = ?, skipped = ?, downloaded = ?, message = ?, error_message = ?, finished_at = ?
		WHERE id = ?`,
		status, discovered, skipped, downloaded, strings.TrimSpace(msg), strings.TrimSpace(errMsg), nowUTC(), jobID,
	)
	return err
}

// ListJobs returns recent jobs newest first, after those that are running: with
// many downloads waiting, the newest ones are all queued.
func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.listJobs(ctx, `
		WHERE j.id IN (SELECT id FROM jobs ORDER BY status = ? DESC, id DESC LIMIT ?)
		ORDER BY j.status = ? DESC, j.id DESC`, JobRunning, limit, JobRunning)
}

// GetJob loads a job by ID.
func (s *Store) GetJob(ctx context.Context, id int64) (Job, error) {
	jobs, err := s.listJobs(ctx, `WHERE j.id = ?`, id)
	if err != nil {
		return Job{}, err
	}
	if len(jobs) == 0 {
		return Job{}, ErrNotFound
	}
	return jobs[0], nil
}

// ListActiveJobs returns running jobs, then queued ones, oldest first.
func (s *Store) ListActiveJobs(ctx context.Context) ([]Job, error) {
	return s.listJobs(ctx, `WHERE j.status IN (?, ?) ORDER BY j.status = ? DESC, j.id ASC`, JobRunning, JobQueued, JobRunning)
}

func (s *Store) listJobs(ctx context.Context, clauses string, args ...any) ([]Job, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT j.id, j.kind,
		       COALESCE(j.creator_id, 0), COALESCE(c.name, ''),
		       COALESCE(j.source_id, 0), COALESCE(s.label, ''),
		       COALESCE(j.item_id, 0), COALESCE(i.title, ''),
		       j.status, j.discovered, j.skipped, j.downloaded,
		       j.message, j.error_message, j.created_at, j.started_at, j.finished_at
		FROM jobs j
		LEFT JOIN creators c ON c.id = j.creator_id
		LEFT JOIN sources s ON s.id = j.source_id
		LEFT JOIN items i ON i.id = j.item_id
		`+clauses, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(
			&j.ID, &j.Kind,
			&j.CreatorID, &j.CreatorName,
			&j.SourceID, &j.SourceLabel,
			&j.ItemID, &j.ItemTitle,
			&j.Status, &j.Discovered, &j.Skipped, &j.Downloaded,
			&j.Message, &j.ErrorMessage, &j.CreatedAt, &j.StartedAt, &j.FinishedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// RecoverInterruptedJobs closes the jobs a previous run left unfinished. A
// source whose pull was cut short gets an error, so that its next pull is a
// full one: an incremental pull would take the newest posts, already saved, as
// a sign that it had caught up, and miss the ones after them. It replaces the
// error of an earlier pull, which this one may have got past.
func (s *Store) RecoverInterruptedJobs(ctx context.Context) error {
	if _, err := s.write.ExecContext(ctx, `
		UPDATE sources SET last_error = ?
		WHERE id IN (SELECT source_id FROM jobs WHERE kind = ? AND status = ?)`,
		PullInterrupted, JobKindPull, JobRunning); err != nil {
		return err
	}
	_, err := s.write.ExecContext(ctx, `
		UPDATE jobs SET status = ?, error_message = 'interrupted when sift stopped', finished_at = ?
		WHERE status IN (?, ?)`, JobFailed, nowUTC(), JobQueued, JobRunning)
	return err
}

// --- Helpers ---

func (s *Store) uniqueSlug(ctx context.Context, table, base string, excludeID int64) (string, error) {
	if table != "creators" && table != "categories" {
		return "", fmt.Errorf("unsupported slug table %q", table)
	}
	candidate := base
	for i := 2; i < 1000; i++ {
		var existing int64
		query := fmt.Sprintf(`SELECT id FROM %s WHERE slug = ? LIMIT 1`, table)
		err := s.read.QueryRowContext(ctx, query, candidate).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && existing == excludeID) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	return "", fmt.Errorf("could not allocate unique slug for %q", base)
}

func normalizePlatform(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case PlatformYouTube, "yt":
		return PlatformYouTube
	case PlatformTwitter, "x":
		return PlatformTwitter
	case PlatformInstagram, "ig":
		return PlatformInstagram
	default:
		return PlatformGeneric
	}
}

func sanitizeColor(c string) string {
	c = strings.TrimSpace(c)
	if len(c) == 7 && c[0] == '#' {
		valid := true
		for _, ch := range c[1:] {
			if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
				valid = false
				break
			}
		}
		if valid {
			return strings.ToLower(c)
		}
	}
	return "#2f7cf6"
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSource(row scanner) (Source, error) {
	var (
		s                                          Source
		incVid, incShort, incImg, stageVid, enFlag int
	)
	err := row.Scan(
		&s.ID, &s.CreatorID, &s.CreatorName, &s.CreatorSlug,
		&s.Platform, &s.Label, &s.InputURL,
		&incVid, &incShort, &incImg,
		&stageVid, &s.MaxVideoHeight,
		&s.CookiesFromBrowser, &s.CookiesFile, &s.Extractor, &enFlag,
		&s.LastPulledAt, &s.LastError, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		return Source{}, err
	}
	s.IncludeVideos = incVid != 0
	s.IncludeShorts = incShort != 0
	s.IncludeImages = incImg != 0
	s.StageVideos = stageVid != 0
	s.Enabled = enFlag != 0
	return s, nil
}

func scanItem(row scanner) (Item, error) {
	var it Item
	err := row.Scan(
		&it.ID, &it.CreatorID, &it.CreatorName, &it.CreatorSlug, &it.SourceID,
		&it.Platform, &it.SourceItemID, &it.SourceURL, &it.CanonicalURL,
		&it.Title, &it.Description, &it.MediaType, &it.Status,
		&it.PublishedAt, &it.FetchedAt, &it.DecidedAt,
		&it.StagedPath, &it.LibraryPath, &it.ThumbPath, &it.RemoteMediaURL,
		&it.Width, &it.Height, &it.DurationSeconds, &it.FileSize, &it.MimeType, &it.ErrorMessage,
		&it.ContentSHA256, &it.PHash,
		&it.DupOfItemID, &it.DupOfRejectedID,
		&it.DupScore, &it.DupReason,
	)
	return it, err
}

func buildItemWhere(f ItemFilter) (string, []any) {
	var clauses []string
	var args []any

	if len(f.Statuses) > 0 {
		placeholders := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			placeholders[i] = "?"
			args = append(args, st)
		}
		clauses = append(clauses, "i.status IN ("+strings.Join(placeholders, ",")+")")
	}
	if f.AfterID > 0 {
		clauses = append(clauses, "i.id > ?")
		args = append(args, f.AfterID)
	}
	if f.CreatorID > 0 {
		clauses = append(clauses, "i.creator_id = ?")
		args = append(args, f.CreatorID)
	}
	if f.CreatorSlug != "" {
		clauses = append(clauses, "c.slug = ?")
		args = append(args, f.CreatorSlug)
	}
	if f.Platform != "" {
		clauses = append(clauses, "i.platform = ?")
		args = append(args, normalizePlatform(f.Platform))
	}
	if f.MediaType != "" {
		clauses = append(clauses, "i.media_type = ?")
		args = append(args, f.MediaType)
	}
	for _, catID := range f.CategoryIDs {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM item_categories ic WHERE ic.item_id = i.id AND ic.category_id = ?)")
		args = append(args, catID)
	}
	if f.Category != "" {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM item_categories ic JOIN categories cat ON cat.id = ic.category_id WHERE ic.item_id = i.id AND cat.slug = ?)")
		args = append(args, f.Category)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, `(i.title LIKE ? OR i.description LIKE ? OR c.name LIKE ? OR i.source_url LIKE ? OR EXISTS (SELECT 1 FROM item_categories ic JOIN categories cat ON cat.id = ic.category_id WHERE ic.item_id = i.id AND cat.name LIKE ?))`)
		args = append(args, like, like, like, like, like)
	}
	if len(f.IDs) > 0 {
		clauses = append(clauses, "i.id IN (?"+strings.Repeat(",?", len(f.IDs)-1)+")")
		for _, id := range f.IDs {
			args = append(args, id)
		}
	}
	if f.ExcludeDuplicates {
		// An open pair is what the duplicates page shows. The dup_of columns say
		// what an item was matched with, also after that was decided.
		clauses = append(clauses, "NOT EXISTS (SELECT 1 FROM duplicate_pairs dp WHERE dp.status = 'open' AND (dp.left_item_id = i.id OR dp.right_item_id = i.id))")
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *Store) loadCategoriesForItems(ctx context.Context, itemIDs []int64) (map[int64][]Category, error) {
	placeholders := make([]string, len(itemIDs))
	args := make([]any, len(itemIDs))
	for i, id := range itemIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `
		SELECT ic.item_id, cat.id, cat.name, cat.slug, cat.color, cat.created_at
		FROM item_categories ic
		JOIN categories cat ON cat.id = ic.category_id
		WHERE ic.item_id IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY LOWER(cat.name) ASC`
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	res := make(map[int64][]Category, len(itemIDs))
	for rows.Next() {
		var itemID int64
		var c Category
		if err := rows.Scan(&itemID, &c.ID, &c.Name, &c.Slug, &c.Color, &c.CreatedAt); err != nil {
			return nil, err
		}
		res[itemID] = append(res[itemID], c)
	}
	return res, rows.Err()
}
