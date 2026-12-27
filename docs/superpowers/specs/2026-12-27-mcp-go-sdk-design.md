# Serve MCP with the official Go SDK

Status: approved 2026-12-27. Size: small change, one PR.

## Why

`internal/mcp/transport.go` implements the MCP protocol by hand and speaks only
2025-03-26. `github.com/modelcontextprotocol/go-sdk` v1.9.1 also speaks 2025-11-25
and 2026-07-28. Using it means that we stop maintaining protocol code as the spec
moves. Nothing is broken today, and less code is not the aim.

## Goals

- The SDK answers `initialize`, `ping`, `tools/list` and `tools/call`.
- Every client that works today keeps working, the eval scripts included.

## Non-goals

- Rewriting tools, schemas or argument checks.
- Sessions, SSE streams, resources, prompts or OAuth.

## Anti-goals

- A weaker guard on `/mcp`, which is deployed publicly without auth.
- Tool calls that outlive their request and hold up `pool.Close` on shutdown.

## Approaches

1. **Protocol layer only (chosen).** `Tool`, the handlers and `args.go` stay; the SDK
   replaces the JSON-RPC code. A small wrapper remains.
2. **Typed SDK tools.** Generated schemas, but all 36 tools are rewritten and
   leniencies such as numeric ids sent for strings are lost.
3. **Stay custom.** No work now; every spec change is ours to implement.

## Design

- One SDK server behind `StreamableHTTPHandler`, with `Stateless` and `JSONResponse`.
- Tools are added with the untyped `Server.AddTool`, so that our own checks run and
  keep their messages: missing, invalid and unknown-tool errors stay JSON-RPC
  -32602; handler and marshal errors stay `isError` results.
- `SetReadOnly`, `HideTokenTools`, `SetDefaultUserID` and `SetVersion` keep working
  when called after `New` and before the server starts.
- A wrapper in front of the SDK:
  - keeps the method, `Origin`, bearer token, `Content-Type` and 1 MiB size checks;
  - refuses JSON-RPC batches with 400. The SDK accepts them, and one public request
    could then start many tool calls;
  - sets `Accept` to both media types. The SDK answers 400 to
    `Accept: application/json`, which the eval clients send, and to no `Accept`;
  - passes the HTTP request's context to the tool handler. For protocols before
    2026-07-28 the SDK cancels it neither on a disconnect nor on a forced shutdown.
- The tool adapter recovers panics, logs them with their stack and answers with an
  `isError` result. The SDK runs a tool in a goroutine of its own, where a panic would
  end the daemon; today `net/http` recovers it. (Found while planning.)
- The SDK's localhost `Host` check is turned off: it would refuse a local reverse
  proxy, and the `Origin` check already covers DNS rebinding.
- Health endpoints, telemetry and `Start`/`Serve`/`Shutdown` stay as they are.

## Accepted changes in behavior

- Malformed JSON and unknown methods get the SDK's plain-text 400 instead of a
  JSON-RPC error.
- So do `initialize` and `tools/call` without `params`, a request without an id (202
  before) and a notification with one. A response object gets 202 (400 before).
- An unknown tool is still -32602, with the SDK's message `unknown tool "x"`.
- Annotations always list `idempotentHint`; `tools/list` also has `ttlMs` and
  `cacheScope`.
- Clients may negotiate the newer protocol versions.

Found in the final review; the eval clients send none of these:

- 400 for a message without `"jsonrpc":"2.0"` (200 before), for an unknown notification
  or a progress notification without `params` (202 before), and for an unsupported
  `Mcp-Protocol-Version` (ignored before).
- -32602 for `ping` or `tools/list` with an array as `params` (served before).
- Numeric ids are read as int64: 1.5 is answered as 1, and an id above int64 comes back
  as another number.
- `prompts/list`, `resources/list` and `resources/templates/list` return empty lists and
  `logging/setLevel` succeeds (-32601 before). None of them is advertised.
- The error for malformed `tools/call` params repeats them.

## Tests

Existing tests stay, except where they assert the old error format. New ones cover:
cancellation on disconnect and on forced shutdown, the eval clients' headers, refused
batches, a panicking tool, a non-local `Host` over loopback, and an SDK client that lists and calls tools.

## Left to the builder

Names, file layout inside `internal/mcp`, and how the wrapper detects a batch.
