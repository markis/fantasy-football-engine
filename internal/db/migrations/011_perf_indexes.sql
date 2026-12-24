-- Performance index hygiene:
-- 1. Replace ivfflat on fact.embedding (created on an empty table) with HNSW.
-- 2. Add leading (source, market, trade_value / sf_trade_value) indexes on
--    player_ranking for GetRankings and GetFreeAgents.
-- 3. Add league_id index on leaguemate_trade_asset for FK cascade deletes.
-- 4. Replace the source_id index on news_item with (source_id, created_at), so
--    the near-duplicate lookup reads only the items inside its time window.
-- 5. Drop 5 redundant prefix indexes already covered by PK/UNIQUE constraints.
--
-- The order matters: this file runs as one transaction, which keeps every lock
-- until the commit. The HNSW build, by far the slowest step, comes first so that
-- the other tables are locked only briefly. All drops come last, because DROP
-- INDEX also locks out readers: dropping the old fact index first would block
-- them for as long as the build takes.
--
-- The HNSW index has a name of its own, so a finished build is never repeated.
-- On a large database, build it before the upgrade with CREATE INDEX
-- CONCURRENTLY; this file then skips the slow step.

CREATE INDEX IF NOT EXISTS idx_fact_embedding_hnsw
  ON fact USING hnsw (embedding vector_cosine_ops)
  WHERE embedding IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_player_ranking_source_market_val
  ON player_ranking (source, market, trade_value DESC NULLS LAST);

CREATE INDEX IF NOT EXISTS idx_player_ranking_source_market_sf_val
  ON player_ranking (source, market, sf_trade_value DESC NULLS LAST);

CREATE INDEX IF NOT EXISTS idx_lta_league_id
  ON leaguemate_trade_asset (league_id);

CREATE INDEX IF NOT EXISTS idx_news_item_source_created
  ON news_item (source_id, created_at);

DROP INDEX IF EXISTS
  idx_fact_embedding,
  idx_news_item_source,
  idx_prh_player,
  idx_player_ranking_player,
  lm_league_roster,
  lrp_league_idx,
  news_chunk_news_item_id_idx;
