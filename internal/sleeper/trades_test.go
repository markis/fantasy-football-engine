package sleeper

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// leagueTradesReply answers for a league of three teams. The account 100 owns roster 4.
func leagueTradesReply(fields map[string]string) string {
	reply := map[string]json.RawMessage{
		"me":     json.RawMessage(`{"user_id":"100"}`),
		"league": json.RawMessage(`{"league_id":"lg-1","season":"2026","status":"in_season","settings":{"type":2}}`),
		"rosters": json.RawMessage(`[{"roster_id":3,"owner_id":"9","players":["11","BUF"]},
			{"roster_id":4,"owner_id":"100","co_owners":["8"],"players":["22"]},{"roster_id":7,"owner_id":null,"players":null}]`),
		"users": json.RawMessage(`[{"user_id":"9","display_name":"nine","metadata":{"team_name":"Nine Lives"}}]`),
		"picks": json.RawMessage(`[{"season":"2027","round":2,"roster_id":7,"owner_id":4,"previous_owner_id":3}]`),
		"open": json.RawMessage(`[{"transaction_id":"5","type":"trade","status":"proposed","creator":"9","leg":3,
			"roster_ids":[3,4],"adds":{"11":4},"drops":{"11":3},"draft_picks":["4,2027,1,3,4"],"waiver_budget":[]}]`),
	}
	for field, value := range fields {
		if value == "" {
			delete(reply, field)
			continue
		}
		reply[field] = json.RawMessage(value)
	}
	raw, err := json.Marshal(map[string]any{"data": reply})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestLeagueTradesReadsTheLeagueAtOnce(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(leagueTradesReply(nil)))
	got, err := fake.client.LeagueTrades(t.Context(), "lg-1")
	if err != nil {
		t.Fatal(err)
	}
	for what, pair := range map[string][2]any{
		"account":     {[]any{got.UserID, got.MyRosterID}, []any{"100", 4}},
		"league":      {[]any{got.League.LeagueID, got.League.Season, got.League.Settings.Type}, []any{"lg-1", "2026", 2}},
		"players":     {[]any{got.Rosters[0].Players, got.Rosters[2].Players}, []any{[]string{"11", "BUF"}, nil}},
		"managers":    {[]any{got.Rosters[1].OwnerID, got.Rosters[1].CoOwners}, []any{"100", []string{"8"}}},
		"users":       {got.Users[0].DisplayName, "nine"},
		"team name":   {got.Users[0].Metadata, map[string]any{"team_name": "Nine Lives"}},
		"picks":       {got.Picks, []TradedPick{{Season: 2027, Round: 2, RosterID: 7, OwnerID: 4, PreviousOwnerID: 3}}},
		"offered by":  {[]any{got.Open[0].Creator, got.Open[0].Status}, []any{"9", "proposed"}},
		"offer":       {got.Open[0].Adds, map[string]int{"11": 4}},
		"its picks":   {got.Open[0].DraftPicks[0].String(), "4,2027,1,3,4"},
		"number read": {[]int{len(got.Rosters), len(got.Users), len(got.Open)}, []int{3, 1, 1}},
	} {
		if !equalJSON(pair[0], pair[1]) {
			t.Errorf("%s: got %+v, want %+v", what, pair[0], pair[1])
		}
	}
	calls := fake.recorded()
	if len(calls) != 1 || !equalJSON(calls[0].variables, map[string]any{"league_id": "lg-1"}) {
		t.Fatalf("want one request for the league, got %+v", calls)
	}
	for _, part := range []string{`type_filters: ["trade"]`, `status_filters: ["proposed", "pending"]`, "co_owners"} {
		if !strings.Contains(calls[0].query, part) {
			t.Errorf("the query lacks %s: %s", part, calls[0].query)
		}
	}
}

func TestLeagueTradesFindsTheOwnRoster(t *testing.T) {
	for name, tc := range map[string]struct {
		rosters string
		want    int
		wantErr error
	}{
		"co-managed": {`[{"roster_id":1,"owner_id":"2"},{"roster_id":6,"owner_id":"3","co_owners":["100"]}]`, 6, nil},
		"owned before co-managed": {
			`[{"roster_id":2,"owner_id":"3","co_owners":["100"]},{"roster_id":5,"owner_id":"100"}]`, 5, nil,
		},
		"two co-managed": {
			`[{"roster_id":3,"owner_id":"2","co_owners":["100"]},{"roster_id":7,"owner_id":"9","co_owners":["100"]}]`,
			0, errRosterAmbiguous,
		},
		"none": {`[{"roster_id":3,"owner_id":"2"}]`, 0, errRosterNotOwned},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", ok(leagueTradesReply(map[string]string{"rosters": tc.rosters})))
			got, err := fake.client.LeagueTrades(t.Context(), "lg-1")
			if !errors.Is(err, tc.wantErr) || err == nil && got.MyRosterID != tc.want {
				t.Errorf("got %+v with error %v, want roster %d or %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// Read as empty, a missing list would give every pick back to its first team, or hide that
// an offer is open.
func TestLeagueTradesRefusesAnIncompleteReply(t *testing.T) {
	for _, field := range []string{"me", "league", "rosters", "users", "picks", "open"} {
		for _, value := range []string{"", "null", `"?"`} {
			fake := newGraphQLFake(t, "tok", ok(leagueTradesReply(map[string]string{field: value})))
			if got, err := fake.client.LeagueTrades(t.Context(), "lg-1"); !errors.Is(err, errGraphQLDecode) ||
				!strings.Contains(err.Error(), field) {
				t.Errorf("%s = %q: got %+v with error %v, want an error about it", field, value, got, err)
			}
		}
	}
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"me":null,"open":null},"errors":[{"code":"unauthorized","message":"Unauthorized"}]}`))
	if _, err := fake.client.LeagueTrades(t.Context(), "lg-1"); !errors.Is(err, ErrGraphQLUnauthorized) {
		t.Errorf("rejected token: got %v, want ErrGraphQLUnauthorized", err)
	}
}

// It can be in a trade of two other teams, and must not keep the user from their own offers.
func TestLeagueTradesKeepsAPickThatIsNotReadable(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(leagueTradesReply(map[string]string{"open": `[
		{"transaction_id":"5","type":"trade","draft_picks":["4,2027,1,3,4","4,2027,1,3,4,0",null,7,"3,2028,2,4,3"]},
		{"transaction_id":"6","type":"trade","draft_picks":null},{"transaction_id":"7","type":"trade","draft_picks":[]}]`})))
	got, err := fake.client.LeagueTrades(t.Context(), "lg-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Open) != 3 || got.Open[0].TxnID != "5" || got.Open[2].TxnID != "7" {
		t.Fatalf("got the trades %+v, want all three", got.Open)
	}
	picks := make([]string, len(got.Open[0].DraftPicks))
	for i, pick := range got.Open[0].DraftPicks {
		picks[i] = pick.String()
	}
	if want := []string{"4,2027,1,3,4", "3,2028,2,4,3"}; !slices.Equal(picks, want) {
		t.Errorf("got the picks %q, want %q", picks, want)
	}
	if want := []any{"4,2027,1,3,4,0", nil, 7}; !equalJSON(got.Open[0].UnknownPicks, want) {
		t.Errorf("got the unknown picks %s, want %v", got.Open[0].UnknownPicks, want)
	}
	for _, txn := range got.Open[1:] {
		if len(txn.DraftPicks)+len(txn.UnknownPicks) != 0 {
			t.Errorf("got the picks %v and %s in the trade %s without any", txn.DraftPicks, txn.UnknownPicks, txn.TxnID)
		}
	}
}

const tradeOpened = `{"data":{"transaction":{"transaction_id":"987","type":"trade","status":"proposed","leg":17}}}`

func TestProposeTradePayload(t *testing.T) {
	for name, tc := range map[string]struct {
		terms TradeTerms
		want  map[string]any
	}{
		"players and picks": {
			TradeTerms{
				Adds: map[string]int{"22": 3, "11": 4}, Drops: map[string]int{"22": 4, "11": 3},
				Picks: []TradeDraftPick{{Season: "2027", Round: 2, RosterID: 7, OwnerID: 4, PreviousOwnerID: 3}},
			},
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"11", "22"}, "v_adds": []any{4.0, 3.0},
				"k_drops": []any{"11", "22"}, "v_drops": []any{3.0, 4.0},
				"draft_picks": []any{"7,2027,2,4,3"}, "waiver_budget": []any{},
			},
		},
		// Like the app, which sends every list, also an empty one.
		"players only": {
			TradeTerms{Adds: map[string]int{"11": 4}, Drops: map[string]int{"11": 3}},
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"11"}, "v_adds": []any{4.0}, "k_drops": []any{"11"}, "v_drops": []any{3.0},
				"draft_picks": []any{}, "waiver_budget": []any{},
			},
		},
		"picks only": {
			TradeTerms{Picks: []TradeDraftPick{
				{Season: "2027", Round: 1, RosterID: 4, OwnerID: 3, PreviousOwnerID: 4},
				{Season: "2028", Round: 1, RosterID: 3, OwnerID: 4, PreviousOwnerID: 3},
			}},
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{}, "v_adds": []any{}, "k_drops": []any{}, "v_drops": []any{},
				"draft_picks": []any{"4,2027,1,3,4", "3,2028,1,4,3"}, "waiver_budget": []any{},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", ok(tradeOpened))
			txn, err := fake.client.ProposeTrade(t.Context(), "lg-1", &tc.terms)
			if err != nil || txn.TxnID != "987" || txn.Status != "proposed" || txn.Leg != 17 {
				t.Errorf("got %+v with error %v", txn, err)
			}
			calls := fake.recorded()
			if len(calls) != 1 || !strings.Contains(calls[0].query, "propose_trade(") {
				t.Fatalf("want one propose_trade, got %+v", calls)
			}
			if !equalJSON(calls[0].variables, tc.want) {
				t.Errorf("variables: got %v, want %v", calls[0].variables, tc.want)
			}
		})
	}
}

// The offer is open by then: the caller needs its id to withdraw it.
func TestProposeTradeKeepsTheIDOfAnUnreadableReply(t *testing.T) {
	for name, tc := range map[string]struct {
		reply, wantID string
		wantErr       error
	}{
		"pick in another form": {
			`{"data":{"transaction":{"adds":{"11":4},"draft_picks":["2027-1-3"],"transaction_id":"987","leg":17}}}`,
			"987", errTradePickDecode,
		},
		"with an error": {
			`{"data":{"transaction":{"transaction_id":"987","leg":17,"settings":null}},"errors":[{"message":"no settings"}]}`,
			"987", errGraphQLResponse,
		},
		"without an id":     {`{"data":{"transaction":"987"}}`, "", errGraphQLDecode},
		"refused":           {`{"data":{"transaction":null},"errors":[{"message":"no such player"}]}`, "", errGraphQLResponse},
		"not even an error": {`{"data":{"transaction":null}}`, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", ok(tc.reply))
			txn, err := fake.client.ProposeTrade(t.Context(), "lg-1", &TradeTerms{Adds: map[string]int{"11": 4}})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got error %v, want %v", err, tc.wantErr)
			}
			if string(txn.TxnID) != tc.wantID || (tc.wantID != "") != (txn.Leg == 17) {
				t.Errorf("got %+v, want the id %q and the week of the offer", txn, tc.wantID)
			}
		})
	}
}

func TestRejectTradePayload(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"transaction":{"transaction_id":"987","status":"rejected"}}}`))
	txn, err := fake.client.RejectTrade(t.Context(), "lg-1", 17, "987")
	if err != nil || txn.Status != "rejected" {
		t.Errorf("got %+v with error %v", txn, err)
	}
	calls := fake.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].query, "reject_trade(") {
		t.Fatalf("want one reject_trade, got %+v", calls)
	}
	if want := map[string]any{"league_id": "lg-1", "leg": 17.0, "transaction_id": "987"}; !equalJSON(calls[0].variables, want) {
		t.Errorf("variables: got %v, want %v", calls[0].variables, want)
	}
	// A part of the offer that is not readable would hide whether it is withdrawn.
	if strings.Contains(calls[0].query, "draft_picks") {
		t.Errorf("the request asks for more than the outcome: %s", calls[0].query)
	}
}

func TestRejectTradeKeepsTheStatusOfAReplyWithErrors(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(
		`{"data":{"transaction":{"transaction_id":"987","status":"rejected"}},"errors":[{"message":"no push"}]}`))
	txn, err := fake.client.RejectTrade(t.Context(), "lg-1", 17, "987")
	if txn.Status != "rejected" || !errors.Is(err, errGraphQLResponse) {
		t.Errorf("got %+v with error %v, want the status and the error", txn, err)
	}
}

// Until the offer is out, hanging up stops it. After that, somebody has to read the reply.
func TestProposeTradeCanOnlyBeStoppedBeforeItIsSent(t *testing.T) {
	terms := &TradeTerms{Adds: map[string]int{"11": 4}}
	ctx, hangUp := context.WithCancel(t.Context())
	fake := newGraphQLFake(t, "tok", func(string) (int, string) {
		hangUp()
		return http.StatusOK, `{"data":{"transaction":{"transaction_id":"987"}}}`
	})
	fake.client.SetRateLimiter(NewRateLimiter(1)) // the first offer is the only one of this minute
	start := time.Now()
	if txn, err := fake.client.ProposeTrade(ctx, "lg-1", terms); err != nil || txn.TxnID != "987" {
		t.Errorf("hanging up afterwards: got %+v with error %v, want the offer", txn, err)
	}
	if taken := fake.client.limiter.next.Sub(start); taken >= 2*time.Minute {
		t.Errorf("one offer took %v of the rate limit, so it waited again when nobody could stop it", taken)
	}

	waiting, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := fake.client.ProposeTrade(waiting, "lg-1", terms); !errors.Is(err, ErrGraphQLNotSent) {
		t.Errorf("hanging up while it waits: got %v, want ErrGraphQLNotSent", err)
	}
	fake.client.SetRateLimiter(nil)
	if _, err := fake.client.ProposeTrade(ctx, "lg-1", terms); !errors.Is(err, ErrGraphQLNotSent) {
		t.Errorf("hanging up before: got %v, want ErrGraphQLNotSent", err)
	}
	if n := len(fake.recorded()); n != 1 {
		t.Errorf("sent %d offers, want only the first", n)
	}
}

func TestRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		reply  string
		want   bool
	}{
		"an error":         {http.StatusOK, `{"data":{"transaction":null},"errors":[{"message":"no such player"}]}`, true},
		"no longer signed": {http.StatusOK, `{"data":null,"errors":[{"message":"Your token is invalid."}]}`, true},
		"no answer to it":  {http.StatusOK, `{"data":{"transaction":null}}`, false},
		"not readable":     {http.StatusOK, `<html>`, false},
		"gateway":          {http.StatusBadGateway, `bad gateway`, false},
	} {
		fake := newGraphQLFake(t, "tok", func(string) (int, string) { return tc.status, tc.reply })
		_, err := fake.client.ProposeTrade(t.Context(), "lg-1", &TradeTerms{Adds: map[string]int{"11": 4}})
		if got := Refused(err); got != tc.want {
			t.Errorf("%s: got %v for %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestTradesValidateFirst(t *testing.T) {
	terms := &TradeTerms{Adds: map[string]int{"11": 4}}
	read := func(league string) func(*GraphQLClient) error {
		return func(c *GraphQLClient) error { _, err := c.LeagueTrades(t.Context(), league); return err }
	}
	propose := func(league string, terms *TradeTerms) func(*GraphQLClient) error {
		return func(c *GraphQLClient) error { _, err := c.ProposeTrade(t.Context(), league, terms); return err }
	}
	reject := func(league string, leg int, id string) func(*GraphQLClient) error {
		return func(c *GraphQLClient) error { _, err := c.RejectTrade(t.Context(), league, leg, id); return err }
	}
	for name, tc := range map[string]struct {
		token   string
		call    func(*GraphQLClient) error
		wantErr error
	}{
		"read without league":    {"tok", read(""), errLeagueIDRequired},
		"read without token":     {"", read("1"), ErrGraphQLTokenMissing},
		"propose without league": {"tok", propose("", terms), errLeagueIDRequired},
		"propose without items":  {"tok", propose("1", &TradeTerms{}), errTradeEmpty},
		"propose without token":  {"", propose("1", terms), ErrGraphQLTokenMissing},
		"reject without league":  {"tok", reject("", 3, "9"), errLeagueIDRequired},
		"reject without week":    {"tok", reject("1", 0, "9"), errWeekRequired},
		"reject without id":      {"tok", reject("1", 3, ""), errTxnIDRequired},
		"reject without token":   {"", reject("1", 3, "9"), ErrGraphQLTokenMissing},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newGraphQLFake(t, tc.token, ok(`{}`))
			if err := tc.call(fake.client); !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
			if n := len(fake.recorded()); n != 0 {
				t.Errorf("want no request sent, got %d", n)
			}
		})
	}
}

// After a failure Sleeper may have carried out the mutation all the same.
func TestFailedTradesAreNotRetried(t *testing.T) {
	fake := newGraphQLFake(t, "tok", func(string) (int, string) { return http.StatusBadGateway, "bad gateway" })
	if _, err := fake.client.ProposeTrade(t.Context(), "1", &TradeTerms{Adds: map[string]int{"2": 4}}); !errors.Is(err, errGraphQLHTTP) {
		t.Errorf("propose: got %v, want an HTTP error", err)
	}
	if _, err := fake.client.RejectTrade(t.Context(), "1", 3, "987"); !errors.Is(err, errGraphQLHTTP) {
		t.Errorf("reject: got %v, want an HTTP error", err)
	}
	if n := len(fake.recorded()); n != 2 {
		t.Errorf("want one request per call, got %d", n)
	}
}

func leagueFrom(t *testing.T, raw string) *League {
	t.Helper()
	var league League
	if err := json.Unmarshal([]byte(raw), &league); err != nil {
		t.Fatal(err)
	}
	return &league
}

func TestTradesClosed(t *testing.T) {
	for name, tc := range map[string]struct{ league, want string }{ // want is a part of the reason, "" for open
		"in season":          {`{"status":"in_season","settings":{"type":2,"last_scored_leg":13,"trade_deadline":14}}`, ""},
		"at the deadline":    {`{"status":"in_season","settings":{"type":2,"last_scored_leg":14,"trade_deadline":14}}`, "week 14"},
		"after the deadline": {`{"status":"post_season","settings":{"type":2,"last_scored_leg":16,"trade_deadline":14}}`, "week 14"},
		"never a deadline":   {`{"status":"post_season","settings":{"type":2,"last_scored_leg":16,"trade_deadline":99}}`, ""},
		"deadline not set":   {`{"status":"in_season","settings":{"type":2,"last_scored_leg":3}}`, ""},
		"first week":         {`{"status":"in_season","settings":{"type":0,"trade_deadline":11}}`, ""},
		"disabled":           {`{"status":"in_season","settings":{"type":2,"disable_trades":1,"trade_deadline":99}}`, "disabled"},
		"disabled, before the draft": {
			`{"status":"pre_draft","settings":{"type":2,"disable_trades":1}}`, "disabled",
		},
		"dynasty before its draft":  {`{"status":"pre_draft","settings":{"type":2}}`, ""},
		"keeper during its draft":   {`{"status":"drafting","settings":{"type":1}}`, ""},
		"redraft before its draft":  {`{"status":"pre_draft","settings":{"type":0}}`, "after the draft"},
		"redraft that trades picks": {`{"status":"pre_draft","settings":{"type":0,"pick_trading":1}}`, ""},
		// Its teams go on, so the deadline of the last season no longer counts.
		"dynasty after its season": {`{"status":"complete","settings":{"type":2,"last_scored_leg":17,"trade_deadline":14}}`, ""},
		"keeper after its season":  {`{"status":"complete","settings":{"type":1,"trade_deadline":99}}`, ""},
		"redraft after its season": {`{"status":"complete","settings":{"type":0,"trade_deadline":99,"pick_trading":1}}`, "season"},
		"disabled, after the season": {
			`{"status":"complete","settings":{"type":2,"disable_trades":1}}`, "disabled",
		},
		"a status that nobody knows about": {`{"status":"paused","settings":{"type":2}}`, `"paused"`},
		"no status":                        {`{"settings":{"type":2}}`, `""`},
		"no settings":                      {`{"status":"in_season"}`, "settings"},
	} {
		got := leagueFrom(t, tc.league).TradesClosed()
		if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got the reason %q, want one with %q", name, got, tc.want)
		}
	}
}

func TestRookieDraft(t *testing.T) {
	for name, tc := range map[string]struct {
		league string
		season int
		want   bool
	}{
		"dynasty":                     {`{"season":"2026","status":"in_season","settings":{"type":2}}`, 2027, true},
		"dynasty before its draft":    {`{"season":"2026","status":"pre_draft","previous_league_id":"7","settings":{"type":2}}`, 2026, true},
		"startup":                     {`{"season":"2026","status":"pre_draft","settings":{"type":2}}`, 2026, false},
		"startup, first id":           {`{"season":"2026","status":"drafting","previous_league_id":"0","settings":{"type":2}}`, 2026, false},
		"startup, the year after":     {`{"season":"2026","status":"pre_draft","settings":{"type":2}}`, 2027, true},
		"keeper, which drafts anyone": {`{"season":"2026","status":"in_season","previous_league_id":"7","settings":{"type":1}}`, 2027, false},
		"redraft":                     {`{"season":"2026","status":"pre_draft","settings":{"type":0,"pick_trading":1}}`, 2026, false},
		"no settings":                 {`{"season":"2026","status":"in_season"}`, 2027, false},
	} {
		if got := leagueFrom(t, tc.league).RookieDraft(tc.season); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestTradablePicks(t *testing.T) {
	const spots = `"roster_positions":["QB","RB","WR","BN"]`
	for name, tc := range map[string]struct {
		league string
		want   PickWindow
	}{
		"dynasty after its draft": {
			`{"season":"2026","status":"post_season","settings":{"type":2,"pick_trading":1,"draft_rounds":5}}`,
			PickWindow{2027, 2029, 5},
		},
		"dynasty before its draft": {
			`{"season":"2026","status":"pre_draft","settings":{"type":2,"pick_trading":1,"draft_rounds":4}}`,
			PickWindow{2026, 2028, 4},
		},
		"dynasty without a number of rounds": {
			`{"season":"2026","status":"drafting","settings":{"type":2,"pick_trading":1}}`,
			PickWindow{2026, 2028, 3},
		},
		// Its draft fills the whole roster.
		"keeper": {
			`{"season":"2026","status":"in_season",` + spots + `,"settings":{"type":1,"pick_trading":1,"draft_rounds":3}}`,
			PickWindow{2027, 2029, 4},
		},
		"redraft before its draft": {
			`{"season":"2026","status":"pre_draft",` + spots + `,"settings":{"type":0,"pick_trading":1}}`,
			PickWindow{2026, 2026, 4},
		},
		"redraft after its draft": {
			`{"season":"2026","status":"in_season",` + spots + `,"settings":{"type":0,"pick_trading":1}}`,
			PickWindow{},
		},
		"no trading of picks": {
			`{"season":"2026","status":"in_season","settings":{"type":2,"pick_trading":0,"draft_rounds":4}}`,
			PickWindow{},
		},
		"no season":   {`{"status":"in_season","settings":{"type":2,"pick_trading":1}}`, PickWindow{}},
		"no settings": {`{"season":"2026","status":"in_season"}`, PickWindow{}},
	} {
		if got := leagueFrom(t, tc.league).TradablePicks(); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}
