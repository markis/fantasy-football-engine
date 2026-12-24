package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// errEchoFailure is the echo tool's static failure sentinel.
var errEchoFailure = errors.New("echo failure")

// newTestServer builds a Server with no query service; only tools whose
// handlers avoid the DB can be invoked, plus a custom echo tool for
// exercising the tools/call machinery.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	s := New(":0", nil)
	s.registerTool(Tool{
		Name:        "echo",
		Description: "echoes the message argument",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"message": map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{"message"},
		},
		Handler: func(_ context.Context, args map[string]any) (any, error) {
			msg := getStr(args, "message")
			if msg == "fail" {
				return nil, errEchoFailure
			}
			return map[string]any{"echo": msg}, nil
		},
	})
	return s
}

// postMCP posts a JSON-RPC body to the server's /mcp endpoint and decodes
// the JSON response.
func postMCP(t *testing.T, s *Server, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", contentTypeJSON)
	rec := httptest.NewRecorder()
	s.handleMCP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response not JSON: %q", rec.Body.String())
	}
	return resp
}

func rpcID(id string) json.RawMessage { return json.RawMessage(id) }

func TestHandleMCPInitialize(t *testing.T) {
	s := newTestServer(t)
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize result wrong: %v", resp)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "fantasy-football-engine" {
		t.Fatalf("serverInfo wrong: %v", info)
	}
}

func TestHandleMCPToolsList(t *testing.T) {
	s := newTestServer(t)
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	result, _ := resp["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("tools must be registered: %v", resp)
	}
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		tm, _ := tl.(map[string]any)
		names = append(names, tm["name"].(string))
	}
	if !slices.Contains(names, "echo") {
		t.Fatalf("echo tool missing: %v", names)
	}
}

func TestHandleMCPToolsCall(t *testing.T) {
	s := newTestServer(t)

	// Successful call returns text content wrapping the JSON result.
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"message":"hi"}}}`)
	if resp["error"] != nil {
		t.Fatalf("unexpected error: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	content, _ := result[contentKey].([]any)
	if len(content) != 1 {
		t.Fatalf("content missing: %v", result)
	}
	entry, _ := content[0].(map[string]any)
	if entry[schemaType] != textType || !strings.Contains(entry[textType].(string), `"echo": "hi"`) {
		t.Fatalf("content wrong: %v", entry)
	}

	// Missing required argument is rejected with -32602.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32602)) || !strings.Contains(rpcErr["message"].(string), "message") {
		t.Fatalf("missing-arg error wrong: %v", rpcErr)
	}

	// Unknown tool is rejected with -32601.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	rpcErr, _ = resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32601)) {
		t.Fatalf("unknown tool error wrong: %v", rpcErr)
	}

	// Handler errors come back as an isError content result, not an RPC error.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"echo","arguments":{"message":"fail"}}}`)
	if resp["error"] != nil {
		t.Fatalf("handler error must not be an RPC error: %v", resp["error"])
	}
	result, _ = resp["result"].(map[string]any)
	if result[isErrorKey] != true {
		t.Fatalf("isError must be set: %v", result)
	}

	// Invalid params JSON is rejected with -32602.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":"not-an-object"}`)
	rpcErr, _ = resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32602)) {
		t.Fatalf("invalid params error wrong: %v", rpcErr)
	}
}

func TestHandleMCPErrors(t *testing.T) {
	s := newTestServer(t)

	// GET and OPTIONS are rejected (no CORS preflight allowed).
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		req := httptest.NewRequest(method, "/mcp", http.NoBody)
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s must 405, got %d", method, rec.Code)
		}
		if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
			t.Fatalf("%s must not set Access-Control-Allow-Origin, got %q", method, acao)
		}
	}

	// Malformed body yields a parse error with null id.
	resp := postMCP(t, s, `{nope`)
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32700)) {
		t.Fatalf("parse error wrong: %v", rpcErr)
	}
	if resp["id"] != nil {
		t.Fatalf("parse error id must be null: %v", resp["id"])
	}

	// Unknown method yields -32601.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":8,"method":"bogus/method"}`)
	rpcErr, _ = resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32601)) || !strings.Contains(rpcErr["message"].(string), "bogus/method") {
		t.Fatalf("unknown method error wrong: %v", rpcErr)
	}
}

func TestHandleMCPContentTypeValidation(t *testing.T) {
	s := newTestServer(t)
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`

	cases := []struct {
		name        string
		contentType string
		wantCode    int
	}{
		{"missing", "", http.StatusUnsupportedMediaType},
		{"text plain", "text/plain", http.StatusUnsupportedMediaType},
		{"text plain with charset", "text/plain; charset=utf-8", http.StatusUnsupportedMediaType},
		{"form urlencoded", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		{"malformed", "application/json; bad==", http.StatusUnsupportedMediaType},
		{"json", "application/json", http.StatusOK},
		{"json with charset", "application/json; charset=utf-8", http.StatusOK},
		{"json uppercase", "APPLICATION/JSON; charset=UTF-8", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			s.handleMCP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Content-Type %q: got %d, want %d (body: %q)", tc.contentType, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestHandleMCPOriginValidation(t *testing.T) {
	s := newTestServer(t)
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`

	cases := []struct {
		name     string
		origin   string
		wantCode int
	}{
		{"no origin (CLI/service client)", "", http.StatusOK},
		{"localhost http", "http://localhost", http.StatusOK},
		{"localhost https", "https://localhost", http.StatusOK},
		{"localhost with port", "http://localhost:3000", http.StatusOK},
		{"ipv4 loopback", "http://127.0.0.1", http.StatusOK},
		{"ipv4 loopback with port", "https://127.0.0.1:8080", http.StatusOK},
		{"ipv6 loopback", "http://[::1]", http.StatusOK},
		{"ipv6 loopback with port", "https://[::1]:3102", http.StatusOK},
		{"external https", "https://evil.example", http.StatusForbidden},
		{"external http with port", "http://evil.example:3102", http.StatusForbidden},
		{"localhost prefix spoof", "http://localhost.evil.example", http.StatusForbidden},
		{"ip prefix spoof", "http://127.0.0.1.evil.example", http.StatusForbidden},
		{"null origin", "null", http.StatusForbidden},
		{"origin with path", "http://localhost/evil", http.StatusForbidden},
		{"origin with userinfo", "http://localhost@evil.example", http.StatusForbidden},
		{"loopback origin with userinfo", "http://evil.example@localhost", http.StatusForbidden},
		{"unspecified addr", "http://0.0.0.0:3102", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", contentTypeJSON)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			s.handleMCP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Origin %q: got %d, want %d (body: %q)", tc.origin, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}

	// Explicitly allowed non-loopback origin is permitted while other external
	// origins remain forbidden.
	s.SetAllowedOrigins([]string{"https://webui.homelab.local"})
	for _, tc := range []struct {
		origin   string
		wantCode int
	}{
		{"https://webui.homelab.local", http.StatusOK},
		{"https://evil.example", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", contentTypeJSON)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("allowlist Origin %q: got %d, want %d", tc.origin, rec.Code, tc.wantCode)
		}
	}
}

func TestHandleMCPRefusesPreflightFromAllowedOrigins(t *testing.T) {
	// The refused preflight is what keeps a page on another local port from
	// calling the tools, so it must hold for origins that may POST.
	s := newTestServer(t)
	s.SetAllowedOrigins([]string{"https://webui.homelab.local"})
	for _, origin := range []string{"http://localhost:3000", "https://webui.homelab.local"} {
		req := httptest.NewRequest(http.MethodOptions, "/mcp", http.NoBody)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "content-type")
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if acao := rec.Header().Get("Access-Control-Allow-Origin"); rec.Code != http.StatusMethodNotAllowed || acao != "" {
			t.Errorf("Origin %q: got %d with Access-Control-Allow-Origin %q, want 405 without it", origin, rec.Code, acao)
		}
	}
}

func TestSetAllowedOriginsAcceptsCommonSpellings(t *testing.T) {
	cases := []struct {
		entry    string
		origin   string // as a browser sends it
		wantCode int
	}{
		{"https://webui.homelab.local/", "https://webui.homelab.local", http.StatusOK},
		{"https://webui.homelab.local:443", "https://webui.homelab.local", http.StatusOK},
		{"HTTP://WebUI.homelab.local:80/", "http://webui.homelab.local", http.StatusOK},
		{" https://webui.homelab.local:8443 ", "https://webui.homelab.local:8443", http.StatusOK},
		{"chrome-extension://abcdefghijklmnop", "chrome-extension://abcdefghijklmnop", http.StatusOK},
		{"https://webui.homelab.local:8443", "https://webui.homelab.local", http.StatusForbidden},
		{"http://webui.homelab.local", "https://webui.homelab.local", http.StatusForbidden},
		{"https://webui.homelab.local", "https://webui.homelab.local.evil.example", http.StatusForbidden},
		// Not an origin, so these must not match anything.
		{"https://webui.homelab.local/app", "https://webui.homelab.local", http.StatusForbidden},
		{"https://user@webui.homelab.local", "https://webui.homelab.local", http.StatusForbidden},
		{"webui.homelab.local", "https://webui.homelab.local", http.StatusForbidden},
		{"webui.homelab.local:443", "https://webui.homelab.local", http.StatusForbidden},
		{"", "https://webui.homelab.local", http.StatusForbidden},
		{"null", "null", http.StatusForbidden},
		{"*", "https://evil.example", http.StatusForbidden},
	}
	for _, tc := range cases {
		s := newTestServer(t)
		s.SetAllowedOrigins([]string{tc.entry})
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		req.Header.Set("Content-Type", contentTypeJSON)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if rec.Code != tc.wantCode {
			t.Errorf("entry %q, Origin %q: got %d, want %d", tc.entry, tc.origin, rec.Code, tc.wantCode)
		}
	}
}

func TestHandleMCPAuthToken(t *testing.T) {
	s := newTestServer(t)
	s.SetAuthToken("super-secret-token")
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`

	cases := []struct {
		name     string
		auth     string
		wantCode int
	}{
		{"missing header", "", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong-token", http.StatusUnauthorized},
		{"empty bearer", "Bearer ", http.StatusUnauthorized},
		{"wrong scheme", "Basic dXNlcjpwYXNz", http.StatusUnauthorized},
		{"valid token", "Bearer super-secret-token", http.StatusOK},
		{"valid token lowercase scheme", "bearer super-secret-token", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", contentTypeJSON)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			s.handleMCP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Authorization %q: got %d, want %d", tc.auth, rec.Code, tc.wantCode)
			}
			if tc.wantCode == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 response must include WWW-Authenticate header")
			}
		})
	}
}

func TestHandleHTTPHealth(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/", "/health", "/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
		rec := httptest.NewRecorder()
		s.handleHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d", path, rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: bad JSON %q", path, rec.Body.String())
		}
		if body["status"] != "ok" || body["service"] != "fantasy-football-engine" {
			t.Fatalf("%s: body wrong: %v", path, body)
		}
		if n := len(s.tools); body[toolsKey] != any(float64(n)) {
			t.Fatalf("%s: tool count wrong: %v", path, body[toolsKey])
		}
	}
	// Unknown path 404s.
	req := httptest.NewRequest(http.MethodGet, "/other", http.NoBody)
	rec := httptest.NewRecorder()
	s.handleHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", rec.Code)
	}
}

// --- param coercion helpers ---

func TestMCPParamHelpers(t *testing.T) {
	m := map[string]any{
		"s":    "str",
		"n":    float64(7),
		"i":    9,
		"b":    true,
		"nilv": nil,
	}
	if getStr(m, "s") != "str" || getStr(m, "missing") != "" || getStr(m, "nilv") != "" {
		t.Fatal("getStr wrong")
	}
	if getInt(m, "n", 3) != 7 || getInt(m, "i", 3) != 9 || getInt(m, "missing", 3) != 3 {
		t.Fatal("getInt wrong")
	}
	if toInt("not-a-number") != 0 || toInt(nil) != 0 {
		t.Fatal("toInt must reject unsupported types")
	}
	if !getBool(m, "b") || getBool(m, "s") || getBool(m, "missing") {
		t.Fatal("getBool wrong")
	}
}

func TestToStrSlice(t *testing.T) {
	got := toStrSlice([]any{"x", float64(1)})
	if len(got) != 2 || got[0] != "x" || got[1] != "1" {
		t.Fatalf("toStrSlice wrong: %v", got)
	}
	if toStrSlice(nil) != nil || toStrSlice("nope") != nil {
		t.Fatal("toStrSlice must yield nil for non-arrays")
	}
}

func TestMissingRequired(t *testing.T) {
	schema := map[string]any{schemaRequired: []string{"a", "b"}}
	if got := missingRequired(schema, map[string]any{"a": 1, "b": 2}); len(got) != 0 {
		t.Fatalf("complete args: %v", got)
	}
	got := missingRequired(schema, map[string]any{"a": 1})
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("missing b: %v", got)
	}
	if missingRequired(map[string]any{}, nil) != nil {
		t.Fatal("no required list must yield nil")
	}
}

func TestWriteJSONRPCResultAndError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSONRPCResult(rec, rpcID(`42`), map[string]any{"k": "v"})
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeJSON {
		t.Fatalf("content type: %q", ct)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["jsonrpc"] != jsonrpcVersion || resp["id"] != any(float64(42)) {
		t.Fatalf("result envelope wrong: %v", resp)
	}

	// A nil id is rendered as JSON null, not a missing key.
	rec = httptest.NewRecorder()
	writeJSONRPCError(rec, nil, -32700, "parse error")
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"id":null`)) {
		t.Fatalf("nil id must marshal as null: %s", rec.Body.String())
	}
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32700)) || rpcErr["message"] != "parse error" {
		t.Fatalf("error envelope wrong: %v", rpcErr)
	}
}
