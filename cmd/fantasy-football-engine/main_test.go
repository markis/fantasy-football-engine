package main

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ff-engine/internal/config"
	"ff-engine/internal/httpserver"
	"ff-engine/internal/mcp"
	"ff-engine/internal/query"
	"ff-engine/internal/scheduler"
	"ff-engine/internal/sleeper"
)

func TestBackfillWeeks(t *testing.T) {
	cases := []struct {
		current int
		want    int
	}{
		{16, 16},                   // mid-season: every week so far
		{1, 1},                     // the first week
		{0, backfillWeeksFallback}, // no current week (off-season)
	}
	for _, tc := range cases {
		if got := backfillWeeks(tc.current); got != tc.want {
			t.Errorf("backfillWeeks(%d): got %d, want %d", tc.current, got, tc.want)
		}
	}
}

func TestServeAndWait_GracefulShutdown(t *testing.T) {
	sched, err := scheduler.New("UTC")
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	stepStarted := make(chan struct{})
	var stepFinished atomic.Bool
	sched.RegisterStep("bg.step", func(ctx context.Context, _ config.JobConfig) error {
		close(stepStarted)
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		stepFinished.Store(true)
		return ctx.Err()
	})

	mcpServer := httpserver.New("127.0.0.1:0", http.NotFoundHandler(), nil, 0, nil)
	metricsServer := &http.Server{Addr: "127.0.0.1:0", ReadHeaderTimeout: time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- serveAndWait(ctx, mcpServer, sched, metricsServer)
	}()

	if err := sched.TriggerStep(context.Background(), "bg.step", &config.JobConfig{Name: "manual:bg.step"}); err != nil {
		t.Fatalf("TriggerStep: %v", err)
	}
	<-stepStarted

	cancel()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serveAndWait exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveAndWait did not return after context cancellation")
	}

	if !stepFinished.Load() {
		t.Fatal("serveAndWait returned before triggered scheduler step finished")
	}
	// Only a server that was shut down refuses to serve again.
	if err := metricsServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("metrics server was not shut down: %v", err)
	}
}

// TestServeAndWait_StopsSchedulerDuringMCPDrain holds an MCP request open
// across the shutdown signal. Running jobs must be canceled right away, not
// once the drain is over, and serveAndWait must still wait for the request.
func TestServeAndWait_StopsSchedulerDuringMCPDrain(t *testing.T) {
	sched, err := scheduler.New("UTC")
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	stepStarted := make(chan struct{})
	stepCanceled := make(chan struct{})
	sched.RegisterStep("bg.step", func(ctx context.Context, _ config.JobConfig) error {
		close(stepStarted)
		<-ctx.Done()
		close(stepCanceled)
		return ctx.Err()
	})

	addr := unusedWiringAddr(t)
	inRequest := make(chan struct{})
	releaseRequest := make(chan struct{})
	var arrived, released sync.Once
	release := func() { released.Do(func() { close(releaseRequest) }) }
	sleeperAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived.Do(func() { close(inRequest) })
		<-releaseRequest
		_, _ = w.Write([]byte(`{}`))
	}))
	defer sleeperAPI.Close()
	defer release()
	tools := mcp.New(query.New(nil, nil, sleeper.New(sleeperAPI.URL)), &mcp.Config{})
	mcpServer := httpserver.New(addr, tools, nil, tools.ToolCount(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- serveAndWait(ctx, mcpServer, sched, nil) }()

	if err := sched.TriggerStep(context.Background(), "bg.step", &config.JobConfig{Name: "bg"}); err != nil {
		t.Fatalf("TriggerStep: %v", err)
	}
	<-stepStarted
	go callNFLState(addr)
	select {
	case <-inRequest:
	case <-time.After(5 * time.Second):
		t.Fatal("the MCP request never arrived")
	}

	cancel()
	select {
	case <-stepCanceled:
	case <-time.After(5 * time.Second):
		t.Error("running step was not canceled while the MCP request was draining")
	}
	select {
	case <-done:
		t.Error("serveAndWait returned before the MCP request finished")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("serveAndWait exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveAndWait did not return after the MCP request finished")
	}
}

// callNFLState sends one get_nfl_state call, retrying until the
// server at addr accepts connections.
func callNFLState(addr string) {
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_nfl_state","arguments":{}}}`
	for range 100 {
		resp, err := http.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(body))
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSignalContext_SecondSignalEndsProcess re-runs the test binary as a child
// that never finishes its shutdown. The first SIGTERM must only cancel the
// context; a later one must end the child.
func TestSignalContext_SecondSignalEndsProcess(t *testing.T) {
	if os.Getenv("SIGNAL_CONTEXT_CHILD") == "1" {
		ctx, stop := signalContext()
		defer stop()
		os.Stdout.WriteString("ready\n")
		<-ctx.Done()
		os.Stdout.WriteString("draining\n")
		time.Sleep(time.Minute)
		return
	}

	child := exec.Command(os.Args[0], "-test.run=^TestSignalContext_SecondSignalEndsProcess$")
	child.Env = append(os.Environ(), "SIGNAL_CONTEXT_CHILD=1")
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	watchdog := time.AfterFunc(10*time.Second, func() { _ = child.Process.Kill() })
	defer watchdog.Stop()

	lines := bufio.NewScanner(stdout)
	expect := func(want string) {
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("child printed %q, want %q", lines.Text(), want)
		}
	}
	expect("ready")
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal child: %v", err)
	}
	expect("draining")
	// The child restores the default handling at some moment after the first
	// signal, so repeat the second one until it has worked.
	go func() {
		for child.Process.Signal(syscall.SIGTERM) == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_ = child.Wait()
	if status, ok := child.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGTERM {
		t.Errorf("child ended with %v, want it ended by another SIGTERM", child.ProcessState)
	}
}

func TestServeAndWait_MCPBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	sched, err := scheduler.New("UTC")
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	mcpServer := httpserver.New(ln.Addr().String(), http.NotFoundHandler(), nil, 0, nil)

	done := make(chan int, 1)
	go func() {
		done <- serveAndWait(context.Background(), mcpServer, sched, nil)
	}()

	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("serveAndWait exit code = %d, want 1 on bind failure", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveAndWait hung instead of failing fast on MCP bind error")
	}
}

func TestStartupFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if got := startupFailed(ctx, "migrations", errors.ErrUnsupported); got != 1 {
		t.Errorf("exit code after a real failure = %d, want 1", got)
	}
	cancel()
	if got := startupFailed(ctx, "migrations", ctx.Err()); got != 0 {
		t.Errorf("exit code after a requested stop = %d, want 0", got)
	}
}

func TestSubcommandInvalidFlags(t *testing.T) {
	if got := run([]string{"-nonexistent-flag"}); got != 1 {
		t.Errorf("run(invalid flag) = %d, want 1", got)
	}
	if got := runHealthCheck([]string{"-nonexistent-flag"}); got != 1 {
		t.Errorf("runHealthCheck(invalid flag) = %d, want 1", got)
	}
	if got := runTradesBackfill([]string{"-nonexistent-flag"}); got != 1 {
		t.Errorf("runTradesBackfill(invalid flag) = %d, want 1", got)
	}
}

func TestRunHealthCheck(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	addr := strings.TrimPrefix(okSrv.URL, "http://")
	if got := runHealthCheck([]string{"-addr", addr}); got != 0 {
		t.Errorf("runHealthCheck(200) = %d, want 0", got)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	failAddr := strings.TrimPrefix(failSrv.URL, "http://")
	if got := runHealthCheck([]string{"-addr", failAddr}); got != 1 {
		t.Errorf("runHealthCheck(503) = %d, want 1", got)
	}
}
