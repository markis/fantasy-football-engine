package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Keys and values of a tools/call result.
const (
	contentKey = "content"
	textType   = "text"
	isErrorKey = "isError"
)

// statusOK is what a tool of a test answers.
const statusOK = "ok"

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` +
	`{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

// errEchoFailure is the echo tool's static failure sentinel.
var errEchoFailure = errors.New("echo failure")

type echoArgs struct {
	Message string `json:"message"`
}

// newTestServer builds a Server with every tool and no query service; only tools
// whose handlers avoid the DB can be invoked, plus a custom echo tool for
// exercising the tools/call machinery.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	return newConfiguredServer(t, &Config{HasSleeperToken: true})
}

// newConfiguredServer is newTestServer with a config.
func newConfiguredServer(t *testing.T, cfg *Config) *Server {
	t.Helper()
	s := New(nil, cfg)
	addTool(s, &sdk.Tool{Name: "echo", Description: "echoes the message argument"}, func(_ context.Context, in echoArgs) (any, error) {
		if in.Message == "fail" {
			return nil, errEchoFailure
		}
		return map[string]any{"echo": in.Message}, nil
	})
	return s
}

// postRaw posts a body to the server's /mcp endpoint.
func postRaw(s *Server, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", contentTypeJSON)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// postMCP posts a JSON-RPC body to the server's /mcp endpoint and decodes
// the JSON response.
func postMCP(t *testing.T, s *Server, body string) map[string]any {
	t.Helper()
	rec := postRaw(s, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response not JSON: %q", rec.Body.String())
	}
	return resp
}

func TestHandleMCPInitialize(t *testing.T) {
	s := newTestServer(t)
	resp := postMCP(t, s, initializeBody)
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize result wrong: %v", resp)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "fantasy-football-engine" || info["version"] != "dev" {
		t.Fatalf("serverInfo wrong: %v", info)
	}
}

// Without the arguments of the image build, a build must not look like a release.
func TestInitializeNamesTheBuild(t *testing.T) {
	for _, tt := range []struct{ release, commit, want string }{
		{"", "", "dev"},
		{"v1.10.0", "0123abc", "v1.10.0+0123abc"},
		{"", "0123abc", "0123abc"},
		{"v1.10.0", "", "v1.10.0"},
	} {
		s := New(nil, &Config{Release: tt.release, Commit: tt.commit})
		result, _ := postMCP(t, s, initializeBody)["result"].(map[string]any)
		if info, _ := result["serverInfo"].(map[string]any); info["version"] != tt.want {
			t.Errorf("release %q, commit %q: version = %v, want %s", tt.release, tt.commit, info["version"], tt.want)
		}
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
	if entry["type"] != textType || !strings.Contains(entry[textType].(string), `"echo":"hi"`) {
		t.Fatalf("content wrong: %v", entry)
	}

	// The model gets to read which argument is missing.
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	if text := toolErrorText(t, resp); text != "missing required argument(s): message" {
		t.Fatalf("missing-arg error wrong: %q", text)
	}

	// Unknown tool is rejected with -32602 (Invalid params per MCP spec).
	resp = postMCP(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	rpcErr, _ := resp["error"].(map[string]any)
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
		s.ServeHTTP(rec, req)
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
	s.ServeHTTP(rec, req)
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
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body must 413, got %d", rec.Code)
	}

	// What cannot be carried out must not look accepted.
	for _, body := range []string{`{nope`, `{"jsonrpc":"2.0","id":8,"method":"bogus/method"}`} {
		if rec := postRaw(s, body); rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: got %d %q, want 400", body, rec.Code, rec.Body)
		}
	}
}

func TestHandleMCPContentTypeValidation(t *testing.T) {
	s := newTestServer(t)
	const body = initializeBody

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
			s.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Content-Type %q: got %d, want %d (body: %q)", tc.contentType, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestHandleMCPOriginValidation(t *testing.T) {
	s := newTestServer(t)
	const body = initializeBody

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
			s.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Origin %q: got %d, want %d (body: %q)", tc.origin, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}

	// Explicitly allowed non-loopback origin is permitted while other external
	// origins remain forbidden.
	s = newConfiguredServer(t, &Config{AllowedOrigins: []string{"https://webui.homelab.local"}})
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
		s.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("allowlist Origin %q: got %d, want %d", tc.origin, rec.Code, tc.wantCode)
		}
	}
}

func TestHandleMCPRefusesPreflightFromAllowedOrigins(t *testing.T) {
	// The refused preflight is what keeps a page on another local port from
	// calling the tools, so it must hold for origins that may POST.
	s := newConfiguredServer(t, &Config{AllowedOrigins: []string{"https://webui.homelab.local"}})
	for _, origin := range []string{"http://localhost:3000", "https://webui.homelab.local"} {
		req := httptest.NewRequest(http.MethodOptions, "/mcp", http.NoBody)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "content-type")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if acao := rec.Header().Get("Access-Control-Allow-Origin"); rec.Code != http.StatusMethodNotAllowed || acao != "" {
			t.Errorf("Origin %q: got %d with Access-Control-Allow-Origin %q, want 405 without it", origin, rec.Code, acao)
		}
	}
}

func TestAllowedOriginsAcceptCommonSpellings(t *testing.T) {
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
		s := newConfiguredServer(t, &Config{AllowedOrigins: []string{tc.entry}})
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initializeBody))
		req.Header.Set("Content-Type", contentTypeJSON)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Errorf("entry %q, Origin %q: got %d, want %d", tc.entry, tc.origin, rec.Code, tc.wantCode)
		}
	}
}

func TestHandleMCPAuthToken(t *testing.T) {
	s := newConfiguredServer(t, &Config{AuthToken: " super-secret-token\n"}) // as a file with a line break has it
	const body = initializeBody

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
			s.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Authorization %q: got %d, want %d", tc.auth, rec.Code, tc.wantCode)
			}
			if tc.wantCode == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 response must include WWW-Authenticate header")
			}
		})
	}
}

func TestPositionCode(t *testing.T) {
	for in, want := range map[string]string{"QB": "QB", "qb": "QB", "Wr\t": "WR", "": ""} {
		if got := (positionArg{in}).positionCode(); *got != want {
			t.Errorf("position %q: got %q, want %q", in, *got, want)
		}
	}
}

func TestHandleMCPNotifications(t *testing.T) {
	s := newTestServer(t)
	cases := []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`, //nolint:misspell // MCP spec method name
		`{"jsonrpc":"2.0","id":null,"method":"notifications/initialized"}`,
	}
	for _, body := range cases {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", contentTypeJSON)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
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
	}{
		{"empty object", `{}`, http.StatusBadRequest},
		{"null", `null`, http.StatusBadRequest},
		{"no method", `{"jsonrpc":"2.0","foo":"bar"}`, http.StatusBadRequest},
		{"method of the wrong type", `{"jsonrpc":"2.0","id":7,"method":123}`, http.StatusBadRequest},
		{"request without an id", `{"jsonrpc":"2.0","method":"ping"}`, http.StatusBadRequest},
		{"notification method with an id", `{"jsonrpc":"2.0","id":7,"method":"notifications/initialized"}`, http.StatusBadRequest},
		// The server sends no requests, so it has no use for a response.
		{"response object", `{"jsonrpc":"2.0","id":7,"result":{}}`, http.StatusAccepted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if rec := postRaw(s, tt.body); rec.Code != tt.wantStatus {
				t.Errorf("got %d %q, want %d", rec.Code, rec.Body, tt.wantStatus)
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
	addTool(s, &sdk.Tool{Name: "bad_json", Description: "returns an unmarshalable value"},
		func(context.Context, noArgs) (any, error) { return make(chan int), nil })
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"bad_json","arguments":{}}}`)
	if resp["error"] != nil {
		t.Fatalf("marshal error must be returned as tool error, got RPC error: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result[isErrorKey] != true {
		t.Fatalf("marshal failure must set isError: true, got %v", result)
	}
}

// Without this, a tool would run with zero values for what the model left out.
func TestAllRegisteredToolsRequiredValidation(t *testing.T) {
	s := New(nil, &Config{HasSleeperToken: true})
	checked := 0
	for name, tool := range listTools(t, connectClient(t, s)) {
		schema := inputSchema(t, tool)
		if len(schema.Required) == 0 {
			continue
		}
		checked++
		null, blank := map[string]any{}, map[string]any{}
		for _, arg := range schema.Required {
			null[arg], blank[arg] = nil, "   "
			if schema.Properties[arg].Type == "array" {
				blank[arg] = nil // a blank string is refused too, but because it is no list
			}
		}
		want := "missing required argument(s): " + strings.Join(schema.Required, ", ")
		for _, sent := range []map[string]any{{}, null, blank} {
			raw, err := json.Marshal(sent)
			if err != nil {
				t.Fatalf("marshal %v: %v", sent, err)
			}
			if text, isError := callToolOverHTTP(t, s, name, string(raw)); !isError || text != want {
				t.Errorf("%s %s: got %q (error: %v), want the error %q", name, raw, text, isError, want)
			}
		}
	}
	if checked == 0 {
		t.Error("no tool lists a required argument")
	}
}

func TestAllRegisteredToolsRefuseUnknownArguments(t *testing.T) {
	s := New(nil, &Config{HasSleeperToken: true})
	for name := range listTools(t, connectClient(t, s)) {
		text, isError := callToolOverHTTP(t, s, name, `{"no_such_argument":1}`)
		if !isError || !strings.HasSuffix(text, "invalid argument(s): no_such_argument is unknown") {
			t.Errorf("%s: got %q (error: %v), want the argument refused", name, text, isError)
		}
	}
}
