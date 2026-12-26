-- Every news item needs a usable published_at. The recency filters of
-- search_news, get_player_news and get_recent_news compare it with now(), and a
-- NULL row is invisible to all of them and sorts unpredictably wherever it
-- appears. Items whose feed (or API payload) gave no date are now dated from the
-- fetch instead, and this column records that the date was inferred.

ALTER TABLE news_item
  ADD COLUMN IF NOT EXISTS published_at_inferred BOOLEAN NOT NULL DEFAULT false;

-- In an UPDATE, every right-hand side reads the old row, so both assignments
-- see the original NULL.
UPDATE news_item
   SET published_at_inferred = (published_at IS NULL),
       published_at = COALESCE(published_at, fetched_at, created_at)
 WHERE published_at IS NULL;

-- Items without a date are dated from the fetch, from here on.
ALTER TABLE news_item
  ALTER COLUMN published_at SET DEFAULT now();
