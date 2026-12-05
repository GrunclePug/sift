-- Unified duplicate & similarity pairs table for side-by-side review,
-- library-vs-library scanning, and persistent Keep Both dismissals.

CREATE TABLE duplicate_pairs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	left_item_id INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	right_item_id INTEGER REFERENCES items(id) ON DELETE CASCADE,
	right_rejected_id INTEGER REFERENCES rejected_sources(id) ON DELETE CASCADE,
	score INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	match_kind TEXT NOT NULL DEFAULT 'duplicate' CHECK (match_kind IN ('exact', 'duplicate', 'similar')),
	status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'kept_both', 'resolved')),
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX idx_dup_pairs_items ON duplicate_pairs(left_item_id, right_item_id) WHERE right_item_id IS NOT NULL;
CREATE UNIQUE INDEX idx_dup_pairs_rejected ON duplicate_pairs(left_item_id, right_rejected_id) WHERE right_rejected_id IS NOT NULL;
CREATE INDEX idx_dup_pairs_status_score ON duplicate_pairs(status, score DESC, id ASC);
CREATE INDEX idx_dup_pairs_left ON duplicate_pairs(left_item_id);
CREATE INDEX idx_dup_pairs_right ON duplicate_pairs(right_item_id);

-- Migrate any existing pending item-vs-item duplicate flags into duplicate_pairs.
INSERT OR IGNORE INTO duplicate_pairs (
	left_item_id, right_item_id, score, reason, match_kind, status, created_at, updated_at
)
SELECT
	CASE WHEN dup_of_item_id < id THEN dup_of_item_id ELSE id END,
	CASE WHEN dup_of_item_id < id THEN id ELSE dup_of_item_id END,
	dup_score,
	dup_reason,
	CASE WHEN dup_score >= 100 AND dup_reason LIKE 'Exact%' THEN 'exact' ELSE 'duplicate' END,
	'open',
	fetched_at,
	fetched_at
FROM items
WHERE status IN ('pending', 'downloading', 'failed')
  AND dup_of_item_id IS NOT NULL
  AND dup_of_item_id <> id;

-- Migrate any existing pending item-vs-rejected duplicate flags into duplicate_pairs.
INSERT OR IGNORE INTO duplicate_pairs (
	left_item_id, right_rejected_id, score, reason, match_kind, status, created_at, updated_at
)
SELECT
	id,
	dup_of_rejected_id,
	dup_score,
	dup_reason,
	CASE WHEN dup_score >= 100 AND dup_reason LIKE 'Exact%' THEN 'exact' ELSE 'duplicate' END,
	'open',
	fetched_at,
	fetched_at
FROM items
WHERE status IN ('pending', 'downloading', 'failed')
  AND dup_of_item_id IS NULL
  AND dup_of_rejected_id IS NOT NULL;
