package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"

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

// readOnly marks a tool that changes nothing. In read-only mode there are no others.
var readOnly = &sdk.ToolAnnotations{ReadOnlyHint: true}

// add registers a tool, unless the config leaves it out. Clients can then neither see
// nor call it.
func (s *Server) add(tool *sdk.Tool, run sdk.ToolHandler) {
	if s.cfg.ReadOnly && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
		return
	}
	s.toolCount++
	s.protocol.AddTool(tool, guarded(tool.Name, run))
}

// guarded returns a tool that turns a panic into an error result, and that ends with the
// request that it came with. The SDK calls tools in goroutines of its own, where a panic
// would end the whole daemon. It cancels a call neither when the client disconnects nor when
// Shutdown runs out of time.
func guarded(name string, run sdk.ToolHandler) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if requestCtx, ok := ctx.Value(requestContextKey{}).(context.Context); ok {
			stop := context.AfterFunc(requestCtx, cancel) //nolint:contextcheck // the call has to end with either context
			defer stop()
		}
		result, err := textResult("Error: internal error", true), error(nil)
		func() {
			defer func() {
				if reason := recover(); reason != nil {
					slog.Error("MCP tool panicked", "tool", name, "panic", reason, "stack", string(debug.Stack()))
				}
			}()
			result, err = run(ctx, req)
		}()
		return result, err
	}
}

// The evals recognize a refused call by these texts, see isAnswered in
// eval/assertions/mcp_assertions.js.
const (
	missingArgsText = "missing required argument(s): "
	invalidArgsText = "invalid argument(s): "
)

func invalidParams(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
}

// toolResult returns what a tool answered, or the error that it returned.
func toolResult(name string, value any, err error) *sdk.CallToolResult {
	if err != nil {
		return textResult("Error: "+err.Error(), true)
	}
	// The result goes out as text, without a layout: the model gets it again on
	// every later turn.
	text, err := json.Marshal(value)
	if err != nil {
		slog.Warn("failed to marshal result", "tool", name, "err", err)
		return textResult(fmt.Sprintf("Error: failed to marshal result: %v", err), true)
	}
	return textResult(string(text), false)
}

func textResult(text string, isError bool) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, IsError: isError}
}
