-- Restoring a rejected item takes its media link, its creator and the settings of
-- its source. See addresses.go for the rest of this migration.
ALTER TABLE rejected_sources ADD COLUMN remote_media_url TEXT NOT NULL DEFAULT '';
ALTER TABLE rejected_sources ADD COLUMN creator_id INTEGER REFERENCES creators(id) ON DELETE SET NULL;
ALTER TABLE rejected_sources ADD COLUMN source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL;

-- Copies that were rejected on arrival have no item, only their creator's name.
UPDATE rejected_sources SET creator_id = (SELECT id FROM creators WHERE LOWER(name) = LOWER(creator_name) LIMIT 1);

-- The others lose their item along with their creator.
UPDATE rejected_sources SET remote_media_url = items.remote_media_url
FROM items
WHERE items.platform = rejected_sources.platform AND items.source_item_id = rejected_sources.source_item_id;

-- A label is the address as it was typed, and saving a source takes it from
-- there. That would now keep the parameters that were dropped, and what the
-- source found without them, rejected or not, would be queued again.
UPDATE sources SET label = input_url WHERE label LIKE '%?%';
