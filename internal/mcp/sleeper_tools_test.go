package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// sleeperGraphQLTools are the tools backed by the Sleeper GraphQL client.
var sleeperGraphQLTools = []string{
	"sleeper_my_leagues",
	"sleeper_league_transactions",
	"sleeper_player_stats",
	"sleeper_season_stats",
	"sleeper_weekly_stats",
	"sleeper_scores",
	"sleeper_create_transaction",
	"sleeper_submit_waiver_claim",
	"sleeper_cancel_waiver_claim",
	"sleeper_preview_trade",
	"sleeper_propose_trade",
	"sleeper_pending_trades",
	"sleeper_cancel_trade",
}

// registeredToolNames lists the names of a server's tools.
func registeredToolNames(t *testing.T, s *Server) []string {
	t.Helper()
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	result, _ := resp["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		tm, _ := tool.(map[string]any)
		name, _ := tm["name"].(string)
		names = append(names, name)
	}
	return names
}

// toolErrorText returns the error text of a failed tools/call result.
func toolErrorText(t *testing.T, resp map[string]any) string {
	t.Helper()
	if resp["error"] != nil {
		t.Fatalf("handler errors must be tool errors, got an RPC error: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result[isErrorKey] != true {
		t.Fatalf("isError must be set: %v", result)
	}
	content, _ := result[contentKey].([]any)
	first, _ := content[0].(map[string]any)
	text, _ := first[textType].(string)
	return text
}

func TestSleeperGraphQLToolsAreRegistered(t *testing.T) {
	names := registeredToolNames(t, newTestServer(t))
	for _, want := range sleeperGraphQLTools {
		if !slices.Contains(names, want) {
			t.Errorf("tool %q is not registered: %v", want, names)
		}
	}
}

// Sleeper's raw league object is mostly settings and scoring keys no answer
// quotes. The tool shows the format and hides the rest behind full=true.
func TestGetUserLeaguesSummarizesFormatUnlessFull(t *testing.T) {
	const raw = `[{"league_id":"77","name":"Dynasty","season":"2026","total_rosters":12,` +
		`"roster_positions":["QB","SUPER_FLEX"],` +
		`"settings":{"type":2,"num_teams":12,"daily_waivers_days":5461},` +
		`"scoring_settings":{"rec":1,"def_kr_td":6}}]`
	backends := newToolBackends(t, raw)
	text, failed := callToolOverHTTP(t, backends.server, "get_user_leagues", `{"user_id":"42","season":"2026"}`)
	if failed {
		t.Fatalf("get_user_leagues: %s", text)
	}
	var leagues []map[string]any
	if err := json.Unmarshal([]byte(text), &leagues); err != nil || len(leagues) != 1 {
		t.Fatalf("got %q (%v), want one league", text, err)
	}
	settings, _ := leagues[0]["settings"].(map[string]any)
	if settings["type"] != 2.0 {
		t.Errorf("format type lost: %v", settings)
	}
	if _, ok := settings["daily_waivers_days"]; ok {
		t.Errorf("summary kept the raw settings: %v", settings)
	}
	if scoring, _ := leagues[0]["scoring"].(map[string]any); scoring["rec"] != 1.0 {
		t.Errorf("scoring format lost: %v", leagues[0]["scoring"])
	}

	full, failed := callToolOverHTTP(t, backends.server, "get_user_leagues",
		`{"user_id":"42","season":"2026","full":true}`)
	if failed || !strings.Contains(full, "daily_waivers_days") {
		t.Errorf("full=true must return the raw league: %s", full)
	}
}

// A week of REST transactions is 100+ rows with failure notes; the tool caps,
// filters by type and drops the raw settings/metadata envelopes.
func TestGetLeagueTransactionsSummarizesFiltersAndDropsEnvelope(t *testing.T) {
	const raw = `[{"transaction_id":"t1","type":"trade","status":"complete","roster_ids":[1,2],` +
		`"adds":{"111":2},"draft_picks":[{"season":"2027","round":1,"roster_id":1,` +
		`"previous_owner_id":1,"owner_id":2}],"settings":{"waiver_bid":0},"metadata":{}},` +
		`{"transaction_id":"t2","type":"waiver","status":"failed","roster_ids":[2],"adds":{"222":2},` +
		`"settings":{"waiver_bid":55},"metadata":{"notes":"This player was claimed by another owner."}}]`
	backends := newToolBackends(t, raw)

	text, failed := callToolOverHTTP(t, backends.server, "get_league_transactions", `{"league_id":"77","week":1}`)
	if failed {
		t.Fatalf("get_league_transactions: %s", text)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(text), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("got %q (%v), want two transactions", text, err)
	}
	if _, ok := rows[0]["settings"]; ok {
		t.Errorf("summary kept the raw settings envelope: %v", rows[0])
	}
	if picks, _ := rows[0]["draft_picks"].([]any); len(picks) != 1 {
		t.Errorf("draft picks lost: %v", rows[0]["draft_picks"])
	}
	if rows[1]["waiver_bid"] != 55.0 || rows[1]["notes"] != "This player was claimed by another owner." {
		t.Errorf("failed waiver lost its bid/note: %v", rows[1])
	}

	filtered, failed := callToolOverHTTP(t, backends.server, "get_league_transactions",
		`{"league_id":"77","week":1,"type":"waiver"}`)
	if failed {
		t.Fatalf("type filter: %s", filtered)
	}
	rows = nil
	if err := json.Unmarshal([]byte(filtered), &rows); err != nil || len(rows) != 1 || rows[0]["transaction_id"] != "t2" {
		t.Errorf("type=waiver returned %q", filtered)
	}
}

// The default is a bare list, as in the other list tools, so the total of a cut
// week has to be asked for.
func TestGetLeagueTransactionsEnvelopeTellsTheTotal(t *testing.T) {
	backends := newToolBackends(t, `[{"transaction_id":"t1","type":"trade"},{"transaction_id":"t2","type":"waiver"}]`)
	text, failed := callToolOverHTTP(t, backends.server, "get_league_transactions",
		`{"league_id":"77","week":1,"limit":1,"envelope":true}`)
	if failed {
		t.Fatalf("get_league_transactions: %s", text)
	}
	var page map[string]any
	if err := json.Unmarshal([]byte(text), &page); err != nil || page["total"] != 2.0 || page["next_offset"] != 1.0 {
		t.Errorf("got %q, want a page of 1 out of 2", text)
	}
}

func TestGetLeagueTransactionsPages(t *testing.T) {
	week := make([]string, 12)
	for i := range week {
		week[i] = fmt.Sprintf(`{"transaction_id":"t%d","type":"waiver"}`, i)
	}
	backends := newToolBackends(t, "["+strings.Join(week, ",")+"]")
	for args, want := range map[string]struct {
		rows  int
		first string
	}{
		``:                         {10, "t0"},
		`,"limit":0,"offset":-1`:   {10, "t0"},
		`,"limit":3,"offset":2`:    {3, "t2"},
		`,"limit":"50"`:            {12, "t0"},
		`,"offset":11`:             {1, "t11"},
		`,"type":"","offset":null`: {10, "t0"},
	} {
		text, failed := callToolOverHTTP(t, backends.server, "get_league_transactions", `{"league_id":"77","week":1`+args+`}`)
		var rows []map[string]any
		if err := json.Unmarshal([]byte(text), &rows); failed || err != nil || len(rows) != want.rows {
			t.Errorf("%s: got %s (%v), want %d transactions", args, text, err, want.rows)
			continue
		}
		if rows[0]["transaction_id"] != want.first {
			t.Errorf("%s: begins with %v, want %s", args, rows[0], want.first)
		}
	}
}

func TestSleeperCreateTransactionIsGuarded(t *testing.T) {
	// No GraphQL client is wired: nothing can leave the process in this test.
	s := New(query.New(nil, nil, nil), &Config{HasSleeperToken: true})

	// confirm is a required argument, so an agent cannot leave it out.
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sleeper_create_transaction",
		"arguments":{"league_id":"1","adds":["12502"]}}}`)
	if text := toolErrorText(t, resp); text != "missing required argument(s): confirm" {
		t.Fatalf("without confirm: got %q", text)
	}

	// confirm=false is refused before any request is made.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sleeper_create_transaction",
		"arguments":{"league_id":"1","adds":["12502"],"confirm":false}}}`)
	if text := toolErrorText(t, resp); !strings.Contains(text, "confirm must be true") {
		t.Errorf("got %q", text)
	}

	// An empty move is refused the same way.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sleeper_create_transaction",
		"arguments":{"league_id":"1","confirm":true}}}`)
	if text := toolErrorText(t, resp); !strings.Contains(text, "at least one add") {
		t.Errorf("got %q", text)
	}

	// Unsupported transaction types are refused before any Sleeper call.
	for _, badType := range []string{"commissioner", "waiver", "trade"} {
		resp = postMCP(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sleeper_create_transaction",
			"arguments":{"league_id":"1","adds":["12502"],"type":"`+badType+`","confirm":true}}}`)
		if text := toolErrorText(t, resp); !strings.HasPrefix(text, "invalid argument(s): type must match ") {
			t.Errorf("type=%q: got %q", badType, text)
		}
	}

	// Caller-supplied roster_id cannot override the authenticated account's roster.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"sleeper_create_transaction",
		"arguments":{"league_id":"1","adds":["12502"],"roster_id":7,"confirm":true}}}`)
	if text := toolErrorText(t, resp); text != "invalid argument(s): roster_id is unknown" {
		t.Errorf("roster_id override: got %q", text)
	}
}

func TestToolAnnotationsAndCreateTransactionSchema(t *testing.T) {
	s := newTestServer(t)
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
	result, _ := resp["result"].(map[string]any)
	tools, _ := result["tools"].([]any)

	byName := make(map[string]map[string]any, len(tools))
	for _, raw := range tools {
		tm, _ := raw.(map[string]any)
		if name, ok := tm["name"].(string); ok {
			byName[name] = tm
		}
	}

	txnTool, ok := byName["sleeper_create_transaction"]
	if !ok {
		t.Fatal("sleeper_create_transaction not found in tools/list")
	}
	ann, _ := txnTool["annotations"].(map[string]any)
	if ann["destructiveHint"] != true || ann["readOnlyHint"] != false || ann["openWorldHint"] != true {
		t.Errorf("sleeper_create_transaction annotations wrong: %v", ann)
	}
	schema := listedSchema(t, s, "sleeper_create_transaction")
	if _, hasRosterID := schema.Properties["roster_id"]; hasRosterID {
		t.Error("the schema of sleeper_create_transaction must not offer roster_id")
	}
	if types := schema.Properties[paramType].Enum; !slices.Equal(types, []any{txnTypeFreeAgent}) {
		t.Errorf("sleeper_create_transaction type enum = %v, want [%q]", types, txnTypeFreeAgent)
	}

	// Tools without annotations omit the key.
	if _, hasAnn := byName["echo"]["annotations"]; hasAnn {
		t.Errorf("echo tool should omit annotations when unset: %v", byName["echo"])
	}
}

// A list that lost a player id must stop the whole move: carrying out the other
// half would drop a player for nothing, or add one without making room.
func TestSleeperCreateTransactionRefusesHalfMoves(t *testing.T) {
	// No GraphQL client is wired: nothing can leave the process in this test.
	s := New(query.New(nil, nil, nil), &Config{HasSleeperToken: true})
	for args, want := range map[string]string{
		`"adds":[null],"drops":["5022"]`:  "invalid argument(s): adds must match ",
		`"adds":"12502","drops":["5022"]`: "invalid argument(s): adds must match ",
		`"adds":"","drops":["5022"]`:      "invalid argument(s): adds must match ",
		`"adds":["12502"],"drops":[null]`: "invalid argument(s): drops must match ",
		`"adds":[""],"drops":["5022"]`:    `Error: adds and drops take Sleeper player ids, not names: ""`,
	} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"sleeper_create_transaction",
			"arguments":{"league_id":"1","confirm":true,`+args+`}}}`)
		if text := toolErrorText(t, resp); !strings.Contains(text, want) {
			t.Errorf("%s: got %q, want an error with %q", args, text, want)
		}
	}
}

func TestSleeperToolsReportMissingClient(t *testing.T) {
	s := New(query.New(nil, nil, nil), &Config{HasSleeperToken: true})
	for _, name := range []string{"sleeper_scores", "sleeper_my_leagues"} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		if text := toolErrorText(t, resp); !strings.Contains(text, "not configured") {
			t.Errorf("%s: got %q", name, text)
		}
	}
}

// newTransactionServer returns an MCP server whose GraphQL client talks to an
// in-process fake. The account owns roster 4. mutations returns the variables
// of every mutation sent so far.
func newTransactionServer(t *testing.T) (*Server, func() []map[string]any) {
	t.Helper()
	var (
		mu   sync.Mutex
		sent []map[string]any
	)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql request: %v", err)
		}
		reply := `{"data":{"transaction":{"transaction_id":"987","status":"complete"}}}`
		switch {
		case strings.Contains(req.Query, "me { user_id }"):
			reply = `{"data":{"me":{"user_id":"42"}}}`
		case strings.Contains(req.Query, "league_rosters"):
			reply = `{"data":{"rosters":[{"roster_id":4,"owner_id":"42"}]}}`
		default:
			mu.Lock()
			sent = append(sent, req.Variables)
			mu.Unlock()
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(fake.Close)
	svc := query.New(nil, nil, nil)
	svc.SetSleeperGraphQL(sleeper.NewGraphQL(fake.URL, "tok"))
	return New(svc, &Config{HasSleeperToken: true}), func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sent)
	}
}

func callTransaction(t *testing.T, s *Server, args string) map[string]any {
	t.Helper()
	return postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleeper_create_transaction","arguments":`+args+`}}`)
}

func TestSleeperCreateTransactionSendsAddsAndDrops(t *testing.T) {
	// Ids normally arrive as strings; an agent may also send plain numbers.
	for _, adds := range []string{`["12502"]`, `[12502]`} {
		s, mutations := newTransactionServer(t)
		resp := callTransaction(t, s, `{"league_id":"1","adds":`+adds+`,"drops":["5022"],"confirm":true}`)
		if result, _ := resp["result"].(map[string]any); result[isErrorKey] != nil {
			t.Fatalf("adds=%s: %v", adds, resp)
		}
		got := mutations()
		if len(got) != 1 {
			t.Fatalf("adds=%s: want one mutation, got %d", adds, len(got))
		}
		if k := got[0]["k_adds"]; !slices.Equal(k.([]any), []any{"12502"}) {
			t.Errorf("adds=%s: k_adds = %v", adds, k)
		}
		if k := got[0]["k_drops"]; !slices.Equal(k.([]any), []any{"5022"}) {
			t.Errorf("adds=%s: k_drops = %v", adds, k)
		}
	}
}

func TestSleeperCreateTransactionRefusesUnreadableArguments(t *testing.T) {
	// A list that cannot be read must stop the whole transaction. Sending the
	// rest would, for example, drop a player without picking up the other one.
	for _, args := range []string{
		`{"league_id":"1","adds":"12502","drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":"[\"12502\"]","drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":12502,"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":{"12502":4},"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":"","drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":["12502"],"drops":" ","confirm":true}`,
		`{"league_id":"1","adds":[""],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":["12502"],"drops":[" "],"confirm":true}`,
		`{"league_id":"1","adds":[0],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":[null],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":[12502.5],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":[-3],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":[1e300],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":[["12502"]],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":["12502"],"drops":"5022","confirm":true}`,
		// The other tools take names, but a move must not rest on one.
		`{"league_id":"1","adds":["Josh Allen"],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":["12502"],"drops":["Josh Allen"],"confirm":true}`,
		`{"league_id":"1","add":["12502"],"drops":["5022"],"confirm":true}`,
		`{"league_id":"1","add":"","drops":["5022"],"confirm":true}`,
		`{"league_id":"1","adds":["12502"],"roster_id":"","confirm":true}`,
		`{"league_id":"1","adds":["12502"],"rosterId":7,"confirm":true}`,
		`{"league_id":"1","adds":[` + strings.Repeat(`"1",`, maxTxnPlayers) + `"1"],"confirm":true}`,
		`{"league_id":"1","adds":["1"],"drops":[` + strings.Repeat(`"2",`, maxTxnPlayers) + `"2"],"confirm":true}`,
	} {
		s, mutations := newTransactionServer(t)
		resp := callTransaction(t, s, args)
		if got := mutations(); len(got) != 0 {
			t.Errorf("%.90s: sent %v", args, got)
			continue
		}
		// The check of the arguments refuses most of these, the tool itself the rest.
		toolErrorText(t, resp)
	}
}
