package query

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
)

// assessedRosters are the teams of a league of four: a strong and old one, one in
// the middle, a young one and one that is only old.
const assessedRosters = `[
	{"roster_id":1,"owner_id":"old-stars","co_owners":["helper"],"players":["qb","rb","404","kicker"]},
	{"roster_id":2,"owner_id":"middle","players":["wr"]},
	{"roster_id":3,"owner_id":"young","players":["rookie","unknown-age"]},
	{"roster_id":4,"owner_id":"old","players":["old-te"]}]`

// newAssessmentDB serves the league above, with a value for its players.
func newAssessmentDB(t *testing.T) *stagedDB {
	t.Helper()
	return newStagedDB(t, assessedRosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
		rows: [][]string{
			{"qb", "Old Passer", "QB", "BUF", "31", "9000"},    // keeps 90%
			{"rb", "Old Runner", "RB", "SF", "28", "1501"},     // keeps 50%
			{"kicker", "Some Kicker", "K", "SF", "26", "NULL"}, // not in the rankings
			{"wr", "Good Catcher", "WR", "ATL", "25", "9800"},
			{"rookie", "Young Runner", "RB", "NE", "22", "3000"},
			{"unknown-age", "Young Catcher", "WR", "NE", "NULL", "100"},
			{"old-te", "Old End", "TE", "KC", "36", "2000"}, // keeps 30%
		},
	}})
}

// assertFields checks the named fields of a tool result. A nil value stands for a
// field that must not be there.
func assertFields(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if value == nil {
			if extra, ok := got[field]; ok {
				t.Errorf("%s: %s = %v, want none", what, field, extra)
			}
			continue
		}
		assertSameJSON(t, what+": "+field, got[field], value)
	}
}

// A contention audit quotes these instead of adding the players up itself.
func TestEvaluateRosterAssessesTheTeam(t *testing.T) {
	db := newAssessmentDB(t)
	got, err := db.svc.EvaluateRoster(t.Context(), "lg", "old-stars", new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertFields(t, "old-stars", got, map[string]any{
		"zone": models.ZoneContender, "teams": 4,
		"total_value": 10501, "win_now": 10501, "win_now_rank": 1,
		"future": 8851, "future_rank": 2, // 8100 + 750.5
		"value_by_position": map[string]any{"QB": 9000, "RB": 1501, "K": 0},
		"age_bands": []map[string]any{
			{"ages": "23 and under", "players": 0, "value": 0},
			{"ages": "24-26", "players": 1, "value": 0},
			{"ages": "27-29", "players": 1, "value": 1501},
			{"ages": "30 and over", "players": 1, "value": 9000},
		},
	})
	// The players of the whole league, for the ranks.
	db.assertLastStatement(t, []string{`= ANY( '{qb,rb,404,kicker,wr,rookie,unknown-age,old-te}' )`}, nil)

	got, err = db.svc.EvaluateRoster(t.Context(), "lg", "young", new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertFields(t, "young", got, map[string]any{
		"zone": models.ZoneFringe, "win_now": 3100, "win_now_rank": 3, "future": 3100, "future_rank": 3,
		"value_by_position": map[string]any{"RB": 3000, "WR": 100},
		"age_bands": []map[string]any{
			{"ages": "23 and under", "players": 1, "value": 3000},
			{"ages": "24-26", "players": 0, "value": 0},
			{"ages": "27-29", "players": 0, "value": 0},
			{"ages": "30 and over", "players": 0, "value": 0},
			{"ages": "unknown", "players": 1, "value": 100},
		},
	})
}

// The place in the league does not depend on which of its teams a caller asks for.
func TestEvaluateLeagueAssessesTeamsAgainstTheWholeLeague(t *testing.T) {
	db := newAssessmentDB(t)
	want := map[string]map[string]any{
		"old-stars": {"zone": models.ZoneContender, "win_now_rank": 1, "future": 8851, "future_rank": 2, "teams": 4},
		"middle":    {"zone": models.ZoneFringe, "win_now_rank": 2, "future": 9800, "future_rank": 1, "teams": 4},
		"young":     {"zone": models.ZoneFringe, "win_now_rank": 3, "future": 3100, "future_rank": 3, "teams": 4},
		"old":       {"zone": models.ZoneTanking, "win_now_rank": 4, "future": 600, "future_rank": 4, "teams": 4},
	}
	want["helper"] = want["old-stars"]
	for name, opts := range map[string]LeagueEvaluationOptions{
		"every team":      {},
		"full rosters":    {IncludePlayers: true},
		"one roster":      {RosterID: 4},
		"some managers":   {UserIDs: []string{"old", "young"}},
		"owner and co":    {UserIDs: []string{"old-stars", "helper"}},
		"unknown manager": {UserIDs: []string{"stranger", "middle"}},
	} {
		opts.Superflex = new(false)
		teams, err := db.svc.EvaluateLeague(t.Context(), "lg", opts)
		if err != nil {
			t.Fatal(err)
		}
		for i, team := range teams {
			userID := strField(team, colUserID)
			if len(opts.UserIDs) > 0 && userID != opts.UserIDs[i] {
				t.Errorf("%s: team %d belongs to %s, want %s", name, i, userID, opts.UserIDs[i])
			}
			if userID != "stranger" {
				assertFields(t, name+": "+userID, team, want[userID])
			}
		}
	}
}

// A summary leaves the breakdown to evaluate_roster, or a league takes over 10 KB.
func TestEvaluateLeagueSummaryIsBrief(t *testing.T) {
	db := newAssessmentDB(t)
	teams, err := db.svc.EvaluateLeague(t.Context(), "lg", LeagueEvaluationOptions{RosterID: 1, Superflex: new(false)})
	if err != nil || len(teams) != 1 {
		t.Fatalf("got %v, %v, want one team", teams, err)
	}
	assertFields(t, "summary", teams[0], map[string]any{"value_by_position": nil, "age_bands": nil, "roster": nil})
}

// Nobody rebuilds in a redraft league, and without values there is nothing to rank.
func TestEvaluateRosterWithoutADynastyZone(t *testing.T) {
	db := newAssessmentDB(t)
	db.svc.SetLeagueFormats(map[string]models.LeagueFormat{"redraft": {NumQbs: 1, Type: models.LeagueTypeRedraft}})
	got, err := db.svc.EvaluateRoster(t.Context(), "redraft", "old-stars", nil)
	if err != nil {
		t.Fatal(err)
	}
	assertFields(t, "redraft league", got, map[string]any{
		"total_value": 10501, "value_by_position": map[string]any{"QB": 9000, "RB": 1501, "K": 0},
		"win_now": nil, "win_now_rank": nil, "future": nil, "future_rank": nil, "teams": nil, "zone": nil,
	})

	unpriced := newStagedDB(t, assessedRosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{}})
	got, err = unpriced.svc.EvaluateRoster(t.Context(), "lg", "old-stars", new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertFields(t, "league without values", got, map[string]any{
		"win_now": 0, "future": 0, "win_now_rank": nil, "future_rank": nil, "teams": nil, "zone": nil,
	})
}
