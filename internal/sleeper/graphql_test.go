package sleeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// graphqlCall is one request received by the fake GraphQL server.
type graphqlCall struct {
	authorization string
	contentType   string
	query         string
	variables     map[string]any
}

// graphqlFake is an in-process GraphQL server that records its requests.
type graphqlFake struct {
	client *GraphQLClient
	mu     sync.Mutex
	calls  []graphqlCall
}

// newGraphQLFake starts a server answering each request from respond, which
// gets the request's query so one fake can serve a multi-request operation.
func newGraphQLFake(t *testing.T, token string, respond func(query string) (int, string)) *graphqlFake {
	t.Helper()
	fake := &graphqlFake{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		fake.mu.Lock()
		fake.calls = append(fake.calls, graphqlCall{
			authorization: r.Header.Get("Authorization"),
			contentType:   r.Header.Get("Content-Type"),
			query:         req.Query,
			variables:     req.Variables,
		})
		fake.mu.Unlock()
		status, body := respond(req.Query)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	fake.client = NewGraphQL(server.URL, token)
	return fake
}

// ok responds with a fixed 200 body.
func ok(body string) func(string) (int, string) {
	return func(string) (int, string) { return http.StatusOK, body }
}

func (f *graphqlFake) recorded() []graphqlCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]graphqlCall(nil), f.calls...)
}

const txnJSON = `{"transaction_id":"987","type":"free_agent","status":"complete","leg":16,
	"roster_ids":[4],"adds":{"12502":4},"drops":{"5022":4},"created":1798044839156}`

func TestGraphQLSendsRawTokenAndJSONBody(t *testing.T) {
	fake := newGraphQLFake(t, "session-token", ok(`{"data":{"me":{"user_id":"1"}}}`))
	var me struct {
		UserID string `json:"user_id"`
	}
	if err := fake.client.runObject(context.Background(), docMe, nil, "me", &me); err != nil {
		t.Fatalf("runObject: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("want 1 request, got %d", len(calls))
	}
	if calls[0].authorization != "session-token" {
		t.Errorf("Authorization: got %q, want the bare token", calls[0].authorization)
	}
	if calls[0].contentType != "application/json" {
		t.Errorf("Content-Type: got %q", calls[0].contentType)
	}
	if !strings.Contains(calls[0].query, "me { user_id }") {
		t.Errorf("query not sent: %q", calls[0].query)
	}
	if me.UserID != "1" {
		t.Errorf("UserID: got %q", me.UserID)
	}
}

func TestGraphQLOmitsHeaderWithoutToken(t *testing.T) {
	fake := newGraphQLFake(t, "", ok(`{"data":{"stats":[]}}`))
	if _, err := fake.client.SeasonStats(context.Background(), &StatQuery{Season: "2026"}); err != nil {
		t.Fatalf("SeasonStats: %v", err)
	}
	if calls := fake.recorded(); len(calls) != 1 || calls[0].authorization != "" {
		t.Errorf("want one request without Authorization, got %+v", calls)
	}
}

func TestGraphQLAccountQueriesNeedConfiguredToken(t *testing.T) {
	fake := newGraphQLFake(t, "", ok(`{}`))
	if _, err := fake.client.MyLeagues(context.Background()); !errors.Is(err, ErrGraphQLTokenMissing) {
		t.Errorf("MyLeagues: got %v, want ErrGraphQLTokenMissing", err)
	}
	_, err := fake.client.CreateLeagueTransaction(context.Background(), "1", "free_agent", map[string]int{"2": 4}, nil)
	if !errors.Is(err, ErrGraphQLTokenMissing) {
		t.Errorf("CreateLeagueTransaction: got %v, want ErrGraphQLTokenMissing", err)
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

func TestGraphQLUnauthorizedAndOtherErrors(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			"field error with code",
			`{"data":{"me":null},"errors":[{"message":"Unauthorized","code":"unauthorized","path":["me"]}]}`,
			ErrGraphQLUnauthorized,
		},
		{"rejected token without data", `{"errors":[{"message":"Your token is invalid."}]}`, ErrGraphQLUnauthorized},
		{"other error", `{"data":{"stats":null},"errors":[{"message":"boom"}]}`, errGraphQLResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", ok(tc.body))
			_, err := fake.client.LeagueTransactions(context.Background(), "1", TransactionOptions{Limit: 5})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestGraphQLHTTPError(t *testing.T) {
	fake := newGraphQLFake(t, "", func(string) (int, string) {
		return http.StatusBadGateway, "<html>bad gateway</html>"
	})
	_, err := fake.client.Scores(context.Background(), "nfl", "2026", "regular", 0, "")
	if !errors.Is(err, errGraphQLHTTP) || !strings.Contains(err.Error(), "bad gateway") {
		t.Errorf("got %v, want an HTTP error carrying the body", err)
	}
}

// Sleeper lists the totals of each NFL, NBA and college team as a player with the
// position TEAM, and no player has as many points.
func TestStatRankingsLeaveOutTeamTotals(t *testing.T) {
	body := `{"data":{"stats":[{"player_id":"TEAM_CHI"},{"player_id":"TEAM_NO"},{"player_id":"4984"},{"player_id":"CHI"},
		{"player_id":"9221"}]}}`
	for _, tt := range []struct {
		positions, want []string
	}{
		{nil, []string{"4984", "CHI"}}, // CHI is the defense, which a fantasy team can start
		{[]string{"QB", "DEF"}, []string{"4984", "CHI"}},
		{[]string{"TEAM"}, []string{"TEAM_CHI", "TEAM_NO"}},
	} {
		fake := newGraphQLFake(t, "", ok(body))
		query := StatQuery{Season: "2026", Week: 1, Positions: tt.positions, Limit: 2}
		for name, rank := range map[string]func(context.Context, *StatQuery) ([]PlayerStat, error){
			"season": fake.client.SeasonStats, "weekly": fake.client.WeeklyStats,
		} {
			rows, err := rank(t.Context(), &query)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(rows))
			for i := range rows {
				got[i] = rows[i].PlayerID
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("%s stats of %v = %v, want %v", name, tt.positions, got, tt.want)
			}
		}
	}
}

func TestSeasonStatsDecodesRows(t *testing.T) {
	body := `{"data":{"stats":[{"player_id":"CAR","team":"CAR","game_id":"season","category":"stat",
		"stats":{"pts_ppr":201.0,"gp":14.0},"player":{"first_name":"Carolina","position":"DEF"}}]}}`
	fake := newGraphQLFake(t, "", ok(body))
	rows, err := fake.client.SeasonStats(context.Background(), &StatQuery{Season: "2026", Limit: 10})
	if err != nil {
		t.Fatalf("SeasonStats: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	row := rows[0]
	if row.PlayerID != "CAR" || row.Team == nil || *row.Team != "CAR" {
		t.Errorf("row identity: %+v", row)
	}
	if row.Stats["pts_ppr"] != 201.0 || row.Stats["gp"] != 14.0 {
		t.Errorf("stats: got %v", row.Stats)
	}
	if row.Player["first_name"] != "Carolina" || row.Player["position"] != "DEF" {
		t.Errorf("player: got %v", row.Player)
	}
	call := fake.recorded()[0]
	vars := call.variables
	if vars["order_by"] != "pts_ppr" || vars["season_type"] != "regular" || vars["category"] != "stat" {
		t.Errorf("variables: got %v", vars)
	}
	for _, arg := range []string{"order_by: $order_by", "season_type: $season_type", "positions: $positions"} {
		if !strings.Contains(call.query, arg) {
			t.Errorf("query lacks %q: %s", arg, call.query)
		}
	}
}

func TestWeeklyStatsNeedsWeek(t *testing.T) {
	fake := newGraphQLFake(t, "", ok(`{"data":{"stats":[]}}`))
	if _, err := fake.client.WeeklyStats(context.Background(), &StatQuery{Season: "2026"}); !errors.Is(err, errWeekRequired) {
		t.Errorf("got %v, want errWeekRequired", err)
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request, got %d", n)
	}
}

func TestCreateLeagueTransactionPayload(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"transaction":`+txnJSON+`}}`))
	txn, err := fake.client.CreateLeagueTransaction(context.Background(),
		"lg-1", "free_agent", map[string]int{"12502": 4, "9": 3}, map[string]int{"5022": 4})
	if err != nil {
		t.Fatalf("CreateLeagueTransaction: %v", err)
	}
	if txn.TxnID != "987" || txn.Status != "complete" || txn.Leg != 16 || txn.RosterIDs[0] != 4 {
		t.Errorf("transaction decoded as %+v", txn)
	}
	if txn.Created == nil || time.Time(*txn.Created).UnixMilli() != 1798044839156 {
		t.Errorf("created: got %v", txn.Created)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("want 1 request, got %d", len(calls))
	}
	if !strings.HasPrefix(calls[0].query, "mutation CreateLeagueTransaction") {
		t.Errorf("query: %q", calls[0].query)
	}
	// json numbers arrive as float64; keys are sorted so the payload is stable.
	want := map[string]any{
		"league_id": "lg-1", "type": "free_agent",
		"k_adds": []any{"12502", "9"}, "v_adds": []any{4.0, 3.0},
		"k_drops": []any{"5022"}, "v_drops": []any{4.0},
	}
	for key, wantVal := range want {
		if got := calls[0].variables[key]; !equalJSON(got, wantVal) {
			t.Errorf("variables[%s]: got %#v, want %#v", key, got, wantVal)
		}
	}
}

func TestCreateLeagueTransactionValidation(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"transaction":`+txnJSON+`}}`))
	cases := []struct {
		name    string
		league  string
		txnType string
		adds    map[string]int
		drops   map[string]int
		wantErr error
	}{
		{"no league", "", "free_agent", map[string]int{"1": 4}, nil, errLeagueIDRequired},
		{"no type", "1", "", map[string]int{"1": 4}, nil, errTxnTypeRequired},
		{"no players", "1", "free_agent", nil, nil, errTxnEmpty},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fake.client.CreateLeagueTransaction(context.Background(), tc.league, tc.txnType, tc.adds, tc.drops)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

func TestMyRosterIDFindsOwnedRoster(t *testing.T) {
	fake := newGraphQLFake(t, "tok", func(query string) (int, string) {
		if strings.Contains(query, "me { user_id }") {
			return http.StatusOK, `{"data":{"me":{"user_id":"100"}}}`
		}
		return http.StatusOK, `{"data":{"rosters":[{"roster_id":1,"owner_id":"2"},{"roster_id":4,"owner_id":"100"}]}}`
	})
	rosterID, err := fake.client.MyRosterID(context.Background(), "1")
	if err != nil {
		t.Fatalf("MyRosterID: %v", err)
	}
	if rosterID != 4 {
		t.Errorf("roster id: got %d, want 4", rosterID)
	}
	if len(fake.recorded()) != 2 {
		t.Errorf("want a me lookup and a rosters request, got %d requests", len(fake.recorded()))
	}
	if q := fake.recorded()[1].query; !strings.Contains(q, "co_owners") {
		t.Errorf("rosters query lacks co_owners: %q", q)
	}
}

func TestMyRosterIDFindsCoOwnedAndPrefersPrimary(t *testing.T) {
	for name, tc := range map[string]struct {
		rosters string
		want    int
	}{
		"co-owned": {
			`[{"roster_id":1,"owner_id":"2"},{"roster_id":6,"owner_id":"3","co_owners":["9","100"]}]`,
			6,
		},
		"primary preferred over co-owned": {
			`[{"roster_id":2,"owner_id":"3","co_owners":["100"]},{"roster_id":5,"owner_id":"100"}]`,
			5,
		},
		"primary before co-owned": {
			`[{"roster_id":5,"owner_id":"100"},{"roster_id":7,"owner_id":"3","co_owners":["100"]}]`,
			5,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", func(query string) (int, string) {
				if strings.Contains(query, "me { user_id }") {
					return http.StatusOK, `{"data":{"me":{"user_id":"100"}}}`
				}
				return http.StatusOK, `{"data":{"rosters":` + tc.rosters + `}}`
			})
			got, err := fake.client.MyRosterID(context.Background(), "1")
			if err != nil || got != tc.want {
				t.Errorf("MyRosterID = %d, %v, want %d", got, err, tc.want)
			}
		})
	}
}

func TestMyRosterIDRefusesToChooseAmongCoManaged(t *testing.T) {
	fake := newGraphQLFake(t, "tok", func(query string) (int, string) {
		if strings.Contains(query, "me { user_id }") {
			return http.StatusOK, `{"data":{"me":{"user_id":"100"}}}`
		}
		return http.StatusOK, `{"data":{"rosters":[{"roster_id":3,"owner_id":"2","co_owners":["100"]},` +
			`{"roster_id":7,"owner_id":"9","co_owners":["100"]}]}}`
	})
	if got, err := fake.client.MyRosterID(context.Background(), "1"); !errors.Is(err, errRosterAmbiguous) {
		t.Errorf("MyRosterID = %d, %v, want errRosterAmbiguous", got, err)
	}
}

func TestMyRosterIDNotAMember(t *testing.T) {
	fake := newGraphQLFake(t, "tok", func(string) (int, string) {
		return http.StatusOK, `{"data":{"rosters":[{"roster_id":4,"owner_id":"2"}]}}`
	})
	if _, err := fake.client.MyRosterID(context.Background(), "1"); !errors.Is(err, errRosterNotOwned) {
		t.Errorf("got %v, want errRosterNotOwned", err)
	}
}

func TestLeagueTransactionsOmitsUnsetFilters(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"transactions":[`+txnJSON+`]}}`))
	txns, err := fake.client.LeagueTransactions(context.Background(), "1", TransactionOptions{Week: 16, Limit: 5})
	if err != nil {
		t.Fatalf("LeagueTransactions: %v", err)
	}
	if len(txns) != 1 || txns[0].Adds["12502"] != 4.0 {
		t.Errorf("transactions: %+v", txns)
	}
	vars := fake.recorded()[0].variables
	if vars["leg"] != 16.0 || vars["limit"] != 5.0 {
		t.Errorf("variables: got %v", vars)
	}
	for _, unset := range []string{"status", "type", "roster_id"} {
		if _, ok := vars[unset]; ok {
			t.Errorf("variables carry unset filter %q: %v", unset, vars)
		}
	}
}

func TestDecodeDataFieldStreamsFirstRows(t *testing.T) {
	const rows = `[{"player_id":"a"},{"player_id":"b"},null,{"player_id":"c"}]`
	cases := []struct {
		name     string
		body     string
		max      int
		want     []string
		wantErrs int
	}{
		{
			"rows after the limit are skipped, errors still read",
			`{"data":{"stats":` + rows + `},"errors":[{"message":"late"}]}`, 2,
			[]string{"a", "b"},
			1,
		},
		{"no limit keeps every row and drops nulls", `{"data":{"stats":` + rows + `}}`, 0, []string{"a", "b", "c"}, 0},
		{"errors before data", `{"errors":[{"message":"x"}],"data":{"stats":` + rows + `}}`, 2, []string{"a", "b"}, 1},
		{"unknown keys are skipped", `{"extensions":{},"data":{"other":[1,2],"stats":` + rows + `}}`, 1, []string{"a"}, 0},
		{"null data", `{"data":null,"errors":[{"message":"x"}]}`, 2, nil, 1},
		{"null field", `{"data":{"stats":null}}`, 2, nil, 0},
		{"missing field", `{"data":{"leagues":[]}}`, 2, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			gerrs, err := decodeDataField(strings.NewReader(tc.body), "stats", tc.max, func(raw json.RawMessage) (bool, error) {
				var row struct {
					PlayerID string `json:"player_id"`
				}
				if err := json.Unmarshal(raw, &row); err != nil {
					return false, err
				}
				got = append(got, row.PlayerID)
				return true, nil
			})
			if err != nil {
				t.Fatalf("decodeDataField: %v", err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("rows: got %v, want %v", got, tc.want)
			}
			if len(gerrs) != tc.wantErrs {
				t.Errorf("errors: got %v, want %d", gerrs, tc.wantErrs)
			}
		})
	}
}

func TestDecodeDataFieldRejectsMalformedResponses(t *testing.T) {
	for _, body := range []string{`[]`, `{"data":[1]}`, `{"data":{"stats":7}}`, `{"data":{"stats":[{"a":1}`, `not json`} {
		_, err := decodeDataField(strings.NewReader(body), "stats", 1, func(json.RawMessage) (bool, error) { return true, nil })
		if !errors.Is(err, errGraphQLDecode) {
			t.Errorf("%s: got %v, want errGraphQLDecode", body, err)
		}
	}
}

func TestRunObjectLeavesTargetOnNullField(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"me":null}}`))
	me := struct {
		UserID string `json:"user_id"`
	}{"untouched"}
	if err := fake.client.runObject(context.Background(), docMe, nil, "me", &me); err != nil {
		t.Fatalf("runObject: %v", err)
	}
	if me.UserID != "untouched" {
		t.Errorf("target changed: %+v", me)
	}
}

// TestDocumentsMatchVariableNames guards the contract between each document
// and the variables struct sent with it. A GraphQL server resolves a variable
// by the name declared in the document, so a value sent under another key is
// silently dropped, or rejected when the variable is required. A fake server
// cannot catch that, so the documents are checked directly.
func TestDocumentsMatchVariableNames(t *testing.T) {
	one, text := 1, "x"
	seasonVars := statListVars{
		Category: text, OrderBy: text, Season: text, SeasonType: text, Sport: text,
		Positions: []string{"RB"},
	}
	for _, doc := range []string{docMyLeagues, docMe} {
		if names := variableNames(doc); len(names) != 0 {
			t.Errorf("document takes no variables but declares %v: %s", names, doc)
		}
	}
	cases := []struct {
		name string
		doc  string
		vars any
	}{
		{"league_transactions", docLeagueTransactions, transactionListVars{
			LeagueID: text, Leg: &one, Status: &text, Type: &text, RosterID: &one, Limit: &one,
		}},
		{"season_stats", docSeasonStats, seasonVars},
		{"weekly_stats", docWeeklyStats, weeklyStatListVars{statListVars: seasonVars, Week: one}},
		{"player_stats", docPlayerStats, playerStatsVars{
			Category: text, Season: text, SeasonType: text, Sport: text, PlayerID: text, Week: &one,
		}},
		{"scores", docScores, scoreListVars{
			Season: text, SeasonType: text, Sport: text, Week: &one, GameID: &text,
		}},
		{"sport_info", docSportInfo, sportVars{Sport: text}},
		{"roster_owners", docRosterOwners, leagueVars{LeagueID: text}},
		{"create_transaction", docCreateTransaction, createTransactionVars{
			LeagueID: text, Type: text, KAdds: []string{text}, VAdds: []int{one},
			KDrops: []string{text}, VDrops: []int{one},
		}},
		{"league", docLeague, leagueVars{LeagueID: text}},
		{"submit_waiver_claim", docSubmitWaiverClaim, submitWaiverClaimVars{
			LeagueID: text, KAdds: []string{text}, VAdds: []int{one}, KDrops: []string{text}, VDrops: []int{one},
			KSettings: []string{text}, VSettings: []int{one},
		}},
		{"cancel_waiver_claim", docCancelWaiverClaim, endTransactionVars{LeagueID: text, Leg: one, TransactionID: text}},
		{"league_trades", docLeagueTrades, leagueVars{LeagueID: text}},
		{"propose_trade", docProposeTrade, proposeTradeVars{LeagueID: text}},
		{"reject_trade", docRejectTrade, endTransactionVars{LeagueID: text, Leg: one, TransactionID: text}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.vars)
			if err != nil {
				t.Fatalf("marshal variables: %v", err)
			}
			var sent map[string]json.RawMessage
			if err := json.Unmarshal(raw, &sent); err != nil {
				t.Fatalf("unmarshal variables: %v", err)
			}
			declared := variableNames(tc.doc)
			for name := range sent {
				if !slices.Contains(declared, name) {
					t.Errorf("sends variable %q, which the document does not declare (declared: %v)", name, declared)
				}
			}
			for _, name := range declared {
				if _, ok := sent[name]; !ok {
					t.Errorf("document declares %q, which is never sent (sent: %d keys)", name, len(sent))
				}
			}
		})
	}
}

// variableDeclaration matches one "$name: Type" in a document's header.
var variableDeclaration = regexp.MustCompile(`\$(\w+):`)

// variableNames returns the variables a document declares, in order.
func variableNames(doc string) []string {
	names := make([]string, 0, strings.Count(doc, "$"))
	for _, match := range variableDeclaration.FindAllStringSubmatch(doc, -1) {
		names = append(names, match[1])
	}
	return names
}

func TestKeyedValuesIsSorted(t *testing.T) {
	keys, values := keyedValues(map[string]int{"b": 2, "a": 1, "c": 3})
	if strings.Join(keys, "") != "abc" || values[0] != 1 || values[1] != 2 || values[2] != 3 {
		t.Errorf("got %v %v", keys, values)
	}
}

// equalJSON compares two decoded JSON values.
func equalJSON(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	return err == nil && bytes.Equal(ab, bb)
}
