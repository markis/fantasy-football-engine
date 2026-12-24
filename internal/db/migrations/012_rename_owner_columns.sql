-- Rename owner-tracking columns and indexes from author-specific names to
-- generic owner names (matching sleeper.userId in config.yaml).

ALTER TABLE league RENAME COLUMN is_markis_league TO is_owner_league;
ALTER INDEX league_markis_idx RENAME TO league_owner_idx;

ALTER TABLE sleeper_user RENAME COLUMN is_markis TO is_owner;

ALTER TABLE league_manager RENAME COLUMN is_markis TO is_owner;
ALTER INDEX lm_markis_idx RENAME TO lm_owner_idx;

ALTER TABLE leaguemate_transaction RENAME COLUMN is_markis_league TO is_owner_league;
ALTER INDEX lt_markis_idx RENAME TO lt_owner_idx;
