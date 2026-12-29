package query

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"ff-engine/internal/models"
)

// fairTradeDelta is the difference in value up to which a trade is even.
const fairTradeDelta = 500

// EvaluateTrade returns structured data for a trade proposal, priced as
// leagueValues says. An item is a player, by name or Sleeper id, or a draft pick. If
// one has no value, the result has no value_delta: a difference that counts it as 0
// can point the wrong way.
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

	result := values.compareSides(&give, &get)
	result[colLeagueID] = leagueID
	return result, nil
}

// compareSides returns the items of both sides of a trade and their totals, and the difference if
// every item has a value.
func (v valueSource) compareSides(give, get *pricedSide) map[string]any {
	result := map[string]any{
		"give":           give.items,
		"get":            get.items,
		"give_total":     give.total,
		"get_total":      get.total,
		"recommendation": "incomplete: an item has no trade value",
	}
	v.describe(result)
	if give.priced && get.priced {
		delta := give.total - get.total
		result["value_delta"] = delta
		result["recommendation"] = tradeVerdict(delta)
	}
	return result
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

// add adds an item to the side. A nil value means that the source has none for it.
func (p *pricedSide) add(item map[string]any, value *int) {
	if value == nil {
		p.priced = false
	} else {
		item[colTradeValue] = *value
		p.total += *value
	}
	p.items = append(p.items, item)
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
		side.add(item, value)
	}
	return side, nil
}

// tradeItem looks up a draft pick or a player. The value is nil for an item that is
// unknown or unclear, and for one that the source has no value for.
func (s *Service) tradeItem(ctx context.Context, values valueSource, name string) (map[string]any, *int, error) {
	if pick, ok := models.ParsePick(name); ok {
		return s.tradePick(ctx, values, name, pick)
	}
	return s.tradePlayer(ctx, values, name)
}

// tradePlayer looks up a player by Sleeper id or by name. Of the players that a name
// fits, only those that the source lists count, if there are any: a namesake that it
// leaves out is rarely what a trade is about.
func (s *Service) tradePlayer(ctx context.Context, values valueSource, ref string) (map[string]any, *int, error) {
	found, err := s.matchPlayers(ctx, values, []string{ref})
	if err != nil {
		return nil, nil, fmt.Errorf("price %q: %w", ref, err)
	}
	var listed []playerMatch
	for _, match := range found[0] {
		if match.value != nil {
			match.profile[colTradeValue] = *match.value
		}
		if match.listed {
			listed = append(listed, match)
		}
	}
	matches := found[0]
	if len(listed) > 0 {
		matches = listed
	}
	if len(matches) != 1 {
		return unclearPlayer(ref, matches), nil, nil
	}
	item := map[string]any{statusFound: true}
	for _, field := range []string{colPlayerID, colFullName, colPosition, colTeam} {
		item[field] = matches[0].profile[field]
	}
	return item, matches[0].value, nil
}

func (s *Service) tradePick(
	ctx context.Context, values valueSource, name string, pick models.Pick,
) (map[string]any, *int, error) {
	item := map[string]any{colName: name}
	value, err := s.pricePick(ctx, values, pick, item)
	if err != nil {
		return nil, nil, fmt.Errorf("query trade value of %q: %w", name, err)
	}
	item[statusFound] = value != nil
	return item, value, nil
}

// pricePick returns the value of a pick, nil without one, and adds to item the tier that it
// is for. A pick without a tier counts as one in the middle of its round. Where the source has
// no value for the tier it can have one for the whole round, which is then the tier.
func (s *Service) pricePick(
	ctx context.Context, values valueSource, pick models.Pick, item map[string]any,
) (*int, error) {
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
		return value, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query pick value: %w", err)
	}
	item["tier"] = tier
	if assumed && tier != models.PickAny {
		item["tier_assumed"] = true
	}
	return value, nil
}
