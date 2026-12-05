-- Cross-platform exact and perceptual deduplication fingerprints.

ALTER TABLE items ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN phash TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN dup_of_item_id INTEGER REFERENCES items(id) ON DELETE SET NULL;
ALTER TABLE items ADD COLUMN dup_of_rejected_id INTEGER REFERENCES rejected_sources(id) ON DELETE SET NULL;
ALTER TABLE items ADD COLUMN dup_score INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN dup_reason TEXT NOT NULL DEFAULT '';

ALTER TABLE rejected_sources ADD COLUMN media_type TEXT NOT NULL DEFAULT '';
ALTER TABLE rejected_sources ADD COLUMN duration_seconds REAL NOT NULL DEFAULT 0;
ALTER TABLE rejected_sources ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE rejected_sources ADD COLUMN phash TEXT NOT NULL DEFAULT '';

-- Expand jobs.kind CHECK constraint to allow 'index' jobs while preserving history.
CREATE TABLE jobs_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL CHECK (kind IN ('pull', 'download', 'index')),
	creator_id INTEGER REFERENCES creators(id) ON DELETE SET NULL,
	source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL,
	item_id INTEGER REFERENCES items(id) ON DELETE SET NULL,
	status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed', 'cancelled')),
	discovered INTEGER NOT NULL DEFAULT 0,
	skipped INTEGER NOT NULL DEFAULT 0,
	downloaded INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL DEFAULT ''
);

INSERT INTO jobs_new (
	id, kind, creator_id, source_id, item_id, status,
	discovered, skipped, downloaded, message, error_message,
	created_at, started_at, finished_at
)
SELECT
	id, kind, creator_id, source_id, item_id, status,
	discovered, skipped, downloaded, message, error_message,
	created_at, started_at, finished_at
FROM jobs;

DROP TABLE jobs;
ALTER TABLE jobs_new RENAME TO jobs;

CREATE INDEX idx_jobs_created ON jobs(created_at DESC);
CREATE INDEX idx_items_sha256 ON items(content_sha256);
CREATE INDEX idx_items_phash ON items(phash);
CREATE INDEX idx_items_dup_of ON items(dup_of_item_id);
CREATE INDEX idx_rejected_sha256 ON rejected_sources(content_sha256);
CREATE INDEX idx_rejected_phash ON rejected_sources(phash);
