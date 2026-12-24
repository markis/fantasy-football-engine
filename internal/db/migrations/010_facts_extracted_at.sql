-- Track when fact extraction completed for a news_item (including items that
-- legitimately yield 0 facts or have no extractable body), preventing those
-- items from starving subsequent ExtractBatch runs indefinitely.
ALTER TABLE news_item ADD COLUMN IF NOT EXISTS facts_extracted_at TIMESTAMPTZ;

-- Backfill items that already have extracted facts so they are not re-queued.
UPDATE news_item ni
   SET facts_extracted_at = COALESCE(
       (SELECT MAX(f.extracted_at) FROM fact f WHERE f.news_item_id = ni.id),
       now()
   )
 WHERE ni.facts_extracted_at IS NULL
   AND EXISTS (SELECT 1 FROM fact f WHERE f.news_item_id = ni.id);
