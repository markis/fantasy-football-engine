package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const callBlocks = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"blocks","arguments":{}}}`

// newBlockingServer returns a server with a tool "blocks" that runs until its context
// is canceled. The first channel gets a value when the tool starts, the second one
// tells whether it was canceled.
func newBlockingServer(t *testing.T) (*Server, <-chan struct{}, <-chan bool) {
	t.Helper()
	started, canceled := make(chan struct{}, 1), make(chan bool, 1)
	s := New(":0", nil, &Config{})
	s.registerTool(Tool{
		Name:        "blocks",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				canceled <- true
			case <-time.After(2 * time.Second):
				canceled <- false
			}
			return statusOK, nil
		},
	})
	return s, started, canceled
}

// newRawRequest returns a request without a protocol version, as clients send it that
// know no protocol from 2026-07-28 on. The SDK does not cancel the tools of those.
func newRawRequest(ctx context.Context, t *testing.T, url, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentTypeJSON)
	return req
}

// sendInBackground sends req and drops the answer, which the caller does not expect.
func sendInBackground(req *http.Request) {
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
}

func waitForStart(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not start")
	}
}

func TestDisconnectCancelsTool(t *testing.T) {
	s, started, canceled := newBlockingServer(t)
	web := httptest.NewServer(http.HandlerFunc(s.handleMCP))
	defer web.Close()
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()

	sendInBackground(newRawRequest(ctx, t, web.URL, callBlocks))
	waitForStart(t, started)
	disconnect()

	if !<-canceled {
		t.Error("the tool ran on after its client had disconnected")
	}
}

// A tool that runs on would keep the database connection that pool.Close waits for.
func TestForcedShutdownCancelsTool(t *testing.T) {
	s, started, canceled := newBlockingServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()

	sendInBackground(newRawRequest(t.Context(), t, "http://"+ln.Addr().String()+"/mcp", callBlocks))
	waitForStart(t, started)
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Shutdown(expired); err == nil {
		t.Error("Shutdown did not report that it ran out of time")
	}

	if !<-canceled {
		t.Error("the tool ran on after a forced shutdown")
	}
	if err := <-served; err != nil {
		t.Errorf("Serve = %v, want nil after Shutdown", err)
	}
}

// The eval scripts accept only JSON, and curl sends */*.
func TestAcceptHeaderIsOptional(t *testing.T) {
	s := newTestServer(t)
	for _, accept := range []string{"", contentTypeJSON, "*/*", "application/json, text/event-stream"} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", contentTypeJSON)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		s.handleMCP(rec, req)
		if rec.Code != http.StatusOK || !isJSONContentType(rec.Header().Get("Content-Type")) {
			t.Errorf("Accept %q: got %d %s, want 200 with JSON", accept, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

// The endpoint is public, and one batch could start any number of tools.
func TestBatchRunsNoTool(t *testing.T) {
	s, calls := newGuardServer(t)
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"effect"}}`
	for _, body := range []string{"[" + call + "]", " \n[" + call + "," + call + "]"} {
		rec := postGuardBody(s, body)
		var resp struct {
			Error struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Errorf("response not JSON: %q", rec.Body)
		}
		if !strings.Contains(rec.Body.String(), `"id":null`) {
			t.Errorf("body %q: got %s, want a null id", body, rec.Body)
		}
		if rec.Code != http.StatusBadRequest || resp.Error.Code != -32600 {
			t.Errorf("body %q: got %d %s, want 400 with code -32600", body, rec.Code, rec.Body)
		}
	}
	if *calls != 0 {
		t.Errorf("batches ran the tool %d times", *calls)
	}
}

// A reverse proxy on the same host connects over loopback with the public name.
func TestForeignHostOverLoopback(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(newTestServer(t).handleMCP))
	defer web.Close()
	req := newRawRequest(t.Context(), t, web.URL, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	req.Host = "ff-engine.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("got %d %s (%v), want 200", resp.StatusCode, body, err)
	}
}

// Such a stream would stay open until the write timeout. On a public endpoint anybody
// could hold any number of them, and each would delay a shutdown.
func TestListeningForChangesEndsAtOnce(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(newTestServer(t).handleMCP))
	defer web.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := newRawRequest(ctx, t, web.URL, `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{`+
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",`+
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},`+
		`"io.modelcontextprotocol/clientCapabilities":{}},`+
		`"notifications":{"toolsListChanged":true}}}`)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("the stream stayed open: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "subscriptions/acknowledged") {
		t.Errorf("got %d %s, want an acknowledged subscription", resp.StatusCode, body)
	}
}

func TestSDKClientOverHTTP(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(newTestServer(t).handleMCP))
	defer web.Close()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: web.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	if version := session.InitializeResult().ProtocolVersion; version != "2026-07-28" {
		t.Errorf("protocol version = %s, want 2026-07-28", version)
	}
	if listTools(t, session)["echo"] == nil {
		t.Error("echo is not listed")
	}
	if text, isError := callTool(t, session, "echo", map[string]any{"message": "hi"}); isError || text != `{"echo":"hi"}` {
		t.Errorf("echo answered %q (isError=%v)", text, isError)
	}
}
