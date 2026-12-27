package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/health"
)

// get requests path from a server whose MCP endpoint has 7 tools and answers with 418.
func get(t *testing.T, checker *health.Checker, path string) (int, map[string]any) {
	t.Helper()
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	rec := httptest.NewRecorder()
	New("", mcp, nil, 7, checker).http.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
	var body map[string]any
	if rec.Header().Get("Content-Type") == "application/json" {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: body %q: %v", path, rec.Body, err)
		}
	}
	return rec.Code, body
}

func TestRoutes(t *testing.T) {
	for path, want := range map[string]int{
		"/":           http.StatusOK,
		"/health":     http.StatusOK,
		"/healthz":    http.StatusOK,
		"/readyz":     http.StatusOK,
		"/mcp":        http.StatusTeapot,
		"/nope":       http.StatusNotFound,
		"/healthz/no": http.StatusNotFound,
		"/mcp/no":     http.StatusNotFound,
	} {
		code, body := get(t, nil, path)
		if code != want {
			t.Errorf("%s: got %d, want %d", path, code, want)
		}
		if want == http.StatusOK && (body["status"] != "ok" || body["service"] != "fantasy-football-engine" || body["tools"] != 7.0) {
			t.Errorf("%s: got %v, want the service, its status and its 7 tools", path, body)
		}
	}
}

// Liveness must not depend on the database, or a restart loop follows.
func TestOnlyReadinessNeedsTheDatabase(t *testing.T) {
	checker := health.New(nil) // no pool: the database check fails
	code, body := get(t, checker, "/readyz")
	if code != http.StatusServiceUnavailable || body["status"] != "degraded" || body["tools"] != 7.0 {
		t.Errorf("/readyz without a database: got %d %v, want 503, degraded, with 7 tools", code, body)
	}
	if code, body := get(t, checker, "/healthz"); code != http.StatusOK || body["status"] != "ok" {
		t.Errorf("/healthz without a database: got %d %v, want 200", code, body)
	}
}

func TestIntegration_ReadinessFollowsTheDatabase(t *testing.T) {
	pool := dbtest.Empty(t)
	checker := health.New(pool)
	if code, body := get(t, checker, "/readyz"); code != http.StatusOK || body["status"] != "ok" || body["tools"] != 7.0 {
		t.Errorf("with a database: got %d %v, want 200 with 7 tools", code, body)
	}
	pool.Close()
	if code, _ := get(t, checker, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("without its database: got %d, want 503", code)
	}
}

// Probes come every few seconds and would bury the calls.
func TestProbesAreNotTraced(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	before := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	defer otel.SetTracerProvider(before)
	for path, want := range map[string]int{"/": 0, "/health": 0, "/healthz": 0, "/readyz": 0, "/mcp": 1, "/nope": 1} {
		seen := len(spans.Ended())
		get(t, nil, path)
		if got := len(spans.Ended()) - seen; got != want {
			t.Errorf("%s left %d spans, want %d", path, got, want)
		}
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

// wait returns what comes out of done, which must not take long.
func wait[T any](t *testing.T, what string, done <-chan T) T {
	t.Helper()
	select {
	case value := <-done:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("still waiting for %s", what)
		panic("unreachable")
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

func TestStartAndShutdown(t *testing.T) {
	s := New("127.0.0.1:0", http.NotFoundHandler(), nil, 0, nil)
	// Start opens the listener itself, and only this function gets to see its port. A free
	// port that is picked beforehand could go to another process first.
	addr := make(chan string, 1)
	baseContext := s.http.BaseContext
	s.http.BaseContext = func(ln net.Listener) context.Context {
		addr <- ln.Addr().String()
		return baseContext(ln)
	}
	started := make(chan error, 1)
	go func() { started <- s.Start() }()
	waitHealthy(t, wait(t, "the address", addr))

	if err := s.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if err := wait(t, "Start", started); err != nil {
		t.Errorf("Start = %v, want nil after Shutdown", err)
	}
}

func TestShutdownStopsEveryListener(t *testing.T) {
	s := New("", http.NotFoundHandler(), nil, 0, nil)
	served := make(chan error, 2)
	for range 2 {
		ln := listen(t)
		go func() { served <- s.Serve(ln) }()
		waitHealthy(t, ln.Addr().String())
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	for range 2 {
		if err := wait(t, "Serve", served); err != nil {
			t.Errorf("Serve = %v, want nil after Shutdown", err)
		}
	}
}

func TestStartReportsAddressInUse(t *testing.T) {
	ln := listen(t)
	defer ln.Close()
	if err := New(ln.Addr().String(), http.NotFoundHandler(), nil, 0, nil).Start(); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("Start = %v, want the address reported as in use", err)
	}
}

func TestServeReportsListenerFailure(t *testing.T) {
	ln := listen(t)
	ln.Close()
	if err := New("", http.NotFoundHandler(), nil, 0, nil).Serve(ln); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Serve = %v, want the listener's error", err)
	}
}

// The daemon can be told to stop before it has started to serve. A listener that is
// handed over then has to be closed, not left accepting connections that nobody serves.
func TestNothingIsServedAfterShutdown(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s := New("127.0.0.1:0", http.NotFoundHandler(), nil, 0, nil)
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown before Start = %v", err)
	}
	if err := s.Start(); err != nil {
		t.Errorf("Start after Shutdown = %v, want nil", err)
	}
	ln := listen(t)
	if err := s.Serve(ln); err != nil {
		t.Errorf("Serve after Shutdown = %v, want nil", err)
	}
	if err := ln.Close(); !errors.Is(err, net.ErrClosed) {
		t.Error("Serve left the listener open")
	}
	// The same again with a listener that is closed already.
	if err := s.Serve(ln); err != nil {
		t.Errorf("Serve with a closed listener after Shutdown = %v, want nil", err)
	}
	if strings.Contains(logs.String(), "starting") {
		t.Errorf("the log speaks of a server that never started: %s", logs.String())
	}
}

func TestShutdownDrainsInFlightRequest(t *testing.T) {
	inHandler, release := make(chan struct{}), make(chan struct{})
	s := New("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inHandler)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}), nil, 0, nil)
	ln := listen(t)
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()

	answered := make(chan int, 1)
	go func() {
		resp, err := http.Post("http://"+ln.Addr().String()+"/mcp", "application/json", strings.NewReader(`{}`))
		if err != nil {
			answered <- 0
			return
		}
		resp.Body.Close()
		answered <- resp.StatusCode
	}()
	wait(t, "the request", inHandler)

	stopped := make(chan error, 1)
	go func() { stopped <- s.Shutdown(t.Context()) }()
	select {
	case err := <-stopped:
		t.Fatalf("Shutdown returned before the request had finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)

	if code := wait(t, "the answer", answered); code != http.StatusNoContent {
		t.Errorf("the request in flight got %d, want its answer", code)
	}
	if err := wait(t, "Shutdown", stopped); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if err := wait(t, "Serve", served); err != nil {
		t.Errorf("Serve = %v, want nil after Shutdown", err)
	}
}

// A request that is still running when the drain is out of time must lose its context,
// or it keeps its database connection and blocks the pool.Close that follows, and its
// client must be cut off. The padding leaves part of the body unread, in which case
// net/http doesn't notice the closed connection and cancels nothing itself.
func TestShutdownOutOfTimeAbortsRequests(t *testing.T) {
	inHandler, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	s := New("", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(inHandler)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
		<-release
	}), nil, 0, nil)
	ln := listen(t)
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()
	answered := make(chan error, 1)
	go func() {
		resp, err := http.Post("http://"+ln.Addr().String()+"/mcp", "application/json", strings.NewReader(strings.Repeat(" ", 1<<20)))
		if err == nil {
			resp.Body.Close()
		}
		answered <- err
	}()
	wait(t, "the request", inHandler)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	if err := wait(t, "Serve", served); err != nil {
		t.Errorf("Serve = %v, want nil after Shutdown", err)
	}
	wait(t, "the request to be canceled", canceled)
	if err := wait(t, "the client to be cut off", answered); err == nil {
		t.Error("the client got an answer from a request that never finished")
	}
}

func TestDiscoveryRoutes(t *testing.T) {
	teapot := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		for want, discovery := range map[int]http.Handler{http.StatusTeapot: teapot, http.StatusNotFound: nil} {
			rec := httptest.NewRecorder()
			New("", http.NotFoundHandler(), discovery, 0, nil).http.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			if rec.Code != want {
				t.Errorf("%s: got %d, want %d", path, rec.Code, want)
			}
		}
	}
}
