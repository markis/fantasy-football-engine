package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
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

	// Unknown tool is rejected with -32602 (Invalid params per MCP spec).
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	rpcErr, _ = resp["error"].(map[string]any)
	if rpcErr["code"] != any(float64(-32602)) {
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

	// GET is rejected with 405 and Allow: POST header.
	req := httptest.NewRequest(http.MethodGet, "/mcp", http.NoBody)
	rec := httptest.NewRecorder()
	s.handleMCP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET must 405, got %d", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Fatalf("405 must set Allow: POST, got %q", allow)
	}

	// Request larger than maxRequestBodyBytes returns 413 Request Entity Too Large.
	bigBody := `{"jsonrpc":"2.0","id":9,"method":"ping","params":"` + strings.Repeat("a", maxRequestBodyBytes+64) + `"}`
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(bigBody))
	req.Header.Set("Content-Type", contentTypeJSON)
	rec = httptest.NewRecorder()
	s.handleMCP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body must 413, got %d", rec.Code)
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
		"ws":   " ",
	}
	if getStr(m, "s") != "str" || getStr(m, "missing") != "" || getStr(m, "nilv") != "" || getStr(m, "ws") != "" {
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

func TestNumericIDsKeepTheirDigits(t *testing.T) {
	if got := getStr(map[string]any{"id": float64(202610101)}, "id"); got != "202610101" {
		t.Errorf("getStr: got %q", got)
	}
	if got := toStrSlice([]any{float64(202610101)}); len(got) != 1 || got[0] != "202610101" {
		t.Errorf("toStrSlice: got %v", got)
	}
}

func TestPositionArg(t *testing.T) {
	for in, want := range map[string]string{"QB": "QB", "qb": "QB", "Wr\t": "WR"} {
		if got := positionArg(map[string]any{paramPosition: in}); got == nil || *got != want {
			t.Errorf("position %q: got %v, want %q", in, got, want)
		}
	}
	for _, args := range []map[string]any{{}, {paramPosition: nil}, {paramPosition: ""}, {paramPosition: "  "}} {
		if got := positionArg(args); got != nil {
			t.Errorf("%v: got %q, want no filter", args, *got)
		}
	}
}

func TestToolsCallRejectsWronglyTypedArguments(t *testing.T) {
	s := newTestServer(t)
	called := false
	s.registerTool(Tool{
		Name: "typed",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"flag": map[string]any{schemaType: schemaTypeBoolean},
				"list": map[string]any{schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString}},
				"num":  map[string]any{schemaType: schemaTypeInteger},
				"str":  map[string]any{schemaType: schemaTypeString},
			},
		},
		Handler: func(_ context.Context, _ map[string]any) (any, error) {
			called = true
			return map[string]any{}, nil
		},
	})

	tests := []struct {
		name, args string
		want       string // expected complaint; empty when the call must reach the handler
	}{
		{"declared types", `{"flag":true,"list":["x"],"num":5,"str":"a"}`, ""},
		{"integral float and short numeric ids", `{"list":[12502],"num":5.0,"str":4046}`, ""},
		{"null means omitted", `{"flag":null,"list":null,"num":null,"str":null}`, ""},
		{"blank means omitted", `{"flag":"","list":"","num":" ","str":""}`, ""},
		{"empty values", `{"list":[],"str":""}`, ""},
		{"undeclared argument", `{"other":{}}`, ""},
		{"integer as string", `{"num":"5"}`, "num must be an integer"},
		{"fractional integer", `{"num":1.5}`, "num must be an integer"},
		{"huge integer", `{"num":1e30}`, "num must be an integer"},
		{"boolean as string", `{"flag":"true"}`, "flag must be a boolean"},
		{"string as list", `{"str":["a"]}`, "str must be a string"},
		{"string as boolean", `{"str":true}`, "str must be a string"},
		{"numeric id that lost digits", `{"str":1312183009700499456}`, "str must be a string"},
		{"list as string", `{"list":"x"}`, "list must be an array of strings"},
		{"null in list", `{"list":["x",null]}`, "list must be an array of strings"},
		{"nested list", `{"list":[["x"]]}`, "list must be an array of strings"},
		{"several, sorted", `{"num":"5","flag":1}`, "flag must be a boolean, num must be an integer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called = false
			resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"typed","arguments":`+tt.args+`}}`)
			rpcErr, _ := resp["error"].(map[string]any)
			if tt.want == "" {
				if rpcErr != nil || !called {
					t.Fatalf("call must reach the handler, got %v", resp)
				}
				return
			}
			if called {
				t.Fatal("handler must not run")
			}
			if rpcErr["code"] != any(float64(-32602)) || rpcErr["message"] != "invalid argument(s): "+tt.want {
				t.Fatalf("got %v, want -32602 with %q", rpcErr, tt.want)
			}
		})
	}
}

// invalidArgs only knows the types below, so a tool that declares another one
// would skip the check.
func TestAllRegisteredToolsDeclareCheckedTypes(t *testing.T) {
	checked := []string{schemaTypeString, schemaTypeInteger, schemaTypeBoolean, schemaTypeArray}
	for name, tl := range New(":0", nil).tools {
		props, _ := tl.InputSchema[schemaProperties].(map[string]any)
		for arg, raw := range props {
			prop, _ := raw.(map[string]any)
			typ, _ := prop[schemaType].(string)
			if !slices.Contains(checked, typ) {
				t.Errorf("tool %q: argument %q has unchecked type %q", name, arg, typ)
			}
			items, _ := prop[schemaItems].(map[string]any)
			if typ == schemaTypeArray && items[schemaType] != schemaTypeString {
				t.Errorf("tool %q: argument %q has unchecked item type %v", name, arg, items[schemaType])
			}
		}
	}
}

func TestToStrSlice(t *testing.T) {
	got := toStrSlice([]any{"x", nil, float64(1), nil})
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
	// Boolean false and integer 0 are valid present values.
	if got := missingRequired(schema, map[string]any{"a": false, "b": 0}); len(got) != 0 {
		t.Fatalf("zero non-string values must be accepted: %v", got)
	}
	got := missingRequired(schema, map[string]any{"a": 1})
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("missing b: %v", got)
	}
	// nil and whitespace-only string values are rejected.
	got = missingRequired(schema, map[string]any{"a": nil, "b": "   "})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("nil and blank string must be rejected: %v", got)
	}
	// []any schemas are also handled defensively.
	anySchema := map[string]any{schemaRequired: []any{"x", "y"}}
	got = missingRequired(anySchema, map[string]any{"x": ""})
	if len(got) != 2 || got[0] != "x" || got[1] != "y" {
		t.Fatalf("[]any schema must be enforced: %v", got)
	}
	if missingRequired(map[string]any{}, nil) != nil {
		t.Fatal("no required list must yield nil")
	}
}

func TestHandleMCPNotifications(t *testing.T) {
	s := newTestServer(t)
	cases := []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`, //nolint:misspell // MCP spec method name
		`{"jsonrpc":"2.0","id":null,"method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"ping"}`,
	}
	for _, body := range cases {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", contentTypeJSON)
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Errorf("body %s: got status %d, want %d", body, rec.Code, http.StatusAccepted)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("body %s: notification must return empty body, got %q", body, rec.Body.String())
		}
	}
}

// Only a message without an id is a notification. Anything else that cannot be
// carried out needs an error: a 202 would tell the client that it was accepted.
func TestHandleMCPInvalidRequests(t *testing.T) {
	s := newTestServer(t)
	for _, tt := range []struct {
		name, body string
		wantStatus int
		wantCode   float64
		wantID     any
	}{
		{"empty object", `{}`, http.StatusBadRequest, -32600, nil},
		{"null", `null`, http.StatusBadRequest, -32600, nil},
		{"no method", `{"jsonrpc":"2.0","foo":"bar"}`, http.StatusBadRequest, -32600, nil},
		{"response object", `{"jsonrpc":"2.0","id":7,"result":{}}`, http.StatusBadRequest, -32600, nil},
		{"method of the wrong type", `{"jsonrpc":"2.0","id":7,"method":123}`, http.StatusBadRequest, -32600, nil},
		{"batch", `[{"jsonrpc":"2.0","id":7,"method":"ping"}]`, http.StatusBadRequest, -32600, nil},
		{"notification method with an id", `{"jsonrpc":"2.0","id":7,"method":"notifications/initialized"}`, http.StatusOK, -32601, float64(7)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", contentTypeJSON)
			rec := httptest.NewRecorder()
			s.handleMCP(rec, req)
			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("response not JSON: %q", rec.Body.String())
			}
			rpcErr, _ := resp["error"].(map[string]any)
			if rec.Code != tt.wantStatus || rpcErr["code"] != any(tt.wantCode) || resp["id"] != tt.wantID {
				t.Errorf("got status %d and %v, want %d, code %v and id %v", rec.Code, resp, tt.wantStatus, tt.wantCode, tt.wantID)
			}
		})
	}
}

func TestHandleMCPPing(t *testing.T) {
	s := newTestServer(t)
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":99,"method":"ping"}`)
	if resp["error"] != nil {
		t.Fatalf("ping error: %v", resp["error"])
	}
	if resp["id"] != any(float64(99)) {
		t.Fatalf("ping id: %v", resp["id"])
	}
	result, ok := resp["result"].(map[string]any)
	if !ok || len(result) != 0 {
		t.Fatalf("ping result must be empty object, got %v", resp["result"])
	}
}

func TestHandleMCPToolsListSorted(t *testing.T) {
	s := newTestServer(t)
	names := registeredToolNames(t, s)
	if !slices.IsSorted(names) {
		t.Fatalf("tools/list must be sorted alphabetically, got: %v", names)
	}
	// Deterministic across repeated calls.
	if second := registeredToolNames(t, s); !slices.Equal(names, second) {
		t.Fatalf("tools/list order changed between calls: %v vs %v", names, second)
	}
}

func TestHandleMCPMarshalFailureReturnsIsError(t *testing.T) {
	s := newTestServer(t)
	s.registerTool(Tool{
		Name:        "bad_json",
		Description: "returns an unmarshalable value",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(_ context.Context, _ map[string]any) (any, error) {
			return make(chan int), nil
		},
	})
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"bad_json","arguments":{}}}`)
	if resp["error"] != nil {
		t.Fatalf("marshal error must be returned as tool error, got RPC error: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result[isErrorKey] != true {
		t.Fatalf("marshal failure must set isError: true, got %v", result)
	}
}

func TestAllRegisteredToolsRequiredValidation(t *testing.T) {
	s := New(":0", nil)
	s.mu.RLock()
	tools := make([]Tool, 0, len(s.tools))
	for _, tl := range s.tools {
		tools = append(tools, tl)
	}
	s.mu.RUnlock()

	for _, tl := range tools {
		rawReq, hasReq := tl.InputSchema[schemaRequired]
		if !hasReq {
			continue
		}
		reqNames, ok := rawReq.([]string)
		if !ok {
			t.Errorf("tool %q: InputSchema[%q] has type %T, want []string", tl.Name, schemaRequired, rawReq)
			continue
		}
		if len(reqNames) == 0 {
			continue
		}

		// Calling with empty arguments must fail with -32602.
		body, err := json.Marshal(map[string]any{
			"jsonrpc": jsonrpcVersion,
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      tl.Name,
				"arguments": map[string]any{},
			},
		})
		if err != nil {
			t.Fatalf("marshal empty args request: %v", err)
		}
		resp := postMCP(t, s, string(body))
		rpcErr, _ := resp["error"].(map[string]any)
		if rpcErr == nil || rpcErr["code"] != any(float64(-32602)) {
			t.Errorf("tool %q with empty args: want -32602, got %v", tl.Name, resp)
		}

		// Calling with null or blank required arguments must also fail with -32602.
		nullArgs := make(map[string]any, len(reqNames))
		blankArgs := make(map[string]any, len(reqNames))
		for _, rn := range reqNames {
			nullArgs[rn] = nil
			blankArgs[rn] = "   "
		}
		for label, args := range map[string]map[string]any{"null": nullArgs, "blank": blankArgs} {
			b, err := json.Marshal(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      2,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      tl.Name,
					"arguments": args,
				},
			})
			if err != nil {
				t.Fatalf("marshal %s args request: %v", label, err)
			}
			r := postMCP(t, s, string(b))
			e, _ := r["error"].(map[string]any)
			if e == nil || e["code"] != any(float64(-32602)) {
				t.Errorf("tool %q with %s required args: want -32602, got %v", tl.Name, label, r)
			}
		}
	}
}

func TestSearchNewsDaysNull(t *testing.T) {
	s := New(":0", nil)
	var gotDays *int
	called := false
	s.registerNewsSearchTool("test_search_news", "test",
		func(_ context.Context, _ string, _ int, days *int, _ bool) ([]map[string]any, error) {
			called = true
			gotDays = days
			return []map[string]any{}, nil
		})

	// Explicit days: null must leave days == nil (no day filter), not &0.
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
		`"params":{"name":"test_search_news","arguments":{"query":"mahomes","days":null}}}`)
	if resp["error"] != nil || !called {
		t.Fatalf("unexpected response: %v (called=%v)", resp, called)
	}
	if gotDays != nil {
		t.Fatalf("days: null must pass nil, got %d", *gotDays)
	}

	// Explicit numeric days must pass pointer to that value.
	called = false
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call",`+
		`"params":{"name":"test_search_news","arguments":{"query":"mahomes","days":7}}}`)
	if resp["error"] != nil || !called {
		t.Fatalf("unexpected response: %v (called=%v)", resp, called)
	}
	if gotDays == nil || *gotDays != 7 {
		t.Fatalf("days: 7 must pass &7, got %v", gotDays)
	}

	// A blank value counts as omitted, as it does for required arguments, and so
	// does 0, as it does for limit: "from the last 0 days" would match nothing.
	for _, days := range []string{`""`, "0", "-3"} {
		called = false
		resp = postMCP(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call",`+
			`"params":{"name":"test_search_news","arguments":{"query":"mahomes","days":`+days+`}}}`)
		if resp["error"] != nil || !called {
			t.Fatalf("days: %s: unexpected response: %v (called=%v)", days, resp, called)
		}
		if gotDays != nil {
			t.Fatalf("days: %s must pass nil, got %d", days, *gotDays)
		}
	}
}

func TestTriggerPipelineDescriptionUsesRealSteps(t *testing.T) {
	s := New(":0", nil)
	tl, ok := s.tools["trigger_pipeline"]
	if !ok {
		t.Fatal("trigger_pipeline not registered")
	}
	for _, bogus := range []string{"fetch_rss", "publish_daily"} {
		if strings.Contains(tl.Description, bogus) {
			t.Errorf("trigger_pipeline description must not mention non-existent step %q: %s", bogus, tl.Description)
		}
	}
	// Enriching alone hides new duplicates from the dedup step for good.
	if strings.Contains(tl.Description, "pipeline.enrich,") {
		t.Errorf("trigger_pipeline description must name the combined step, not pipeline.enrich: %s", tl.Description)
	}
	for _, realStep := range []string{"pipeline.fetch", "pipeline.enrich_embed_dedup_cluster", "sync.players", "sync.fantasycalc"} {
		if !strings.Contains(tl.Description, realStep) {
			t.Errorf("trigger_pipeline description should mention real step %q: %s", realStep, tl.Description)
		}
	}
	registrations, err := os.ReadFile("../../cmd/fantasy-football-engine/main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range regexp.MustCompile(`(?:pipeline|sync)\.\w+`).FindAllString(tl.Description, -1) {
		if !strings.Contains(string(registrations), `RegisterStep("`+step+`"`) {
			t.Errorf("trigger_pipeline description names %q, which main.go does not register", step)
		}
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

func TestServerServeAndShutdown(t *testing.T) {
	s := newTestServer(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- s.Serve(ln)
	}()

	// Verify the server is serving requests.
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned error on clean shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
}

// waitHealthy returns once the server at addr answers requests.
func waitHealthy(t *testing.T, addr string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come up: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServerStartAndShutdown(t *testing.T) {
	// Start binds the address itself, so pick a free port for it first.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()

	s := New(addr, nil)
	startErr := make(chan error, 1)
	go func() {
		startErr <- s.Start()
	}()
	waitHealthy(t, addr)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	select {
	case err := <-startErr:
		if err != nil {
			t.Fatalf("Start returned error on clean shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not exit after Shutdown")
	}
}

func TestServerShutdownStopsEveryListener(t *testing.T) {
	s := New("127.0.0.1:0", nil)
	serveErr := make(chan error, 2)
	for range 2 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		go func() { serveErr <- s.Serve(ln) }()
		waitHealthy(t, ln.Addr().String())
	}

	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for range 2 {
		select {
		case err := <-serveErr:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a listener is still being served after Shutdown")
		}
	}
}

func TestServerStartBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	s := New(ln.Addr().String(), nil)
	if err := s.Start(); err == nil {
		t.Fatal("expected bind error when address is already in use, got nil")
	}
}

func TestServerShutdownBeforeStart(t *testing.T) {
	s := New("127.0.0.1:0", nil)

	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown before Start: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start after Shutdown: %v", err)
	}
}

func TestServerShutdownDrainsInFlightRequest(t *testing.T) {
	s := newTestServer(t)
	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})
	s.registerTool(Tool{
		Name:        "slow",
		Description: "blocks until released",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(_ context.Context, _ map[string]any) (any, error) {
			close(inHandler)
			<-releaseHandler
			return map[string]any{"done": true}, nil
		},
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- s.Serve(ln)
	}()

	reqDone := make(chan error, 1)
	go func() {
		resp, postErr := http.Post(
			"http://"+addr+"/mcp",
			contentTypeJSON,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{}}}`),
		)
		if postErr != nil {
			reqDone <- postErr
			return
		}
		resp.Body.Close()
		reqDone <- nil
	}()

	<-inHandler

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- s.Shutdown(shutdownCtx)
	}()

	// Shutdown must wait while the request is in flight.
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before in-flight request finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseHandler)

	if err := <-reqDone; err != nil {
		t.Fatalf("in-flight request failed: %v", err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// TestServerShutdownTimeoutAbortsRequests covers the drain that runs out of
// time. A request that is still running must lose its context, or it keeps its
// database connection and blocks the pool.Close that follows, and its client
// must be cut off. The padding leaves part of the body unread, in which case
// net/http doesn't notice the closed connection and cancels nothing itself.
func TestServerShutdownTimeoutAbortsRequests(t *testing.T) {
	s := newTestServer(t)
	inHandler := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	s.registerTool(Tool{
		Name:        "stuck",
		Description: "blocks until released",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			close(inHandler)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-release:
			}
			<-release
			return map[string]any{}, nil
		},
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.Serve(ln) }()
	clientErr := make(chan error, 1)
	go func() {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stuck","arguments":{}}}` + strings.Repeat(" ", 64<<10)
		resp, postErr := http.Post("http://"+ln.Addr().String()+"/mcp", contentTypeJSON, strings.NewReader(body))
		if postErr == nil {
			resp.Body.Close()
		}
		clientErr <- postErr
	}()
	<-inHandler

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	if err := <-serveErr; err != nil {
		t.Errorf("Serve: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Error("request context still live after the drain timed out")
	}
	select {
	case err := <-clientErr:
		if err == nil {
			t.Error("client got a response from a request that never finished")
		}
	case <-time.After(5 * time.Second):
		t.Error("client connection still open after the drain timed out")
	}
}
