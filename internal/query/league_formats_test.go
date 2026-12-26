package query

import (
	"strings"
	"testing"

	"ff-engine/internal/models"
)

func TestSetLeagueFormats_SelectsTradeValueSource(t *testing.T) {
	var statements []string
	pool := newFakePool(t, func(sql string) fakeResult {
		statements = append(statements, sql)
		if asksValuesDate(sql) {
			return noValuesDate
		}
		return fakeResult{}
	})
	svc := New(pool, nil, nil)
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"7": {Market: new(3)}})

	for leagueID, wantSource := range map[string]string{"7": srcFantasyCalc, "8": srcDynastyDaddy} {
		statements = nil
		if _, err := svc.EvaluateTrade(t.Context(), []string{"Josh Allen"}, nil, leagueID, new(false)); err != nil {
			t.Fatal(err)
		}
		// One for the day of the values, one for the player.
		if len(statements) != 2 || !strings.Contains(statements[0], wantSource) || !strings.Contains(statements[1], wantSource) {
			t.Errorf("league %s: statements = %q, want two on %s", leagueID, statements, wantSource)
		}
	}
}
