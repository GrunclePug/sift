-- Until 0.11.11, the items of these sites had an ID that could be another one with
-- every pull. A full pull gives all of them the one that stays. Others would stop
-- at the first posts they know.
UPDATE sources SET last_pulled_at = '' WHERE input_url LIKE '%weibo.c%' OR input_url LIKE '%fikfap.com%';
