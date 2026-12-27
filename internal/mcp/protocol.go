package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// requestContextKey is the context key for the context of the HTTP request that a
// tool call came with.
type requestContextKey struct{}

// newProtocolServer returns the SDK server that speaks MCP, without any tools.
func newProtocolServer(version string) *sdk.Server {
	return sdk.NewServer(
		&sdk.Implementation{Name: serverName, Version: version},
		// Without capabilities of our own, the SDK would offer logging and
		// notifications about changed tools. Anybody could then hold streams open that
		// wait for such a change.
		&sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}},
	)
}

// sdkAnnotations returns the annotations as the SDK wants them, or nil without any.
func (t *Tool) sdkAnnotations() *sdk.ToolAnnotations {
	if len(t.Annotations) == 0 {
		return nil
	}
	annotations := &sdk.ToolAnnotations{}
	raw, err := json.Marshal(t.Annotations)
	if err == nil {
		err = json.Unmarshal(raw, annotations)
	}
	if err != nil {
		slog.Error("ignoring the annotations of an MCP tool", "tool", t.Name, "err", err)
		return nil
	}
	return annotations
}

// call answers a tools/call request, and turns a panic into an error result. The SDK
// calls tools in goroutines of its own, where a panic would end the whole daemon.
func (t *Tool) call(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	result, err := textResult("Error: internal error", true), error(nil)
	func() {
		defer func() {
			if reason := recover(); reason != nil {
				slog.Error("MCP tool panicked", "tool", t.Name, "panic", reason, "stack", string(debug.Stack()))
			}
		}()
		result, err = t.checkAndRun(ctx, req)
	}()
	return result, err
}

// The evals recognize a refused call by these texts, see isAnswered in
// eval/assertions/mcp_assertions.js.
const (
	missingArgsText = "missing required argument(s): "
	invalidArgsText = "invalid argument(s): "
)

// checkAndRun runs the tool if its arguments fit the input schema. Whatever goes wrong
// is an error result, which the model gets to read, so that it can correct the call.
// Only arguments that are not even an object are a protocol error, like a tool that
// does not exist: clients need not show the model those.
func (t *Tool) checkAndRun(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// For protocols before 2026-07-28, the SDK cancels a call neither when the client
	// disconnects nor when Shutdown runs out of time.
	if requestCtx, ok := ctx.Value(requestContextKey{}).(context.Context); ok {
		stop := context.AfterFunc(requestCtx, cancel) //nolint:contextcheck // the call has to end with either context
		defer stop()
	}

	var args map[string]any
	if raw := req.Params.Arguments; len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, invalidParams("invalid params")
		}
	}
	if missing := missingRequired(t.InputSchema, args); len(missing) > 0 {
		return textResult(missingArgsText+strings.Join(missing, ", "), true), nil
	}
	if invalid := invalidArgs(t.InputSchema, args); len(invalid) > 0 {
		return textResult(invalidArgsText+strings.Join(invalid, ", "), true), nil
	}
	return t.run(ctx, args), nil
}

func invalidParams(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
}

func (t *Tool) run(ctx context.Context, args map[string]any) *sdk.CallToolResult {
	value, err := t.Handler(ctx, args)
	if err != nil {
		return textResult("Error: "+err.Error(), true)
	}
	// The result goes out as text, without a layout: the model gets it again on
	// every later turn.
	text, err := json.Marshal(value)
	if err != nil {
		slog.Warn("failed to marshal result", "tool", t.Name, "err", err)
		return textResult(fmt.Sprintf("Error: failed to marshal result: %v", err), true)
	}
	return textResult(string(text), false)
}

func textResult(text string, isError bool) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, IsError: isError}
}
