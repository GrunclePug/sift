-- Made with the released sift 0.11.2, along with the media folder next to this
-- file, then dumped with sqlite3. "One" and "Two" share a file, as "Clip 1" and
-- "Clip 2" share a thumbnail. "Page" got a web page.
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
INSERT INTO creators VALUES(1,'Demo','demo','','2026-12-24T20:55:20Z','2026-12-24T20:55:20Z');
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
INSERT INTO sources VALUES(1,1,'generic','https://a.test/list','https://a.test/list',1,0,1,0,0,'','','gallery-dl',1,'2026-12-24T20:55:20Z','','2026-12-24T20:55:20Z','2026-12-24T20:55:20Z');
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
INSERT INTO items VALUES(1,1,1,'generic','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/one.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/one.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/one.png','One','','image','pending','','2026-12-24T20:55:20Z','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-long-walk-along-the-c.png','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-long-walk-along-the-c.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/one.png',9,8,0.0,148,'image/png','','26d64535b16061e3d0d38d81bc6bb440de2e7b702633b51d214a32d26f16dd17','i:e5a924a96ea7532d',NULL,NULL,0,'');
INSERT INTO items VALUES(2,1,1,'generic','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/two.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/two.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/two.png','Two','','image','pending','','2026-12-24T20:55:20Z','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-long-walk-along-the-c.png','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-long-walk-along-the-c.png','http://a.test/galleries/2026/pictures-of-the-long-walk-along-the-coast/morning/two.png',9,8,0.0,148,'image/png','','c3b597c60461a2e45823913253de980b6847b92d913a890a8c7602efe805aae0','i:44d45bab138aa5b8',NULL,NULL,0,'');
INSERT INTO items VALUES(3,1,1,'generic','http://a.test/galleries/2026/pictures-of-the-short-walk-along-the-river/evening/alone.png','http://a.test/galleries/2026/pictures-of-the-short-walk-along-the-river/evening/alone.png','http://a.test/galleries/2026/pictures-of-the-short-walk-along-the-river/evening/alone.png','Alone','','image','pending','','2026-12-24T20:55:20Z','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-short-walk-along-the.png','','staging/demo/generic/http_a.test_galleries_2026_pictures-of-the-short-walk-along-the.png','http://a.test/galleries/2026/pictures-of-the-short-walk-along-the-river/evening/alone.png',9,8,0.0,148,'image/png','','c7b9b963b2c1dc4398e7531f9718b5e203206e5236758a31f411e86f285eecc7','i:da5258a26496c1e6',NULL,NULL,0,'');
INSERT INTO items VALUES(4,1,1,'generic','http://a.test/galleries/2026/pictures-of-the-first-walk-through-the-old-town/kept.png','http://a.test/galleries/2026/pictures-of-the-first-walk-through-the-old-town/kept.png','http://a.test/galleries/2026/pictures-of-the-first-walk-through-the-old-town/kept.png','Kept','','image','approved','','2026-12-24T20:55:20Z','2026-12-24T20:55:22Z','','library/demo/generic/image/undated_http_a.test_galleries_2026_pictures-of-the-first-walk-through-th_Kept.png','library/demo/generic/image/undated_http_a.test_galleries_2026_pictures-of-the-first-walk-through-th_Kept.png','http://a.test/galleries/2026/pictures-of-the-first-walk-through-the-old-town/kept.png',9,8,0.0,148,'image/png','','cd2cbcc37e4f1c9b2319d5ff3773449f829d432d1cc6581ca469378c9ec4d833','i:57a529691615dab9',NULL,NULL,0,'');
INSERT INTO items VALUES(5,1,1,'generic','77_1','http://a.test/post/77','http://a.test/post/77','Short','','image','pending','','2026-12-24T20:55:20Z','','staging/demo/generic/77_1.png','','staging/demo/generic/77_1.png','http://a.test/post/77.png',9,8,0.0,148,'image/png','','a039fbcb65689257a6a6987460f44f6919a9b21ca007d095f50dea5e59302ec5','i:695ab82e24ab2564',NULL,NULL,0,'');
INSERT INTO items VALUES(6,1,1,'generic','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/first.mp4','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/first.mp4','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/first.mp4','Clip 1','','video','pending','','2026-12-24T20:55:20Z','','','','thumbs/demo/generic/http_a.test_galleries_2026_clips-of-the-long-walk-along-the-coas.png','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/first.mp4',0,0,0.0,0,'','','','t:ad1959cb62a591cd',NULL,NULL,0,'');
INSERT INTO items VALUES(7,1,1,'generic','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/second.mp4','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/second.mp4','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/second.mp4','Clip 2','','video','pending','','2026-12-24T20:55:20Z','','','','thumbs/demo/generic/http_a.test_galleries_2026_clips-of-the-long-walk-along-the-coas.png','http://a.test/galleries/2026/clips-of-the-long-walk-along-the-coast/morning/second.mp4',0,0,0.0,0,'','','','t:30512a556dda6297',NULL,NULL,0,'');
INSERT INTO items VALUES(8,1,1,'generic','9_1','http://a.test/post/9.png','http://a.test/post/9.png','Page','','image','pending','','2026-12-24T20:55:20Z','','staging/demo/generic/9_1.png','','staging/demo/generic/9_1.png','http://a.test/expires/9.png',0,0,0.0,89,'image/png','','556dc6cc1d01e3317e341eca52e124837c5109fa728b60cc5b99beae1dd483ce','',NULL,NULL,0,'');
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
	rejected_at TEXT NOT NULL, media_type TEXT NOT NULL DEFAULT '', duration_seconds REAL NOT NULL DEFAULT 0, content_sha256 TEXT NOT NULL DEFAULT '', phash TEXT NOT NULL DEFAULT '', remote_media_url TEXT NOT NULL DEFAULT '', creator_id INTEGER REFERENCES creators(id) ON DELETE SET NULL, source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL,
	UNIQUE (platform, source_item_id)
);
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
INSERT INTO jobs VALUES(1,'pull',1,1,NULL,'completed',8,0,6,'Pull finished: 8 queued, 0 skipped, 6 staged','','2026-12-24T20:55:20Z','2026-12-24T20:55:20Z','2026-12-24T20:55:20Z');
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
INSERT INTO sqlite_sequence VALUES('jobs',1);
INSERT INTO sqlite_sequence VALUES('duplicate_pairs',0);
INSERT INTO sqlite_sequence VALUES('creators',1);
INSERT INTO sqlite_sequence VALUES('sources',1);
INSERT INTO sqlite_sequence VALUES('items',8);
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
PRAGMA user_version=6;
