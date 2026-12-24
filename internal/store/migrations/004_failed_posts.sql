-- Posts that a pull found but could not save. A post in here has been promised
-- one more try, so failing again does not ask for another full pull.
CREATE TABLE failed_posts (
	source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	source_item_id TEXT NOT NULL,
	PRIMARY KEY (source_id, source_item_id)
) WITHOUT ROWID;
