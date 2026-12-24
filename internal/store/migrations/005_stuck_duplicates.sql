-- Flagged items without an open pair were on no page: the queue leaves them to
-- the duplicates page, which lists open pairs. Return them to the queue.
UPDATE items SET dup_of_item_id = NULL, dup_of_rejected_id = NULL, dup_score = 0, dup_reason = ''
WHERE status IN ('pending', 'downloading', 'failed')
  AND (dup_of_item_id IS NOT NULL OR dup_of_rejected_id IS NOT NULL)
  AND NOT EXISTS (
	SELECT 1 FROM duplicate_pairs
	WHERE status = 'open' AND (left_item_id = items.id OR right_item_id = items.id)
  );

-- An approved item was kept despite its rejected copy.
UPDATE duplicate_pairs SET status = 'kept_both'
WHERE status = 'open' AND right_rejected_id IS NOT NULL
  AND left_item_id IN (SELECT id FROM items WHERE status = 'approved');
