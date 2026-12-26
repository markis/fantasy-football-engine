package query

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"ff-engine/internal/models"
	"ff-engine/internal/util"
)

// fairTradeDelta is the difference in value up to which a trade is even.
const fairTradeDelta = 500

// EvaluateTrade returns structured data for a trade proposal, priced as
// leagueValues says. An item is a player or a draft pick, by name. If one has no
// value, the result has no value_delta: a difference that counts it as 0 can
// point the wrong way.
func (s *Service) EvaluateTrade(
	ctx context.Context,
	giveNames, getNames []string,
	leagueID string,
	superflex *bool,
) (map[string]any, error) {
	values, err := s.leagueValues(ctx, leagueID, superflex)
	if err != nil {
		return nil, err
	}
	give, err := s.priceTradeSide(ctx, values, giveNames)
	if err != nil {
		return nil, err
	}
	get, err := s.priceTradeSide(ctx, values, getNames)
	if err != nil {
		return nil, err
	}

	result := map[string]any{
		"give":           give.items,
		"get":            get.items,
		"give_total":     give.total,
		"get_total":      get.total,
		"recommendation": "incomplete: an item has no trade value",
		colLeagueID:      leagueID,
	}
	values.describe(result)
	if give.priced && get.priced {
		delta := give.total - get.total
		result["value_delta"] = delta
		result["recommendation"] = tradeVerdict(delta)
	}
	return result, nil
}

// tradeVerdict says who a trade favors, given what the user pays on top.
func tradeVerdict(delta int) string {
	switch {
	case delta > fairTradeDelta:
		return "you're overpaying"
	case delta < -fairTradeDelta:
		return "good deal for you"
	default:
		return "fair"
	}
}

// pricedSide is what one side of a trade gives.
type pricedSide struct {
	items  []map[string]any
	total  int  // of the items that have a value
	priced bool // every item has one
}

func (s *Service) priceTradeSide(ctx context.Context, values valueSource, names []string) (pricedSide, error) {
	side := pricedSide{items: []map[string]any{}, priced: true}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		item, value, err := s.tradeItem(ctx, values, name)
		if err != nil {
			return pricedSide{}, err
		}
		if value == nil {
			side.priced = false
		} else {
			item[colTradeValue] = *value
			side.total += *value
		}
		side.items = append(side.items, item)
	}
	return side, nil
}

// tradeItem looks up a draft pick or a player by name. The value is nil for an
// item that is unknown, and for one that the source has no value for.
func (s *Service) tradeItem(ctx context.Context, values valueSource, name string) (map[string]any, *int, error) {
	if pick, ok := models.ParsePick(name); ok {
		return s.tradePick(ctx, values, name, pick)
	}
	return s.tradePlayer(ctx, values, name)
}

func (s *Service) tradePlayer(ctx context.Context, values valueSource, name string) (map[string]any, *int, error) {
	// Another spelling has to match the whole name: a part of it can span two
	// words, as "hall" does in "joshallen".
	q := "%" + strings.ToLower(name) + "%"
	var sleeperID string
	var fullName *string
	var value *int
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT p.sleeper_player_id, p.full_name, %[1]s
		FROM player p JOIN player_ranking r ON r.player_id = p.id
		WHERE r.source = $1 AND r.market = $2
		  AND (lower(p.full_name) LIKE $3 OR lower(p.last_name) LIKE $3 OR lower(p.search_full_name) = $4)
		ORDER BY %[1]s DESC NULLS LAST LIMIT 1
	`, values.column()), values.name, values.market, q, searchName(name)).Scan(&sleeperID, &fullName, &value)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]any{colName: name, statusFound: false}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("query trade value of %q: %w", name, err)
	}
	return map[string]any{colPlayerID: sleeperID, colFullName: util.StrOrEmpty(fullName), statusFound: true}, value, nil
}

// tradePick prices a pick without a tier as one in the middle of its round. Where
// the source has no value for the tier it can have one for the whole round, which
// the item then names as its tier.
func (s *Service) tradePick(
	ctx context.Context, values valueSource, name string, pick models.Pick,
) (map[string]any, *int, error) {
	assumed := pick.Tier == ""
	if assumed {
		pick.Tier = models.PickMid
	}
	var tier string
	var value *int
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT r.tier, %[1]s
		FROM pick_value r
		WHERE r.source = $1 AND r.market = $2 AND r.season = $3 AND r.round = $4
		  AND r.tier IN ($5, 'any') AND %[1]s IS NOT NULL
		ORDER BY r.tier = 'any' LIMIT 1
	`, values.column()), values.name, values.market, pick.Season, pick.Round, pick.Tier).Scan(&tier, &value)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]any{colName: name, statusFound: false}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("query trade value of %q: %w", name, err)
	}
	item := map[string]any{colName: name, "tier": tier, statusFound: true}
	if assumed && tier != models.PickAny {
		item["tier_assumed"] = true
	}
	return item, value, nil
}
