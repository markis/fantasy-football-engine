package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectClient connects an SDK client to the protocol server of s, without HTTP.
func connectClient(t *testing.T, s *Server) *sdk.ClientSession {
	t.Helper()
	serverSide, clientSide := sdk.NewInMemoryTransports()
	serverSession, err := s.protocolServer().Connect(t.Context(), serverSide, nil)
	if err != nil {
		t.Fatalf("connect server: %v", err)
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), clientSide, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		_ = serverSession.Wait()
	})
	return session
}

// listTools returns the tools that session gets to see, by name.
func listTools(t *testing.T, session *sdk.ClientSession) map[string]*sdk.Tool {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	tools := make(map[string]*sdk.Tool, len(list.Tools))
	for _, tool := range list.Tools {
		tools[tool.Name] = tool
	}
	return tools
}

// callTool calls a tool and returns the text of its result, and whether it is an error.
func callTool(t *testing.T, session *sdk.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("tools/call %s: got %d contents, want 1", name, len(result.Content))
	}
	content, ok := result.Content[0].(*sdk.TextContent)
	if !ok {
		t.Fatalf("tools/call %s: content is %T, want text", name, result.Content[0])
	}
	return content.Text, result.IsError
}

// The SDK panics on a schema that it does not accept, so this also proves that it
// accepts those of all tools.
func TestProtocolServerListsEveryTool(t *testing.T) {
	s := New(":0", nil)
	got := listTools(t, connectClient(t, s))

	if want := slices.Sorted(maps.Keys(s.tools)); !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Errorf("listed tools = %v, want %v", slices.Sorted(maps.Keys(got)), want)
	}
	create := got["sleeper_create_transaction"]
	if create == nil || create.Annotations == nil {
		t.Fatalf("sleeper_create_transaction has no annotations: %+v", create)
	}
	hints := create.Annotations
	if hints.ReadOnlyHint || hints.DestructiveHint == nil || !*hints.DestructiveHint ||
		hints.OpenWorldHint == nil || !*hints.OpenWorldHint {
		t.Errorf("sleeper_create_transaction is annotated %+v", hints)
	}
}

// Every client that connects makes the server cache its tools and version, so each
// change has to take effect by itself.
func TestProtocolServerFollowsChanges(t *testing.T) {
	s := New(":0", nil)
	connectClient(t, s)

	s.SetVersion("v9", "abc")
	if version := connectClient(t, s).InitializeResult().ServerInfo.Version; version != "v9+abc" {
		t.Errorf("version = %q, want v9+abc", version)
	}
	s.registerTool(Tool{
		Name:        "late",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Annotations: map[string]any{readOnlyHint: true},
	})
	if listTools(t, connectClient(t, s))["late"] == nil {
		t.Error("a tool that was registered later is not listed")
	}
	s.SetReadOnly()
	if listTools(t, connectClient(t, s))["sleeper_create_transaction"] != nil {
		t.Error("a tool that changes something is listed after SetReadOnly")
	}
	s.HideTokenTools()
	if listTools(t, connectClient(t, s))["sleeper_my_leagues"] != nil {
		t.Error("a tool that needs a token is listed after HideTokenTools")
	}
}

// net/http does not see a panic of a tool, because the SDK runs tools in goroutines
// of its own: there it would end the daemon.
func TestToolPanicIsAnError(t *testing.T) {
	s := newTestServer(t)
	s.registerTool(Tool{
		Name:        "panics",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler:     func(context.Context, map[string]any) (any, error) { panic("boom") },
	})
	session := connectClient(t, s)

	if text, isError := callTool(t, session, "panics", nil); !isError || text != "Error: internal error" {
		t.Errorf("got %q (isError=%v), want the error %q", text, isError, "Error: internal error")
	}
	if text, isError := callTool(t, session, "echo", map[string]any{"message": "hi"}); isError || text != `{"echo":"hi"}` {
		t.Errorf("the next call got %q (isError=%v)", text, isError)
	}
}

// The arguments are read in the same goroutine as the tool runs in.
func TestPanicBeforeToolIsAnError(t *testing.T) {
	tool := Tool{Name: "unreached", InputSchema: map[string]any{schemaType: schemaTypeObject}}
	result, err := tool.call(t.Context(), &sdk.CallToolRequest{}) // without params, reading the arguments panics
	if err != nil || result == nil || !result.IsError {
		t.Errorf("got %+v (err %v), want an error result", result, err)
	}
}

// The SDK does not cancel a tool with its HTTP request for clients of a protocol
// before 2026-07-28.
func TestToolContextFollowsRequest(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	canceled := false
	tool := Tool{
		Name:        "waits",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			cancelRequest()
			select {
			case <-ctx.Done():
				canceled = true
			case <-time.After(time.Second):
			}
			return statusOK, nil
		},
	}
	ctx := context.WithValue(t.Context(), requestContextKey{}, requestCtx)
	_, err := tool.call(ctx, &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Name: tool.Name, Arguments: json.RawMessage(`{}`)}})
	if err != nil || !canceled {
		t.Errorf("canceled = %v (err %v), want the tool to stop with its request", canceled, err)
	}
}
