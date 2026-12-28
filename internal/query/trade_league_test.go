package query

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// tradeLeagueFields is a dynasty of five teams in its regular season, as Sleeper answers
// for it. The account 100 owns roster 1, whose first-round pick of 2027 is with Bob.
var tradeLeagueFields = map[string]string{
	"me": `{"user_id":"100"}`,
	"league": `{"league_id":"lg-1","name":"Test Dynasty","sport":"nfl","season":"2026","status":"in_season","settings":
		{"type":2,"pick_trading":1,"draft_rounds":5,"trade_deadline":99,"last_scored_leg":12}}`,
	"rosters": `[{"roster_id":1,"owner_id":"100","players":["11","12","13","14","15","BUF"]},
		{"roster_id":2,"owner_id":"200","co_owners":["250"],"players":["21","22","23","24"]},
		{"roster_id":3,"owner_id":"300","players":["31"]},
		{"roster_id":4,"owner_id":"400","players":["41"]},
		{"roster_id":5,"owner_id":null,"players":["51"]}]`,
	"users": `[{"user_id":"100","display_name":"Owner","metadata":{"team_name":"Home Team"}},
		{"user_id":"200","display_name":"alice","metadata":{"team_name":"Alice's (Aces)"}},
		{"user_id":"250","display_name":"alice_helper"},
		{"user_id":"300","display_name":"Bob","metadata":{"team_name":"Winners"}},
		{"user_id":"400","display_name":"carol","metadata":{"team_name":"winners"}},
		{"user_id":"900","display_name":"spectator"}]`,
	"picks": `[{"season":"2027","round":1,"roster_id":1,"owner_id":3,"previous_owner_id":1},
		{"season":"2027","round":1,"roster_id":2,"owner_id":1,"previous_owner_id":2},
		{"season":"2027","round":2,"roster_id":3,"owner_id":2,"previous_owner_id":3},
		{"season":"2028","round":1,"roster_id":1,"owner_id":1,"previous_owner_id":3},
		{"season":"2027","round":3,"roster_id":5,"owner_id":4,"previous_owner_id":5}]`,
	"open": `[]`,
}

// tradeLeagueReply is Sleeper's answer for that league, with other values for some fields.
func tradeLeagueReply(changes map[string]string) string {
	fields := make([]string, 0, len(tradeLeagueFields))
	for name, value := range tradeLeagueFields {
		if changed, ok := changes[name]; ok {
			value = changed
		}
		fields = append(fields, `"`+name+`":`+value)
	}
	return `{"data":{` + strings.Join(fields, ",") + `}}`
}

func newTestTradeLeague(t *testing.T, changes map[string]string) *tradeLeague {
	t.Helper()
	fake := newFakeGraphQL(t, "tok", func(string) string { return tradeLeagueReply(changes) })
	trades, err := fake.client.LeagueTrades(t.Context(), "lg-1")
	if err != nil {
		t.Fatal(err)
	}
	return &tradeLeague{trades}
}

func TestFindTeam(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	for ref, want := range map[string]int{
		"alice": 2, " Alice ": 2, "BOB": 3, "Home Team": 1, "alice's (aces)": 2,
		"alice_helper": 2, // manages the team as well
		"4":            4, "roster 4": 4, "Roster 5": 5,
	} {
		if got, err := league.findTeam(ref); err != nil || got != want {
			t.Errorf("%q: got roster %d with error %v, want %d", ref, got, err, want)
		}
	}
	for ref, want := range map[string][]string{
		"Winners":   {`"Winners"`, "Bob (roster 3)", "carol (roster 4)"}, // two teams have this name
		"dave":      {`"dave"`, "Owner", "alice", "Bob", "carol", "roster 5"},
		"ali":       {`"ali"`}, // no guess
		"6":         {`"6"`},
		"roster 6":  {`"roster 6"`},
		"spectator": {`"spectator"`}, // in the league without a team
		"":          {`""`},
	} {
		got, err := league.findTeam(ref)
		if err == nil {
			t.Errorf("%q: got roster %d, want an error", ref, got)
			continue
		}
		for _, part := range want {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%q: got the error %q, want one with %s", ref, err, part)
			}
		}
	}
}

// What the tools print for a team has to work as an argument, too.
func TestTeamNameFindsItsTeam(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	for rosterID, want := range map[int]string{1: "Owner", 2: "alice", 3: "Bob", 5: "roster 5", 9: "roster 9"} {
		if got := league.teamName(rosterID); got != want {
			t.Errorf("roster %d: got the name %q, want %q", rosterID, got, want)
		}
	}
	for _, users := range []string{
		tradeLeagueFields["users"],
		// A team named after the manager of another one, and a manager whose name is a number.
		`[{"user_id":"200","display_name":"alice"},{"user_id":"300","display_name":"Bob","metadata":{"team_name":"ALICE"}},
			{"user_id":"400","display_name":"2026"}]`,
		// Sleeper sends names that are blank or null as well.
		`[{"user_id":"200","display_name":" "},{"user_id":"300","display_name":null,"metadata":null}]`,
		`[]`,
	} {
		named := newTestTradeLeague(t, map[string]string{"users": users})
		for _, roster := range named.Rosters {
			name := named.teamName(int(roster.RosterID))
			if got, err := named.findTeam(name); err != nil || got != int(roster.RosterID) {
				t.Errorf("%q: got roster %d with error %v, want %d", name, got, err, roster.RosterID)
			}
		}
	}
	// Here it cannot: the name is that of roster 3 and the number of roster 4.
	league = newTestTradeLeague(t, map[string]string{"users": `[{"user_id":"300","display_name":"4"}]`})
	if got, err := league.findTeam("4"); err == nil || !strings.Contains(err.Error(), "4 (roster 3)") {
		t.Errorf("a name that is the number of another roster: got %d with error %v, want one that lists both", got, err)
	}
	if got, err := league.findTeam("roster 4"); err != nil || got != 4 {
		t.Errorf("roster 4: got %d with error %v", got, err)
	}
}

func TestParseAskedPick(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	for ref, want := range map[string]askedPick{
		"2027 2nd":                   {Pick: models.Pick{Season: 2027, Round: 2}},
		"2027 2nd (alice)":           {models.Pick{Season: 2027, Round: 2}, "alice"},
		"2027 5th ( Alice's (Aces))": {models.Pick{Season: 2027, Round: 5}, "Alice's (Aces)"},
		"2027 early 1st (roster 5)":  {models.Pick{Season: 2027, Round: 1, Tier: models.PickEarly}, "roster 5"},
		"2027 1st (3)":               {models.Pick{Season: 2027, Round: 1}, "3"},
		"2027 1st (Late)":            {Pick: models.Pick{Season: 2027, Round: 1, Tier: models.PickLate}}, // as evaluate_trade
		"2027 1st (Late Round QB)":   {models.Pick{Season: 2027, Round: 1}, "Late Round QB"},
	} {
		if got, ok := league.parseAskedPick(ref); !ok || got != want {
			t.Errorf("%q: got %+v, %v, want %+v", ref, got, ok, want)
		}
	}
	for _, ref := range []string{"", "Josh Allen", "Josh Allen (alice)", "4984", "2027 (alice)", "alice's 2027 2nd"} {
		if got, ok := league.parseAskedPick(ref); ok {
			t.Errorf("%q: got %+v, want no pick", ref, got)
		}
	}
}

// Taken for a tier or a filler, the name would be lost, and the pick of somebody else found.
func TestParseAskedPickOfAManagerCalledLikeAPickWord(t *testing.T) {
	league := newTestTradeLeague(t, map[string]string{
		"users": `[{"user_id":"100","display_name":"Owner"},{"user_id":"200","display_name":"Rookie","metadata":{"team_name":"The Pick"}},
			{"user_id":"300","display_name":"Mid"},{"user_id":"400","display_name":"carol","metadata":{"team_name":"mid"}}]`,
	})
	for ref, want := range map[string]askedPick{
		"2027 1st (Rookie)":       {models.Pick{Season: 2027, Round: 1}, "Rookie"},
		"2027 late 1st (rookie)":  {models.Pick{Season: 2027, Round: 1, Tier: models.PickLate}, "rookie"},
		"2027 1st ( the pick )":   {models.Pick{Season: 2027, Round: 1}, "the pick"},
		"2027 1st (Mid)":          {models.Pick{Season: 2027, Round: 1}, "Mid"},
		"2027 1st (Late)":         {Pick: models.Pick{Season: 2027, Round: 1, Tier: models.PickLate}},
		"2027 rookie 1st":         {Pick: models.Pick{Season: 2027, Round: 1}},
		"2027 mid 1st (Owner)":    {models.Pick{Season: 2027, Round: 1, Tier: models.PickMid}, "Owner"},
		"2027 early 1st (Rookie)": {models.Pick{Season: 2027, Round: 1, Tier: models.PickEarly}, "Rookie"},
	} {
		if got, ok := league.parseAskedPick(ref); !ok || got != want {
			t.Errorf("%q: got %+v, %v, want %+v", ref, got, ok, want)
		}
	}
}

func TestTradesNeedAnNFLLeague(t *testing.T) {
	for _, sport := range []string{`"nba"`, `null`} {
		svc, fake := newTradeService(t, map[string]string{
			"league": `{"league_id":"lg-1","sport":` + sport + `,"season":"2026","status":"in_season","settings":{"type":2,"pick_trading":1}}`,
		})
		// The database has NFL players only, and would name them for the ids of others.
		if got, err := svc.PreviewTrade(t.Context(), tradeWithAlice("11", "21")); !errors.Is(err, errTradeSport) {
			t.Errorf("%s: got the preview %v with error %v, want errTradeSport", sport, got, err)
		}
		if got, err := svc.PendingTrades(t.Context(), "lg-1"); !errors.Is(err, errTradeSport) {
			t.Errorf("%s: got the trades %v with error %v, want errTradeSport", sport, got, err)
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("%s: sent %v", sport, sent)
		}
	}
}

func TestOriginalOwner(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	const me, alice, bob, carol = 1, 2, 3, 4
	for name, tc := range map[string]struct {
		ref  string
		from int
		want int
	}{
		"the own one":                      {"2027 3rd", me, me},
		"the only one, from another team":  {"2027 1st", me, alice},
		"with its owner":                   {"2027 1st (Alice)", me, alice},
		"one of two, the own":              {"2027 2nd (alice)", alice, alice},
		"one of two, that of another team": {"2027 2nd (Bob)", alice, bob},
		"owner without a name":             {"2027 3rd (roster 5)", carol, 5},
		"traded away and back":             {"2028 1st", me, me},
		"fifth round":                      {"2029 5th", me, me},
		"a tier is only for the price":     {"2027 late 3rd", me, me},
	} {
		asked, ok := league.parseAskedPick(tc.ref)
		if !ok {
			t.Fatalf("%s: %q is no pick", name, tc.ref)
		}
		if got, err := league.originalOwner(asked, tc.from); err != nil || got != tc.want {
			t.Errorf("%s: got roster %d with error %v, want %d", name, got, err, tc.want)
		}
	}
}

func TestOriginalOwnerRefuses(t *testing.T) {
	const me, alice, bob, carol = 1, 2, 3, 4
	for name, tc := range map[string]struct {
		changes map[string]string
		ref     string
		from    int
		want    []string // parts of the error
	}{
		"several, without an owner": {
			nil, "2027 2nd", alice, []string{"alice", `"2027 2nd (alice)"`, `"2027 2nd (Bob)"`},
		},
		"several, without the owner of a pick in the third round": {
			nil, "2027 3rd", carol, []string{`"2027 3rd (carol)"`, `"2027 3rd (roster 5)"`},
		},
		"traded away":     {nil, "2027 2nd (Bob)", bob, []string{"Bob", "2027 2nd (Bob)"}},
		"the last one":    {nil, "2027 2nd", bob, []string{"Bob", "no 2027 2nd"}},
		"never had":       {nil, "2027 1st (Bob)", me, []string{"Owner", "2027 1st (Bob)", `"2027 1st (alice)"`}},
		"of nobody":       {nil, "2027 1st (dave)", me, []string{`"dave"`, "alice"}},
		"drafted already": {nil, "2026 1st", me, []string{"2026 1st", "2027 to 2029", "1 to 5"}},
		"too far ahead":   {nil, "2030 1st", me, []string{"2030 1st", "2027 to 2029"}},
		"no such round": {
			map[string]string{"league": `{"season":"2026","status":"in_season","settings":{"type":2,"pick_trading":1,"draft_rounds":4}}`},
			"2027 5th", me,
			[]string{"2027 5th", "1 to 4"},
		},
		// It has the rounds of its own draft, not those of the later ones.
		"first draft": {
			map[string]string{"league": `{"season":"2026","status":"pre_draft","settings":{"type":2,"pick_trading":1,"draft_rounds":4}}`},
			"2026 5th", me,
			[]string{"2026 5th", "first draft", "an auction has none", "Sleeper app"},
		},
		"first draft of a keeper league": {
			map[string]string{"league": `{"season":"2026","status":"drafting","previous_league_id":"0","roster_positions":["QB","RB"],
				"settings":{"type":1,"pick_trading":1}}`},
			"2026 3rd", me,
			[]string{"2026 3rd", "first draft", "Sleeper app"},
		},
		"the draft after the first": {
			map[string]string{"league": `{"season":"2026","status":"pre_draft","settings":{"type":2,"pick_trading":1,"draft_rounds":4}}`},
			"2027 5th", me,
			[]string{"2027 5th", "2026 to 2028", "1 to 4"},
		},
		"not the first draft": {
			map[string]string{"league": `{"season":"2026","status":"pre_draft","previous_league_id":"7",
				"settings":{"type":2,"pick_trading":1,"draft_rounds":4}}`},
			"2026 5th", me,
			[]string{"2026 5th", "2026 to 2028", "1 to 4"},
		},
		"no trading of picks": {
			map[string]string{"league": `{"season":"2026","status":"in_season","settings":{"type":2}}`},
			"2027 1st", me,
			[]string{"no draft picks"},
		},
	} {
		league := newTestTradeLeague(t, tc.changes)
		asked, ok := league.parseAskedPick(tc.ref)
		if !ok {
			t.Fatalf("%s: %q is no pick", name, tc.ref)
		}
		got, err := league.originalOwner(asked, tc.from)
		if err == nil {
			t.Errorf("%s: got roster %d, want an error", name, got)
			continue
		}
		for _, part := range tc.want {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: got the error %q, want one with %s", name, err, part)
			}
		}
	}
}

func TestPickName(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	for want, pick := range map[string]sleeper.TradeDraftPick{
		"2027 1st (alice)":     {Season: "2027", Round: 1, RosterID: 2, OwnerID: 3, PreviousOwnerID: 1},
		"2028 2nd (Bob)":       {Season: "2028", Round: 2, RosterID: 3},
		"2028 3rd (roster 5)":  {Season: "2028", Round: 3, RosterID: 5},
		"2028 5th (Owner)":     {Season: "2028", Round: 5, RosterID: 1},
		"2028 11th (Owner)":    {Season: "2028", Round: 11, RosterID: 1},
		"2028 21st (roster 9)": {Season: "2028", Round: 21, RosterID: 9},
	} {
		if got := league.pickName(pick); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// A caller copies the name of a pick from the open trades or from an error.
func TestParseAskedPickReadsPickName(t *testing.T) {
	league := newTestTradeLeague(t, nil)
	for round := 1; round <= 30; round++ {
		name := league.pickName(sleeper.TradeDraftPick{Season: "2027", Round: sleeper.FlexInt(round), RosterID: 5})
		want := askedPick{models.Pick{Season: 2027, Round: round}, "roster 5"}
		if got, ok := league.parseAskedPick(name); !ok || got != want {
			t.Errorf("%q: got %+v, %v, want %+v", name, got, ok, want)
		}
	}
}

// Sleeper leaves an offer that ran out as proposed.
func TestOpenTrades(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	league := newTestTradeLeague(t, map[string]string{"open": `[
		{"transaction_id":"1","type":"trade","status":"proposed","settings":null},
		{"transaction_id":"2","type":"trade","status":"proposed","settings":{"expires_at":1800000001}},
		{"transaction_id":"3","type":"trade","status":"proposed","settings":{"expires_at":1800000000}},
		{"transaction_id":"4","type":"trade","status":"pending","settings":{"expires_at":1700000000}},
		{"transaction_id":"5","type":"trade","status":"complete"},
		{"transaction_id":"6","type":"trade","status":"rejected"},
		{"transaction_id":"7","type":"waiver","status":"pending"},
		{"transaction_id":"8","type":"trade","status":"proposed","settings":{"expires_at":0}}]`}) // for the app, 0 is no expiry
	open := league.openTrades(now)
	got := make([]string, len(open))
	for i := range open {
		got[i] = string(open[i].TxnID)
	}
	if want := []string{"1", "2", "4", "8"}; !slices.Equal(got, want) {
		t.Errorf("got the trades %v, want %v: an offer that expired is not open, an accepted trade is", got, want)
	}
}

// The manager of one team can help with another, and both can be in the same trade.
func TestCreatorTeam(t *testing.T) {
	const helpsOther = `[{"roster_id":1,"owner_id":"100","co_owners":["200"]},{"roster_id":2,"owner_id":"200","co_owners":["100"]},
		{"roster_id":3,"owner_id":"300","co_owners":["400"]}]`
	for name, tc := range map[string]struct {
		creator string
		teams   []int
		want    int
	}{
		"owner of the first":            {"100", []int{1, 2}, 1},
		"owner of the second":           {"200", []int{1, 2}, 2},
		"whatever the order":            {"100", []int{2, 1}, 1},
		"only a co-manager in it":       {"400", []int{2, 3}, 3},
		"owns a team that is not in it": {"200", []int{1, 3}, 1},
		"in none of them":               {"400", []int{1, 2}, 0},
		"nobody":                        {"", []int{1, 2}, 0},
	} {
		league := newTestTradeLeague(t, map[string]string{"rosters": helpsOther})
		txn := &sleeper.Transaction{Creator: sleeper.FlexString(tc.creator), RosterIDs: tc.teams}
		if got := league.creatorTeam(txn); got != tc.want {
			t.Errorf("%s: got the team %d, want %d", name, got, tc.want)
		}
	}
}
