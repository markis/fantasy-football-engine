package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// stateChangingTools are the tools that change something. They must declare
// readOnlyHint false and all others true: clients may run a tool that declares
// true without asking, and mcpReadOnly keeps it available.
var stateChangingTools = []string{
	"sleeper_create_transaction", "sleeper_submit_waiver_claim", "sleeper_cancel_waiver_claim",
	"sleeper_propose_trade", "sleeper_cancel_trade",
}

func listedToolNames(t *testing.T, s *Server) []string {
	t.Helper()
	result, ok := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)
	if !ok {
		t.Fatal("tools/list has no result")
	}
	tools, ok := result["tools"].([]any)
	if !ok {
		t.Fatal("tools/list has no tools")
	}
	names := make([]string, 0, len(tools))
	for _, entry := range tools {
		tool, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("tool is %T, want an object", entry)
		}
		name, ok := tool["name"].(string)
		if !ok {
			t.Fatalf("tool without a name: %v", tool)
		}
		names = append(names, name)
	}
	return names
}

func TestReadOnly_HidesOnlyTheToolsThatChangeSomething(t *testing.T) {
	want := slices.DeleteFunc(listedToolNames(t, New(nil, &Config{HasSleeperToken: true})), func(name string) bool {
		return slices.Contains(stateChangingTools, name)
	})

	s := New(nil, &Config{HasSleeperToken: true, ReadOnly: true})

	if got := listedToolNames(t, s); !slices.Equal(got, want) {
		t.Errorf("listed tools = %v, want %v", got, want)
	}
}

// Without a token these tools can only fail, so a model must not get to choose them.
func TestTokenToolsNeedAToken(t *testing.T) {
	needToken := append([]string{
		"sleeper_league_transactions", "sleeper_my_leagues", "sleeper_preview_trade", "sleeper_pending_trades",
	}, stateChangingTools...)
	want := slices.DeleteFunc(listedToolNames(t, New(nil, &Config{HasSleeperToken: true})), func(name string) bool {
		return slices.Contains(needToken, name)
	})

	s := New(nil, &Config{})

	if got := listedToolNames(t, s); !slices.Equal(got, want) || !slices.Contains(got, "sleeper_weekly_stats") {
		t.Errorf("listed tools = %v, want %v", got, want)
	}
	for _, name := range needToken {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		if rpcErr, _ := resp["error"].(map[string]any); rpcErr["message"] != `unknown tool "`+name+`"` {
			t.Errorf("%s answered %v, want unknown tool", name, resp)
		}
	}
}

func TestReadOnly_RefusesCallsToHiddenTools(t *testing.T) {
	s := New(nil, &Config{HasSleeperToken: true, ReadOnly: true})
	called := false
	addTool(s, &sdk.Tool{Name: "effect", Annotations: &sdk.ToolAnnotations{}}, func(context.Context, noArgs) (any, error) {
		called = true
		return statusOK, nil
	})

	for _, name := range append([]string{"effect"}, stateChangingTools...) {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		rpcErr, ok := resp["error"].(map[string]any)
		if !ok {
			t.Errorf("%s: got %v, want an error", name, resp)
			continue
		}
		if msg, ok := rpcErr["message"].(string); !ok || !strings.Contains(msg, "unknown tool") {
			t.Errorf("%s: error %v, want unknown tool", name, rpcErr)
		}
	}
	if called {
		t.Error("a hidden tool ran")
	}
}

func TestRegisteredToolsDeclareReadOnlyHint(t *testing.T) {
	s := New(nil, &Config{HasSleeperToken: true})
	result, ok := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)
	if !ok {
		t.Fatal("tools/list has no result")
	}
	tools, ok := result["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatal("tools/list has no tools")
	}
	for _, entry := range tools {
		tool, _ := entry.(map[string]any)
		name, _ := tool["name"].(string)
		ann, _ := tool["annotations"].(map[string]any)
		want := !slices.Contains(stateChangingTools, name)
		if got, has := ann["readOnlyHint"].(bool); !has || got != want {
			t.Errorf("%s: readOnlyHint = %v (present=%v), want %v; a tool that changes something needs false and an entry in stateChangingTools",
				name, got, has, want)
		}
	}
}

func TestReadOnly_HidesToolsThatDoNotSayWhatTheyAre(t *testing.T) {
	s := New(nil, &Config{ReadOnly: true})
	addTool(s, &sdk.Tool{Name: "silent"}, func(context.Context, noArgs) (any, error) { return statusOK, nil })

	if slices.Contains(listedToolNames(t, s), "silent") {
		t.Error("a tool without a readOnlyHint is listed")
	}
}
