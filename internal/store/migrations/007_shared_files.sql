-- Until 0.11.2, items with similar IDs could use the same file, which then holds
-- what the last one downloaded. In the queue, the others go without, so that
-- approving them downloads their own.
UPDATE items SET staged_path = ''
WHERE staged_path <> '' AND id NOT IN (SELECT MAX(id) FROM items GROUP BY staged_path);

UPDATE items SET thumb_path = ''
WHERE thumb_path <> '' AND library_path = '' AND id NOT IN (SELECT MAX(id) FROM items GROUP BY thumb_path);

-- The library stays as it is. To remove an item, sift looks for others that have
-- its files.
CREATE INDEX idx_items_library_path ON items(library_path);
CREATE INDEX idx_items_thumb_path ON items(thumb_path);
