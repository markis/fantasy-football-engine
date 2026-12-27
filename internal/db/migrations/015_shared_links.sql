-- Several articles of a source can have the same link: Rotowire links every note
-- about a player to the player's page. The unique index let the source have one
-- article per link, so each note replaced the one before. The index stays for
-- lookups, but no longer has to be unique.

CREATE INDEX IF NOT EXISTS news_item_source_canonical_hash_idx
  ON news_item (source_id, canonical_url_hash)
  WHERE canonical_url_hash IS NOT NULL;

DROP INDEX IF EXISTS news_item_source_canonical_hash_key;
