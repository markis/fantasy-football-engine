package query

import (
	"context"
	"fmt"
	"time"
)

const (
	formatOneQB     = "1QB"
	formatSuperflex = "superflex"

	// valuesDateSQL returns the day of the newest value of a source and market.
	// Dynasty Daddy dates its values. FantasyCalc does not, so they count from the
	// day they were synced.
	valuesDateSQL = `
		SELECT max(COALESCE(data_date::date, snapshot_date))
		FROM player_ranking WHERE source = $1 AND market = $2`
)

// valueSource is where the trade values of a league's players come from.
type valueSource struct {
	name      string
	market    int
	superflex bool
	asOf      *time.Time // the day of the values, nil without any
}

// defaultValues rank players where no league says which values count.
var defaultValues = valueSource{name: srcDynastyDaddy, market: dynastyDaddyMarket}

// leagueValues returns the source that prices the players of a league: its
// configured FantasyCalc market, or else Dynasty Daddy. Values of two sources do
// not compare, so every tool that prices a league has to ask here.
//
// A market has one format. For Dynasty Daddy, which has both, a nil superflex is
// looked up, see leagueSuperflex.
func (s *Service) leagueValues(ctx context.Context, leagueID string, superflex *bool) (valueSource, error) {
	values := defaultValues
	if lf, ok := s.leagueFormats[leagueID]; ok && lf.Market != nil {
		values.name, values.market = srcFantasyCalc, *lf.Market
		superflex = nil
	}
	var err error
	if values.superflex, err = s.leagueSuperflex(ctx, leagueID, superflex); err != nil {
		return valueSource{}, err
	}
	if err := s.pool.QueryRow(ctx, valuesDateSQL, values.name, values.market).Scan(&values.asOf); err != nil {
		return valueSource{}, fmt.Errorf("query the date of the %s values: %w", values.name, err)
	}
	return values, nil
}

// column returns the player_ranking column that holds the values.
func (v valueSource) column() string {
	return tradeValueColumn(v.name, v.superflex)
}

// describe adds to a result where its values come from, so that nobody compares
// them with values of another source or format.
func (v valueSource) describe(result map[string]any) {
	result[colSource] = v.name
	result["format"] = formatOneQB
	if v.superflex {
		result["format"] = formatSuperflex
	}
	if v.asOf != nil {
		result["as_of"] = v.asOf.Format(time.DateOnly)
	}
}
