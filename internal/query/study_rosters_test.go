package query

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/sleeper"
)

// studySleeper answers the paths of the Sleeper API with these bodies, and any other
// one with an error.
func studySleeper(t *testing.T, answers map[string]string) *sleeper.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return sleeper.New(server.URL)
}

const inSeason = `{"week":16,"season":"2026","season_type":"regular"}`

func TestStudyRosters_SkipsTeamsThatAreOut(t *testing.T) {
	service := New(nil, nil, studySleeper(t, map[string]string{
		"/state/nfl": inSeason,
		"/user/7/leagues/nfl/2026": `[
			{"league_id":"1","name":"Dynasty","status":"post_season","settings":{"type":2}},
			{"league_id":"2","name":"Guillotine","status":"in_season","settings":{"type":3}},
			{"league_id":"3","name":"Last Chance","status":"in_season","settings":{"type":3}},
			{"league_id":"4","name":"Before the draft","status":"pre_draft","settings":{"type":0}},
			{"league_id":"5","name":"Finished redraft","status":"complete","settings":{"type":0}},
			{"league_id":"6","name":"Finished dynasty","status":"complete","settings":{"type":2}},
			{"league_id":"7","name":"Finished keeper","status":"complete","settings":{"type":1}},
			{"league_id":"8","name":"Left","status":"in_season","settings":{"type":0}},
			{"league_id":"9","name":"Broken","status":"in_season","settings":{"type":0}},
			{"league_id":"10","name":null,"status":"in_season","settings":null}
		]`,
		// The user can also be a co-owner. Sleeper keeps the empty lineup slots of a team without players.
		"/league/1/rosters": `[{"roster_id":1,"owner_id":"8","players":["40","50"]},
			{"roster_id":2,"owner_id":"9","co_owners":["7"],"players":["10","20"],"taxi":["30"],"settings":{"eliminated":null}}]`,
		"/league/2/rosters":  `[{"roster_id":1,"owner_id":"7","players":null,"starters":["0","0"],"settings":{"eliminated":9}}]`,
		"/league/3/rosters":  `[{"roster_id":1,"owner_id":"7","players":["60"],"settings":{"eliminated":3}}]`,
		"/league/4/rosters":  `[{"roster_id":1,"owner_id":"7","players":[]}]`,
		"/league/6/rosters":  `[{"roster_id":1,"owner_id":"7","players":["20","40"]}]`,
		"/league/7/rosters":  `[{"roster_id":1,"owner_id":"7","players":["70"]}]`,
		"/league/8/rosters":  `[{"roster_id":1,"owner_id":"8","players":["10"]}]`,
		"/league/10/rosters": `[{"roster_id":1,"owner_id":"7","players":["80"]}]`,
	}))
	got, err := service.studyRosters(t.Context(), "7")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "roster context", got.describe(), map[string]any{
		"user_id": "7",
		"leagues": []map[string]any{
			{"league_id": "1", "name": "Dynasty", "players": 3},
			{"league_id": "6", "name": "Finished dynasty", "players": 2},
			{"league_id": "7", "name": "Finished keeper", "players": 1},
			{"league_id": "10", "name": "10", "players": 1},
		},
		"skipped_leagues": []map[string]any{
			{"league_id": "2", "name": "Guillotine", "reason": "eliminated in week 9"},
			{"league_id": "3", "name": "Last Chance", "reason": "eliminated in week 3"},
			{"league_id": "4", "name": "Before the draft", "reason": "no players"},
			{"league_id": "5", "name": "Finished redraft", "reason": "season over"},
			{"league_id": "8", "name": "Left", "reason": "no team"},
			{"league_id": "9", "name": "Broken", "reason": "rosters unavailable"},
		},
	})

	for id, want := range map[string]string{
		"10": "Dynasty; free in Finished dynasty, Finished keeper, 10",
		"20": "Dynasty, Finished dynasty; free in Finished keeper, 10",
		"30": "Dynasty; free in Finished dynasty, Finished keeper, 10", // on the taxi squad
		"40": "Finished dynasty; free in Finished keeper, 10",          // another manager has him in Dynasty
		"50": "; free in Finished dynasty, Finished keeper, 10",
		"60": "; free in Dynasty, Finished dynasty, Finished keeper, 10", // on an eliminated team
	} {
		leagues, freeAgentIn := got.of(id, "WR")
		if status := strings.Join(leagues, ", ") + "; free in " + strings.Join(freeAgentIn, ", "); status != want {
			t.Errorf("player %s: %q, want %q", id, status, want)
		}
	}
	if leagues, freeAgentIn := got.of("99", "K"); len(leagues) != 0 || len(freeAgentIn) != 0 {
		t.Errorf("kicker in QB/RB/WR/TE leagues: leagues=%v, free=%v, want none", leagues, freeAgentIn)
	}
	rostered := got.rostered()
	slices.Sort(rostered)
	if want := []string{"10", "20", "30", "40", "50", "70", "80"}; !slices.Equal(rostered, want) {
		t.Errorf("rostered players %q, want %q", rostered, want)
	}
}

// In spring Sleeper asks for the leagues of the next season, which nobody may have
// created yet. The teams of a dynasty go on.
func TestStudyRosters_BetweenTwoSeasons(t *testing.T) {
	team := `[{"roster_id":1,"owner_id":"7","players":["10"]}]`
	answers := map[string]string{
		"/user/7/leagues/nfl/2027": `[{"league_id":"20","name":"Renewed","status":"pre_draft","previous_league_id":"1","settings":{"type":2}}]`,
		"/user/7/leagues/nfl/2026": `[
			{"league_id":"1","name":"Renewed","status":"complete","settings":{"type":2}},
			{"league_id":"2","name":"Not renewed","status":"complete","settings":{"type":2}},
			{"league_id":"3","name":"Redraft","status":"complete","settings":{"type":0}}]`,
		"/league/1/rosters": team, "/league/2/rosters": team, "/league/3/rosters": team, "/league/20/rosters": team,
	}
	for seasonType, want := range map[string][]string{"off": {"20", "2"}, "pre": {"20"}} {
		answers["/state/nfl"] = `{"week":0,"season":"2027","season_type":"` + seasonType + `"}`
		got, err := New(nil, nil, studySleeper(t, answers)).studyRosters(t.Context(), "7")
		if err != nil {
			t.Fatal(err)
		}
		leagues := make([]string, len(got.leagues))
		for i := range got.leagues {
			leagues[i] = got.leagues[i].id
		}
		if !slices.Equal(leagues, want) || len(got.skipped) != 0 {
			t.Errorf("season type %s: leagues %q, want %q; skipped %v", seasonType, leagues, want, got.skipped)
		}
	}
	delete(answers, "/user/7/leagues/nfl/2026")
	answers["/state/nfl"] = `{"week":0,"season":"2027","season_type":"off"}`
	if got, err := New(nil, nil, studySleeper(t, answers)).studyRosters(t.Context(), "7"); err == nil {
		t.Errorf("got %v without the leagues of last season, want an error", got)
	}
}

// Without any team, all news would seem to be about players of others.
func TestStudyRosters_SleeperIsDown(t *testing.T) {
	answers := map[string]string{"/state/nfl": inSeason}
	const twoLeagues = `[{"league_id":"1","name":"A","status":"in_season"},{"league_id":"2","name":"B","status":"complete"}]`
	for _, leagues := range []string{"", twoLeagues} {
		if leagues != "" {
			answers["/user/7/leagues/nfl/2026"] = leagues // but not the rosters
		}
		if got, err := New(nil, nil, studySleeper(t, answers)).studyRosters(t.Context(), "7"); err == nil {
			t.Errorf("leagues %q: got %v, want an error", leagues, got)
		}
	}
}
