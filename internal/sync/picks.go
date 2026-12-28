package sync

import (
	"context"
	"fmt"

	"ff-engine/internal/db"
	"ff-engine/internal/models"
)

// storePickValuesSQL replaces the pick values of a source and market. It is one
// statement, so no reader finds the table without them.
const storePickValuesSQL = `
	WITH fresh AS (
		INSERT INTO pick_value (source, market, season, round, tier, trade_value, sf_trade_value)
		SELECT $1, $2, pick.season, pick.round, pick.tier, pick.trade_value, pick.sf_trade_value
		FROM unnest($3::int[], $4::int[], $5::text[], $6::int[], $7::int[])
			AS pick (season, round, tier, trade_value, sf_trade_value)
		ON CONFLICT (source, market, season, round, tier) DO UPDATE SET
			trade_value = EXCLUDED.trade_value, sf_trade_value = EXCLUDED.sf_trade_value, updated_at = now()
		RETURNING season, round, tier
	)
	DELETE FROM pick_value old
	WHERE old.source = $1 AND old.market = $2 AND NOT EXISTS (
		SELECT FROM fresh WHERE (fresh.season, fresh.round, fresh.tier) = (old.season, old.round, old.tier))
`

// pickValues are the draft picks of one feed, with a value each.
type pickValues map[models.Pick]pickValue

// pickValue is what a pick is worth, nil in a format that the source has no value
// for.
type pickValue struct{ oneQB, superflex *int }

// add takes the value of a feed row that names a draft pick. It reports false for
// any other row, and for a pick without a value: the feeds keep the picks of a
// past draft at 0.
func (v pickValues) add(name string, value pickValue) bool {
	pick, ok := models.ParsePick(name)
	value = pickValue{oneQB: positive(value.oneQB), superflex: positive(value.superflex)}
	if !ok || value == (pickValue{}) {
		return false
	}
	if pick.Tier == "" {
		pick.Tier = models.PickAny
	}
	v[pick] = value
	return true
}

// store replaces the stored picks of a source and market. Without any it leaves
// them alone, as deleteStaleRankings does after an empty sync.
func (v pickValues) store(ctx context.Context, pool *db.Pool, source string, market int) error {
	if len(v) == 0 {
		return nil
	}
	var seasons, rounds []int
	var tiers []string
	var oneQB, superflex []*int
	for pick, value := range v {
		seasons, rounds, tiers = append(seasons, pick.Season), append(rounds, pick.Round), append(tiers, pick.Tier)
		oneQB, superflex = append(oneQB, value.oneQB), append(superflex, value.superflex)
	}
	if _, err := pool.Exec(ctx, storePickValuesSQL, source, market, seasons, rounds, tiers, oneQB, superflex); err != nil {
		return fmt.Errorf("store the pick values of %s/%d: %w", source, market, err)
	}
	return nil
}

// positive returns a trade value of a feed, nil for 0. The feeds have that for a player
// or pick that they know no value for, which does not make it worthless.
func positive(n *int) *int {
	if n == nil || *n <= 0 {
		return nil
	}
	return n
}
