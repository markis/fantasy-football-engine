package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"ff-engine/internal/models"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

const (
	previewTrade  = "sleeper_preview_trade"
	proposeTrade  = "sleeper_propose_trade"
	pendingTrades = "sleeper_pending_trades"
	cancelTrade   = "sleeper_cancel_trade"
)

// An offer that is not what the caller meant must not be sent.
func TestTradeToolsAreGuarded(t *testing.T) {
	// No GraphQL client is wired: nothing can leave the process in this test.
	s := New(query.New(nil, nil, nil), &Config{HasSleeperToken: true})
	const offer = `"league_id":"1","partner":"alice"`
	for _, tc := range []struct{ tool, args, want string }{
		{previewTrade, `{` + offer + `,"give":["11"]}`, "missing required argument(s): get"},
		{previewTrade, `{"league_id":"1","partner":" ","give":["11"],"get":["21"]}`, "missing required argument(s): partner"},
		{previewTrade, `{` + offer + `,"give":"Josh Allen","get":["21"]}`, "invalid argument(s): give must match "},
		{previewTrade, `{` + offer + `,"give":["11"],"get":[]}`, "invalid argument(s): get must match "},
		{previewTrade, `{` + offer + `,"give":["11"," "],"get":["21"]}`, "blank"},
		{previewTrade, `{` + offer + `,"give":["11"],"get":["21"],"faab":5}`, "invalid argument(s): faab is unknown"},
		{proposeTrade, `{` + offer + `,"give":["11"],"get":["21"]}`, "missing required argument(s): preview_code"},
		{proposeTrade, `{` + offer + `,"give":["11"],"get":["21"],"preview_code":""}`, "missing required argument(s): preview_code"},
		{proposeTrade, `{` + offer + `,"give":["11"],"preview_code":"0123456789"}`, "missing required argument(s): get"},
		// A yes is no substitute for the preview.
		{proposeTrade, `{` + offer + `,"give":["11"],"get":["21"],"confirm":true}`, "invalid argument(s): confirm is unknown"},
		{proposeTrade, `{` + offer + `,"give":["11",""],"get":["21"],"preview_code":"0123456789"}`, "blank"},
		{pendingTrades, `{}`, "missing required argument(s): league_id"},
		{cancelTrade, `{"league_id":"1","transaction_id":"9"}`, "missing required argument(s): confirm"},
		{cancelTrade, `{"league_id":"1","confirm":true}`, "missing required argument(s): transaction_id"},
		{cancelTrade, `{"league_id":"1","transaction_id":"9","confirm":false}`, "confirm must be true"},
	} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tc.tool+`","arguments":`+tc.args+`}}`)
		if text := toolErrorText(t, resp); !strings.Contains(text, tc.want) {
			t.Errorf("%s %s: got %q, want an error with %q", tc.tool, tc.args, text, tc.want)
		}
	}
}

// offerKeeper is a fake Sleeper with a league of two teams, that keeps the offer it gets.
type offerKeeper struct {
	mu    sync.Mutex
	offer string   // as Sleeper lists it, "" without one
	sent  []string // the requests that change something
}

func (k *offerKeeper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var request struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	transaction := `{"transaction_id":"T9","status":"rejected"}`
	switch {
	case strings.Contains(request.Query, "propose_trade("):
		k.sent = append(k.sent, "propose "+string(request.Variables))
		k.offer = `{"transaction_id":"T9","type":"trade","status":"proposed","creator":"7","leg":5,"roster_ids":[4,3],
			"adds":null,"drops":null,"draft_picks":["4,2027,1,3,4","3,2028,1,4,3"],"waiver_budget":[]}`
		transaction = k.offer
	case strings.Contains(request.Query, "reject_trade("):
		k.sent = append(k.sent, "reject "+string(request.Variables))
		k.offer = ""
	default:
		_, _ = io.WriteString(w, `{"data":{"me":{"user_id":"7"},"picks":[],"open":[`+k.offer+`],
			"league":{"league_id":"L1","name":"Test Dynasty","sport":"nfl","season":"2026","status":"in_season",
				"settings":{"type":2,"pick_trading":1}},
			"rosters":[{"roster_id":3,"owner_id":"6","players":[]},{"roster_id":4,"owner_id":"7","players":[]}],
			"users":[{"user_id":"6","display_name":"alice"},{"user_id":"7","display_name":"me"}]}}`)
		return
	}
	_, _ = io.WriteString(w, `{"data":{"transaction":`+transaction+`}}`)
}

func TestTradeToolsFromPreviewToWithdrawal(t *testing.T) {
	keeper := &offerKeeper{}
	api := httptest.NewServer(keeper)
	t.Cleanup(api.Close)
	service := query.New(newDispatchBackends(t).pool, nil, nil) // a database without any values
	service.SetSleeperGraphQL(sleeper.NewGraphQL(api.URL, "token"))
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {NumQbs: 1}})
	s := New(service, &Config{HasSleeperToken: true})
	call := func(tool, args string, wantFailed bool, want string) string {
		t.Helper()
		text, failed := callToolOverHTTP(t, s, tool, args)
		if failed != wantFailed || !strings.Contains(text, want) {
			t.Fatalf("%s %s: got %s (failed: %v), want %q in it (failed: %v)", tool, args, text, failed, want, wantFailed)
		}
		return text
	}

	const offer = `"league_id":"L1","partner":3,"give":["2027 1st"],"get":["2028 1st (alice)"]`
	seen := map[string]any{}
	if err := json.Unmarshal([]byte(call(previewTrade, `{`+offer+`}`, false, `"name":"2027 1st (me)"`)), &seen); err != nil {
		t.Fatal(err)
	}
	code, _ := seen["preview_code"].(string)
	if seen["partner"] != "alice" || code == "" || seen["needs_allow_overpay"] == nil {
		t.Fatalf("got the preview %v", seen)
	}
	call(proposeTrade, `{`+offer+`,"allow_overpay":true,"preview_code":"0000000000"}`, true, "not the offer that the preview")
	call(proposeTrade, `{`+offer+`,"preview_code":"`+code+`"}`, true, "allow_overpay")
	if len(keeper.sent) != 0 {
		t.Fatalf("sent %q before the offer was right", keeper.sent)
	}
	call(proposeTrade, `{`+offer+`,"allow_overpay":true,"preview_code":"`+code+`"}`, false, `"transaction_id":"T9"`)
	call(pendingTrades, `{"league_id":"L1"}`, false, `"can_cancel":true`)
	call(cancelTrade, `{"league_id":"L1","transaction_id":"T9","confirm":true}`, false, `"status":"withdrawn"`)
	if text := call(pendingTrades, `{"league_id":"L1"}`, false, ""); text != "[]" {
		t.Errorf("got the open trades %s after the withdrawal", text)
	}
	want := []string{
		`propose {"league_id":"L1","k_adds":[],"v_adds":[],"k_drops":[],"v_drops":[],` +
			`"draft_picks":["4,2027,1,3,4","3,2028,1,4,3"],"waiver_budget":[]}`,
		`reject {"league_id":"L1","leg":5,"transaction_id":"T9"}`,
	}
	if !slices.Equal(keeper.sent, want) {
		t.Errorf("sent %q, want %q", keeper.sent, want)
	}
}

// The engine cannot see whether somebody is there. Only the model can, so it has to be told.
func TestTradeToolsSayWhenToSend(t *testing.T) {
	tools := listTools(t, connectClient(t, New(nil, &Config{HasSleeperToken: true})))
	for name, parts := range map[string][]string{
		previewTrade:  {"evaluate_trade", "there is no value_delta", "season that is over", "draft that is under way", "Show the user"},
		proposeTrade:  {"cannot be undone", "agreed", "scheduled", "do not send the offer again", pendingTrades, "Sleeper app"},
		pendingTrades: {cancelTrade, "Sleeper app"},
		cancelTrade:   {"confirm=true", "decline"},
	} {
		for _, part := range parts {
			if tool := tools[name]; tool == nil || !strings.Contains(tool.Description, part) {
				t.Errorf("%s: the description lacks %q", name, part)
			}
		}
	}
}
