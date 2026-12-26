-- Trade values of rookie draft picks. The value feeds list them next to the
-- players, but a row of player_ranking needs a player, which a pick is not.

CREATE TABLE IF NOT EXISTS pick_value (
  source         TEXT NOT NULL,
  market         INTEGER NOT NULL,
  season         INTEGER NOT NULL,
  round          INTEGER NOT NULL,
  -- 'any' is one value for the whole round, from a source without tiers for it.
  tier           TEXT NOT NULL CHECK (tier IN ('early', 'mid', 'late', 'any')),
  trade_value    INTEGER,
  sf_trade_value INTEGER,
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (source, market, season, round, tier)
);
