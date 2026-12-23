package mcp

import (
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/query"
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

func TestSleeperCreateTransactionIsGuarded(t *testing.T) {
	// No GraphQL client is wired: nothing can leave the process in this test.
	s := New(":0", query.New(nil, nil, nil))

	// confirm is a required argument, so an agent cannot leave it out.
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sleeper_create_transaction",
		"arguments":{"league_id":"1","adds":["12502"]}}}`)
	rpcErr, _ := resp["error"].(map[string]any)
	if code, _ := rpcErr["code"].(float64); code != -32602 {
		t.Fatalf("want invalid params without confirm, got %v", resp)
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
}

func TestSleeperToolsReportMissingClient(t *testing.T) {
	s := New(":0", query.New(nil, nil, nil))
	for _, name := range []string{"sleeper_scores", "sleeper_my_leagues"} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		if text := toolErrorText(t, resp); !strings.Contains(text, "not configured") {
			t.Errorf("%s: got %q", name, text)
		}
	}
}
