-- Initial schema for sift v0.1.0.

CREATE TABLE creators (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	slug TEXT NOT NULL UNIQUE,
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	creator_id INTEGER NOT NULL REFERENCES creators(id) ON DELETE CASCADE,
	platform TEXT NOT NULL CHECK (platform IN ('youtube', 'twitter', 'instagram', 'generic')),
	label TEXT NOT NULL DEFAULT '',
	input_url TEXT NOT NULL,
	include_videos INTEGER NOT NULL DEFAULT 1,
	include_shorts INTEGER NOT NULL DEFAULT 1,
	include_images INTEGER NOT NULL DEFAULT 1,
	stage_videos INTEGER NOT NULL DEFAULT 0,
	max_video_height INTEGER NOT NULL DEFAULT 0,
	cookies_from_browser TEXT NOT NULL DEFAULT '',
	cookies_file TEXT NOT NULL DEFAULT '',
	extractor TEXT NOT NULL DEFAULT 'auto' CHECK (extractor IN ('auto', 'yt-dlp', 'gallery-dl')),
	enabled INTEGER NOT NULL DEFAULT 1,
	last_pulled_at TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE categories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE COLLATE NOCASE,
	slug TEXT NOT NULL UNIQUE,
	color TEXT NOT NULL DEFAULT '#2f7cf6',
	created_at TEXT NOT NULL
);

CREATE TABLE creator_categories (
	creator_id INTEGER NOT NULL REFERENCES creators(id) ON DELETE CASCADE,
	category_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
	PRIMARY KEY (creator_id, category_id)
);

CREATE TABLE items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	creator_id INTEGER NOT NULL REFERENCES creators(id) ON DELETE CASCADE,
	source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL,
	platform TEXT NOT NULL,
	source_item_id TEXT NOT NULL,
	source_url TEXT NOT NULL,
	canonical_url TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	media_type TEXT NOT NULL CHECK (media_type IN ('video', 'short', 'image')),
	status TEXT NOT NULL CHECK (status IN ('pending', 'downloading', 'approved', 'rejected', 'failed')),
	published_at TEXT NOT NULL DEFAULT '',
	fetched_at TEXT NOT NULL,
	decided_at TEXT NOT NULL DEFAULT '',
	staged_path TEXT NOT NULL DEFAULT '',
	library_path TEXT NOT NULL DEFAULT '',
	thumb_path TEXT NOT NULL DEFAULT '',
	remote_media_url TEXT NOT NULL DEFAULT '',
	width INTEGER NOT NULL DEFAULT 0,
	height INTEGER NOT NULL DEFAULT 0,
	duration_seconds REAL NOT NULL DEFAULT 0,
	file_size INTEGER NOT NULL DEFAULT 0,
	mime_type TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	UNIQUE (platform, source_item_id)
);

CREATE TABLE item_categories (
	item_id INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	category_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
	PRIMARY KEY (item_id, category_id)
);

CREATE TABLE rejected_sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	platform TEXT NOT NULL,
	source_item_id TEXT NOT NULL,
	source_url TEXT NOT NULL,
	canonical_url TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	creator_name TEXT NOT NULL DEFAULT '',
	rejected_at TEXT NOT NULL,
	UNIQUE (platform, source_item_id)
);

CREATE TABLE jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL CHECK (kind IN ('pull', 'download')),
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

CREATE INDEX idx_sources_creator ON sources(creator_id);
CREATE INDEX idx_items_status_fetched ON items(status, fetched_at DESC);
CREATE INDEX idx_items_creator_status ON items(creator_id, status);
CREATE INDEX idx_items_canonical_url ON items(canonical_url);
CREATE INDEX idx_item_categories_cat ON item_categories(category_id, item_id);
CREATE INDEX idx_rejected_canonical_url ON rejected_sources(canonical_url);
CREATE INDEX idx_rejected_source_url ON rejected_sources(source_url);
CREATE INDEX idx_jobs_created ON jobs(created_at DESC);
