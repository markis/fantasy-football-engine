package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/config"
	"ff-engine/internal/mcp"
	"ff-engine/internal/scheduler"
)

// restoreDaemonLogger undoes the slog handler that the daemon installs.
func restoreDaemonLogger(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(logger) })
}

// pollDaemon sends GET requests until one is answered, and returns the answer.
// It fails as soon as the daemon returns.
func pollDaemon(t *testing.T, url string, done <-chan int) (int, string) {
	t.Helper()
	retry := time.NewTicker(5 * time.Millisecond)
	defer retry.Stop()
	timeout := time.After(daemonTestTimeout)
	for {
		resp, err := http.Get(url)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				t.Fatalf("read %s: %v", url, readErr)
			}
			return resp.StatusCode, string(body)
		}
		select {
		case code := <-done:
			t.Fatalf("daemon returned %d before it served %s", code, url)
		case <-timeout:
			t.Fatalf("daemon never served %s: %v", url, err)
		case <-retry.C:
		}
	}
}

func triggerStepOverMCP(t *testing.T, addr, step string) string {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"trigger_pipeline","arguments":{"step":"` + step + `"}}}`
	resp, err := http.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("trigger %s: %v", step, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return string(answer)
}

// TestRun_ServesUntilSignal drives the whole daemon: startup, readiness, a step
// triggered over MCP, and the shutdown that a SIGTERM starts.
func TestRun_ServesUntilSignal(t *testing.T) {
	restoreDaemonLogger(t)
	allowSelfSIGTERM(t)
	database := newDaemonDB(t, nil)
	addr, metricsAddr := unusedWiringAddr(t), unusedWiringAddr(t)
	// A job with a bad step must not keep the daemon from starting.
	path := writeDaemonConfig(t, `
server: {mcpAddr: "`+addr+`"}
database: {dsn: "`+database.dsn+`"}
telemetry: {metricsAddr: "`+metricsAddr+`"}
scheduler:
  timezone: UTC
  jobs:
    - {name: broken, schedule: "0 0 0 1 1 *", step: no.such.step}
    - {name: yearly, schedule: "0 0 0 1 1 *", step: pipeline.cluster}
`)
	done := make(chan int, 1)
	go func() { done <- run([]string{"-config", path}) }()

	if code, body := pollDaemon(t, "http://"+addr+"/readyz", done); code != http.StatusOK || !strings.Contains(body, `"postgres":"ok"`) {
		t.Errorf("/readyz = %d %s, want 200 with postgres ok", code, body)
	}
	// Any answer will do: without an OTel endpoint there are no metrics to serve.
	pollDaemon(t, "http://"+metricsAddr+"/metrics", done)
	if answer := triggerStepOverMCP(t, addr, "no.such.step"); !strings.Contains(answer, "step not registered") {
		t.Errorf("unknown step was accepted: %s", answer)
	}
	if answer := triggerStepOverMCP(t, addr, "pipeline.cluster"); strings.Contains(answer, "isError") {
		t.Errorf("pipeline.cluster was refused: %s", answer)
	}
	database.waitForStatement(t, "cluster_id IS NULL")

	sendSelfSIGTERM(t)
	if code := waitForExitCode(t, done); code != 0 {
		t.Errorf("exit code = %d, want 0 after a requested stop", code)
	}
	for _, stopped := range []string{addr, metricsAddr} {
		if conn, err := net.Dial("tcp", stopped); err == nil {
			conn.Close()
			t.Errorf("%s still accepts connections after shutdown", stopped)
		}
	}
	closed := make(chan struct{})
	go func() { database.conns.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(daemonTestTimeout):
		t.Error("database connections are still open after shutdown")
	}
}

func TestRun_StartupFailures(t *testing.T) {
	restoreDaemonLogger(t)
	denied := newDaemonDB(t, func(sql string) (daemonReply, bool) {
		return daemonReply{fails: true}, strings.Contains(sql, "CREATE TABLE IF NOT EXISTS schema_migrations")
	})
	for name, path := range map[string]string{
		"no config file":    filepath.Join(t.TempDir(), "missing.yaml"),
		"bad dsn":           writeDaemonConfig(t, `database: {dsn: "postgres://host:notaport/db"}`),
		"migrations denied": writeDaemonConfig(t, `database: {dsn: "`+denied.dsn+`"}`),
	} {
		t.Run(name, func(t *testing.T) {
			if code := run([]string{"-config", path}); code != 1 {
				t.Errorf("run = %d, want 1", code)
			}
			if code := runTradesBackfill([]string{"-config", path}); code != 1 {
				t.Errorf("runTradesBackfill = %d, want 1", code)
			}
		})
	}
}

// A SIGTERM during a slow startup statement is a requested stop. The statement
// here never ends by itself, so the signal has to cancel it.
func TestRun_SignalDuringMigrations(t *testing.T) {
	restoreDaemonLogger(t)
	allowSelfSIGTERM(t)
	var database *daemonDB
	database = newDaemonDB(t, func(sql string) (daemonReply, bool) {
		if !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS schema_migrations") {
			return daemonReply{}, false
		}
		sendSelfSIGTERM(t)
		<-database.canceled
		return daemonReply{fails: true}, true
	})
	path := writeDaemonConfig(t, `database: {dsn: "`+database.dsn+`"}`)
	done := make(chan int, 1)
	go func() { done <- run([]string{"-config", path}) }()
	if code := waitForExitCode(t, done); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

func TestSubcommandHelpExitsCleanly(t *testing.T) {
	for name, command := range map[string]func([]string) int{
		"daemon": run, "health": runHealthCheck, "backfill-trades": runTradesBackfill,
	} {
		if code := command([]string{"-h"}); code != 0 {
			t.Errorf("%s -h = %d, want 0", name, code)
		}
	}
}

func TestRunHealthCheck_Unreachable(t *testing.T) {
	for _, addr := range []string{unusedWiringAddr(t), "bad host"} {
		if code := runHealthCheck([]string{"-addr", addr}); code != 1 {
			t.Errorf("runHealthCheck(%q) = %d, want 1", addr, code)
		}
	}
}

func TestEvergreenPatterns_SkipsEmpty(t *testing.T) {
	got := evergreenPatterns([]config.EvergreenPattern{{Pattern: "/tracker/"}, {Reason: "no pattern"}, {Pattern: "/live/"}})
	// An empty pattern is a substring of every URL and would hide all news.
	if want := []string{"/tracker/", "/live/"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// metricsFailureHandler reports the log record of a failed metrics server.
type metricsFailureHandler struct {
	slog.Handler
	failed chan struct{}
}

func (h metricsFailureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h metricsFailureHandler) Handle(_ context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler's signature
	if record.Level == slog.LevelError && record.Message == "metrics server" {
		close(h.failed)
	}
	return nil
}

// Metrics are optional: when their address is taken the daemon goes on serving.
func TestServeAndWait_SurvivesMetricsBindFailure(t *testing.T) {
	restoreDaemonLogger(t)
	failed := make(chan struct{})
	slog.SetDefault(slog.New(metricsFailureHandler{Handler: slog.DiscardHandler, failed: failed}))

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer taken.Close()
	sched, err := scheduler.New("UTC")
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	addr := unusedWiringAddr(t)
	server := mcp.New(addr, nil)
	metrics := &http.Server{Addr: taken.Addr().String(), ReadHeaderTimeout: time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- serveAndWait(ctx, server, sched, metrics) }()

	select {
	case <-failed:
	case <-time.After(daemonTestTimeout):
		t.Fatal("the metrics server did not fail on a taken address")
	}
	if code, _ := pollDaemon(t, "http://"+addr+"/healthz", done); code != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", code)
	}
	cancel()
	if code := waitForExitCode(t, done); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// captureBackfillOutput returns what fn prints.
func captureBackfillOutput(t *testing.T, fn func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer file.Close()
	stdout := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = stdout }()
	fn()
	printed, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	return string(printed)
}
