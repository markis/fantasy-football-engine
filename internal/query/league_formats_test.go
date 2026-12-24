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
		return fakeResult{}
	})
	svc := New(pool, nil, nil)
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"7": {Market: new(3)}})

	builtIn := "1312051514470055936"
	for leagueID, wantSource := range map[string]string{"7": srcFantasyCalc, builtIn: srcDynastyDaddy} {
		statements = nil
		if _, err := svc.EvaluateTrade(t.Context(), []string{"Josh Allen"}, nil, leagueID, new(false)); err != nil {
			t.Fatal(err)
		}
		if len(statements) != 1 || !strings.Contains(statements[0], wantSource) {
			t.Errorf("league %s: statements = %q, want one on %s", leagueID, statements, wantSource)
		}
	}
}
