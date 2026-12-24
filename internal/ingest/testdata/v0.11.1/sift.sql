-- Made with the released sift 0.7.0 (items 1 and 2) and 0.11.1 from the listings
-- next to this file, then dumped with sqlite3.
PRAGMA foreign_keys=OFF;
BEGIN TRANSACTION;
CREATE TABLE creators (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	slug TEXT NOT NULL UNIQUE,
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO creators VALUES(1,'Demo','demo','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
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
INSERT INTO sources VALUES(1,1,'generic','https://a.test/old','https://a.test/old',1,0,1,0,0,'','','auto',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(2,1,'generic','https://a.test/list','https://a.test/list',1,0,1,0,0,'','','auto',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(3,1,'generic','https://a.test/copies','https://a.test/copies',1,0,1,1,0,'','','auto',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(4,1,'generic','https://b.test/album','https://b.test/album',1,0,1,0,0,'','','gallery-dl',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(5,1,'twitter','https://x.com/demo','https://x.com/demo',1,0,1,0,0,'','','auto',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(6,1,'generic','https://c.test/same','https://c.test/same',1,0,1,1,0,'','','gallery-dl',1,'2026-12-24T20:32:57Z','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO sources VALUES(7,1,'generic','a.test/search?s=cats&t=5','https://a.test/search',1,0,1,0,0,'','','auto',1,'','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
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
	error_message TEXT NOT NULL DEFAULT '', content_sha256 TEXT NOT NULL DEFAULT '', phash TEXT NOT NULL DEFAULT '', dup_of_item_id INTEGER REFERENCES items(id) ON DELETE SET NULL, dup_of_rejected_id INTEGER REFERENCES rejected_sources(id) ON DELETE SET NULL, dup_score INTEGER NOT NULL DEFAULT 0, dup_reason TEXT NOT NULL DEFAULT '',
	UNIQUE (platform, source_item_id)
);
INSERT INTO items VALUES(1,1,1,'generic','https://a.test/unnamed','https://a.test/unnamed?t=1','https://a.test/unnamed','No ID','','video','pending','','2026-12-24T20:32:57Z','','','','','https://a.test/unnamed?t=1',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(2,1,1,'generic','named','https://a.test/named?s=1','https://a.test/named','ID without address','','video','pending','','2026-12-24T20:32:57Z','','','','','https://a.test/named?s=1',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(3,1,2,'generic','ae650cfe5112-watch','https://a.test/watch?s=1','https://a.test/watch','Video 1','','video','pending','','2026-12-24T20:32:57Z','','','','','https://a.test/watch?s=1',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(4,1,2,'generic','bfff138bdcad-clips-1','https://a.test/clips/?si=x&page=2#top','https://a.test/clips?page=2#top','Clip 1','','video','pending','','2026-12-24T20:32:57Z','','','','','https://a.test/clips/?si=x&page=2#top',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(5,1,2,'generic','d763c7096897-clips-2','https://a.test/clips/?si=x&page=2#top','https://a.test/clips?page=2#top#2','Clip 2','','video','rejected','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','','','','https://a.test/clips/?si=x&page=2#top',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(6,1,2,'generic','17abd0154170-talk','https://a.test/talk?utm_source=feed&feature=2&lang=en','https://a.test/talk?lang=en','Talk','','video','rejected','','2026-12-24T20:32:57Z','2026-12-24T20:32:58Z','','','','https://a.test/talk?utm_source=feed&feature=2&lang=en',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(7,1,2,'generic','76979871','https://vimeo.com/76979871?t=5','https://vimeo.com/76979871','Own ID','','video','pending','','2026-12-24T20:32:57Z','','','','','https://vimeo.com/76979871?t=5',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(8,1,2,'generic','abc','https://www.youtube.com/live/abc?si=1&t=5','https://www.youtube.com/live/abc','On YouTube','','video','pending','','2026-12-24T20:32:57Z','','','','','https://www.youtube.com/live/abc?si=1&t=5',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(9,1,3,'generic','da6fbbe0f6f9-pair-1','https://a.test/pair?s=9','https://a.test/pair','Pair 1','','video','pending','','2026-12-24T20:32:57Z','','staging/demo/generic/da6fbbe0f6f9-pair-1.mp4','','','https://a.test/pair?s=9',0,0,0.0,32,'video/mp4','','f3693740ee7081d69098a809d8297b1aaea001d3fa7024dd4d0c19aa259b8647','',NULL,NULL,0,'');
INSERT INTO items VALUES(10,1,4,'generic','https://b.test/photo.jpg','https://b.test/photo.jpg?s=1','https://b.test/photo.jpg','Photo 1','','image','rejected','','2026-12-24T20:32:57Z','2026-12-24T20:32:58Z','','','','https://b.test/photo.jpg?s=1',0,0,0.0,36,'image/jpeg','','2c76673b23de7b4b3f264d52c9598241a9fe7ca6f65c8325f523e7d22fdd6e4c','',NULL,NULL,0,'');
INSERT INTO items VALUES(11,1,4,'generic','7_2','https://b.test/post?pp=4','https://b.test/post#2','Post','','video','pending','','2026-12-24T20:32:57Z','','','','','https://cdn.test/7.mp4?t=1',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(12,1,5,'twitter','1_1','https://x.com/demo/status/1?s=20','https://x.com/demo/status/1','On X','','video','pending','','2026-12-24T20:32:57Z','','','','','https://video.test/1.mp4?t=1',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(13,1,6,'generic','55_1','https://c.test/a/1.jpg','https://c.test/a/1.jpg','Same 1','','image','pending','','2026-12-24T20:32:57Z','','staging/demo/generic/55_1.jpg','','staging/demo/generic/55_1.jpg','https://c.test/a/1.jpg',0,0,0.0,12,'image/jpeg','','975a0ac904e288b039c3eeb0429a66d88814f06a27b5291b5d1bd28d5adc2ece','',NULL,NULL,0,'');
INSERT INTO items VALUES(14,1,6,'generic','8_1','https://c.test/post/8','https://c.test/post/8','Same 3','','video','pending','','2026-12-24T20:32:57Z','','staging/demo/generic/8_1.mp4','','','https://cdn.test/a.mp4',0,0,0.0,10,'video/mp4','','c74862a4004d665b7fac4d282f1a6b0e955216475e78cb5c8437f2b216eb3030','',NULL,NULL,0,'');
INSERT INTO items VALUES(15,1,NULL,'generic','f7da74cea418-pair-3','https://a.test/pair?s=9','https://a.test/pair#3','Pair 3','','video','failed','','2026-12-24T20:32:58Z','2026-12-24T20:32:58Z','','','','',0,0,0.0,0,'','gallery-dl download https://a.test/pair?s=9: exit status 64 ([gallery-dl][error] Unsupported URL)','','',NULL,NULL,0,'');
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
	rejected_at TEXT NOT NULL, media_type TEXT NOT NULL DEFAULT '', duration_seconds REAL NOT NULL DEFAULT 0, content_sha256 TEXT NOT NULL DEFAULT '', phash TEXT NOT NULL DEFAULT '',
	UNIQUE (platform, source_item_id)
);
INSERT INTO rejected_sources VALUES(1,'generic','92fa296806fe-pair-2','https://a.test/pair?s=9','https://a.test/pair#2','[Exact duplicate] Pair 2','Demo','2026-12-24T20:32:57Z','video',0.0,'','');
INSERT INTO rejected_sources VALUES(3,'generic','55_2','https://c.test/a/2.jpg?s=2','https://c.test/a/2.jpg#2','[Exact duplicate] Same 2','Demo','2026-12-24T20:32:57Z','image',0.0,'','');
INSERT INTO rejected_sources VALUES(4,'generic','8_2','https://c.test/post/8','https://c.test/post/8#2','[Exact duplicate] Same 4','Demo','2026-12-24T20:32:57Z','video',0.0,'','');
INSERT INTO rejected_sources VALUES(5,'generic','d763c7096897-clips-2','https://a.test/clips/?si=x&page=2#top','https://a.test/clips?page=2#top#2','Clip 2','Demo','2026-12-24T20:32:57Z','video',0.0,'','');
INSERT INTO rejected_sources VALUES(6,'generic','17abd0154170-talk','https://a.test/talk?utm_source=feed&feature=2&lang=en','https://a.test/talk?lang=en','Talk','Demo','2026-12-24T20:32:58Z','video',0.0,'','');
INSERT INTO rejected_sources VALUES(7,'generic','https://b.test/photo.jpg','https://b.test/photo.jpg?s=1','https://b.test/photo.jpg','Photo 1','Demo','2026-12-24T20:32:58Z','image',0.0,'2c76673b23de7b4b3f264d52c9598241a9fe7ca6f65c8325f523e7d22fdd6e4c','');
CREATE TABLE IF NOT EXISTS "jobs" (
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
INSERT INTO jobs VALUES(1,'pull',1,1,NULL,'completed',2,0,0,'Pull finished: 2 queued, 0 skipped, 0 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(2,'pull',1,2,NULL,'completed',6,2,0,'Pull finished: 6 queued, 2 skipped, 0 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(3,'pull',1,3,NULL,'completed',1,2,1,'Pull finished: 1 queued, 2 skipped, 1 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(4,'pull',1,4,NULL,'completed',2,1,1,'Pull finished: 2 queued, 1 skipped, 1 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(5,'pull',1,5,NULL,'completed',1,0,0,'Pull finished: 1 queued, 0 skipped, 0 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(6,'pull',1,6,NULL,'completed',2,2,2,'Pull finished: 2 queued, 2 skipped, 2 staged','','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z','2026-12-24T20:32:57Z');
INSERT INTO jobs VALUES(7,'download',1,NULL,15,'failed',0,0,0,'Download failed','gallery-dl download https://a.test/pair?s=9: exit status 64 ([gallery-dl][error] Unsupported URL)','2026-12-24T20:32:58Z','2026-12-24T20:32:58Z','2026-12-24T20:32:58Z');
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
CREATE TABLE failed_posts (
	source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	source_item_id TEXT NOT NULL,
	PRIMARY KEY (source_id, source_item_id)
) WITHOUT ROWID;
PRAGMA writable_schema=ON;
CREATE TABLE IF NOT EXISTS sqlite_sequence(name,seq);
DELETE FROM sqlite_sequence;
INSERT INTO sqlite_sequence VALUES('jobs',7);
INSERT INTO sqlite_sequence VALUES('duplicate_pairs',0);
INSERT INTO sqlite_sequence VALUES('creators',1);
INSERT INTO sqlite_sequence VALUES('sources',7);
INSERT INTO sqlite_sequence VALUES('items',15);
INSERT INTO sqlite_sequence VALUES('rejected_sources',7);
CREATE INDEX idx_sources_creator ON sources(creator_id);
CREATE INDEX idx_items_status_fetched ON items(status, fetched_at DESC);
CREATE INDEX idx_items_creator_status ON items(creator_id, status);
CREATE INDEX idx_items_canonical_url ON items(canonical_url);
CREATE INDEX idx_item_categories_cat ON item_categories(category_id, item_id);
CREATE INDEX idx_rejected_canonical_url ON rejected_sources(canonical_url);
CREATE INDEX idx_rejected_source_url ON rejected_sources(source_url);
CREATE INDEX idx_jobs_created ON jobs(created_at DESC);
CREATE INDEX idx_items_sha256 ON items(content_sha256);
CREATE INDEX idx_items_phash ON items(phash);
CREATE INDEX idx_items_dup_of ON items(dup_of_item_id);
CREATE INDEX idx_rejected_sha256 ON rejected_sources(content_sha256);
CREATE INDEX idx_rejected_phash ON rejected_sources(phash);
CREATE UNIQUE INDEX idx_dup_pairs_items ON duplicate_pairs(left_item_id, right_item_id) WHERE right_item_id IS NOT NULL;
CREATE UNIQUE INDEX idx_dup_pairs_rejected ON duplicate_pairs(left_item_id, right_rejected_id) WHERE right_rejected_id IS NOT NULL;
CREATE INDEX idx_dup_pairs_status_score ON duplicate_pairs(status, score DESC, id ASC);
CREATE INDEX idx_dup_pairs_left ON duplicate_pairs(left_item_id);
CREATE INDEX idx_dup_pairs_right ON duplicate_pairs(right_item_id);
PRAGMA writable_schema=OFF;
COMMIT;
PRAGMA user_version=5;
