package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectClient connects an SDK client to the protocol server of s, without HTTP.
func connectClient(t *testing.T, s *Server) *sdk.ClientSession {
	t.Helper()
	serverSide, clientSide := sdk.NewInMemoryTransports()
	serverSession, err := s.protocol.Connect(t.Context(), serverSide, nil)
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

// inputSchema returns the schema of a tool that a client got.
func inputSchema(t *testing.T, tool *sdk.Tool) *jsonschema.Schema {
	t.Helper()
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	schema := &jsonschema.Schema{}
	if err := json.Unmarshal(raw, schema); err != nil {
		t.Fatalf("schema of %s: %v", tool.Name, err)
	}
	return schema
}

// listedSchema returns the input schema of a tool as clients get it.
func listedSchema(t *testing.T, s *Server, name string) *jsonschema.Schema {
	t.Helper()
	tool := listTools(t, connectClient(t, s))[name]
	if tool == nil {
		t.Fatalf("the tool %s is not listed", name)
	}
	return inputSchema(t, tool)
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

func TestProtocolServerListsEveryTool(t *testing.T) {
	s := New(":0", nil, &Config{HasSleeperToken: true})
	got := listTools(t, connectClient(t, s))

	if len(got) == 0 || len(got) != s.toolCount {
		t.Errorf("%d tools are listed, want %d", len(got), s.toolCount)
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

// A mistake in a schema must not wait for the first client to show up. New registers
// every tool this way.
func TestRegisteringARefusedSchemaPanics(t *testing.T) {
	s := New(":0", nil, &Config{})
	defer func() {
		if reason := recover(); reason == nil {
			t.Error("a tool whose schema is no object was registered")
		}
	}()
	addTool(s, &sdk.Tool{Name: "bad", InputSchema: &jsonschema.Schema{Type: "string"}},
		func(context.Context, noArgs) (any, error) { return statusOK, nil })
}

// net/http does not see a panic of a tool, because the SDK runs tools in goroutines
// of its own: there it would end the daemon.
func TestToolPanicIsAnError(t *testing.T) {
	s := newTestServer(t)
	addTool(s, &sdk.Tool{Name: "panics"}, func(context.Context, noArgs) (any, error) { panic("boom") })
	session := connectClient(t, s)

	if text, isError := callTool(t, session, "panics", nil); !isError || text != "Error: internal error" {
		t.Errorf("got %q (isError=%v), want the error %q", text, isError, "Error: internal error")
	}
	if text, isError := callTool(t, session, "echo", map[string]any{"message": "hi"}); isError || text != `{"echo":"hi"}` {
		t.Errorf("the next call got %q (isError=%v)", text, isError)
	}
}

type panickyArg struct{}

func (*panickyArg) UnmarshalJSON([]byte) error { panic("boom") }

// The arguments are read in the same goroutine as the tool runs in.
func TestPanicBeforeToolIsAnError(t *testing.T) {
	type args struct {
		Value panickyArg `json:"value"`
	}
	s := New(":0", nil, &Config{})
	addTool(s, &sdk.Tool{Name: "unreached"}, func(context.Context, args) (any, error) { return statusOK, nil })
	text, isError := callTool(t, connectClient(t, s), "unreached", map[string]any{"value": map[string]any{}})
	if !isError || text != "Error: internal error" {
		t.Errorf("got %q (isError=%v), want the error %q", text, isError, "Error: internal error")
	}
}

// The SDK does not cancel a tool with its HTTP request.
func TestToolContextFollowsRequest(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	canceled := false
	waits := guarded("waits", func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		cancelRequest()
		select {
		case <-ctx.Done():
			canceled = true
		case <-time.After(time.Second):
		}
		return textResult(statusOK, false), nil
	})
	_, err := waits(context.WithValue(t.Context(), requestContextKey{}, requestCtx), &sdk.CallToolRequest{})
	if err != nil || !canceled {
		t.Errorf("canceled = %v (err %v), want the tool to stop with its request", canceled, err)
	}
}
