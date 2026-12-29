-- Dynasty Daddy lists many players that it has no value for at 0, and the tools took
-- them for worthless. The syncs store such a player without a value now.
UPDATE player_ranking
SET trade_value = NULLIF(trade_value, 0), sf_trade_value = NULLIF(sf_trade_value, 0)
WHERE trade_value = 0 OR sf_trade_value = 0;
