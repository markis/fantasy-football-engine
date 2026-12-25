package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ff-engine/eval"
)

// clearEvalEnv keeps the caller's own eval settings out of a test.
func clearEvalEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"GEMINI_API_KEY", "AGENT_GATEWAY_URL", "AGENT_GATEWAY_API_KEY", "AGENT_GATEWAY_HEADERS", "AGENT_GATEWAY_MODEL",
		"EVAL_PROVIDER", "EVAL_MODEL", "EVAL_JUDGE_PROVIDER", "EVAL_JUDGE_MODEL", "EVAL_USER_ID", "SLEEPER_USER_ID",
	} {
		t.Setenv(name, "")
	}
}

// newMockMCP serves one read-only tool. onCall, if set, runs before each tools/call is answered.
func newMockMCP(t *testing.T, onCall func(*http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"result":{"protocolVersion":"2025-03-26","serverInfo":{"name":"ff","version":"1.0.0"}}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"result":{"tools":[{"name":"get_nfl_state","description":"Get the current NFL state (week, season).",` +
				`"inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}}`))
		default:
			if onCall != nil {
				onCall(r)
			}
			_, _ = w.Write([]byte(`{"result":{"content":[{"type":"text","text":"{\"week\":16,\"season\":\"2026\",\"seasonType\":\"regular\"}"}]}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The flag package prints defaults in its usage text, so nothing secret may be one.
func TestCLIUsageHidesGatewaySecrets(t *testing.T) {
	clearEvalEnv(t)
	t.Setenv("AGENT_GATEWAY_API_KEY", "key-SECRET")
	t.Setenv("AGENT_GATEWAY_HEADERS", "X-Api-Key=header-SECRET")
	t.Setenv("AGENT_GATEWAY_URL", "https://user:url-SECRET@gw.example.com")

	for _, arg := range []string{"-h", "--mistyped"} {
		var stdout, stderr bytes.Buffer
		run([]string{arg}, &stdout, &stderr)
		if !strings.Contains(stderr.String(), "-gateway-api-key") || strings.Contains(stdout.String()+stderr.String(), "SECRET") {
			t.Errorf("run(%s) must print the usage without secrets, got:\n%s", arg, stderr.String())
		}
	}
}

// The gateway settings must still reach the provider when they come from the environment.
func TestCLIGatewaySettingsFromEnvironment(t *testing.T) {
	clearEvalEnv(t)
	var got http.Header
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":5,\"grounded\":true,\"complete\":true}"}}]}`))
	}))
	t.Cleanup(gw.Close)
	t.Setenv("AGENT_GATEWAY_URL", gw.URL)
	t.Setenv("AGENT_GATEWAY_API_KEY", "gw-key")
	t.Setenv("AGENT_GATEWAY_HEADERS", "X-Tenant=ff")
	t.Setenv("AGENT_GATEWAY_MODEL", "m")

	var stdout, stderr bytes.Buffer
	if code := run([]string{
		"--mode=agent", "--endpoint=" + newMockMCP(t, nil).URL, "--cases=../../eval/cases.yaml", "--case=single_nfl_current_week", "--no-save",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("run = %d, stderr=%s", code, stderr.String())
	}
	if got.Get("Authorization") != "Bearer gw-key" || got.Get("X-Tenant") != "ff" {
		t.Errorf("gateway request headers = %v, want the key and the custom header", got)
	}
}

// --gateway-url names the provider. AGENT_GATEWAY_URL alone still yields to GEMINI_API_KEY, as documented.
func TestCLIExplicitGatewayURLSelectsAgentGateway(t *testing.T) {
	const noModel = "missing model name for Agent Gateway"
	for _, tc := range []struct {
		name        string
		env         string
		args        []string
		wantGateway bool
	}{
		{name: "flag", args: []string{"--gateway-url=http://gw.example.com"}, wantGateway: true},
		{name: "environment", env: "http://gw.example.com"},
		{name: "flag for the judge", args: []string{"--gateway-url=http://gw.example.com", "--judge-provider=agentgateway", "--judge-model=j"}},
		{name: "explicit provider", args: []string{"--gateway-url=http://gw.example.com", "--provider=gemini"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEvalEnv(t)
			t.Setenv("GEMINI_API_KEY", "dummy")
			t.Setenv("AGENT_GATEWAY_URL", tc.env)
			// No gateway model is set, so choosing the gateway for the agent fails the preflight with noModel, and
			// choosing Gemini gets as far as the case filter.
			args := append([]string{"--mode=agent", "--cases=../../eval/cases.yaml", "--case=nonexistent_case", "--no-save"}, tc.args...)
			var stdout, stderr bytes.Buffer
			if code := run(args, &stdout, &stderr); code != 1 {
				t.Fatalf("run = %d, want 1 (stderr=%s)", code, stderr.String())
			}
			if got := strings.Contains(stderr.String(), noModel); got != tc.wantGateway {
				t.Errorf("agent runs on the gateway = %v, want %v (stderr=%s)", got, tc.wantGateway, stderr.String())
			}
		})
	}
}

// A mistyped --compare path must fail before the run, not after it has been paid for.
func TestCLIBadBaselineFailsBeforeTheRun(t *testing.T) {
	clearEvalEnv(t)
	broken := filepath.Join(t.TempDir(), "broken.json")
	if err := os.WriteFile(broken, []byte(`{"version":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := newMockMCP(t, func(*http.Request) { calls.Add(1) })
	for _, path := range []string{filepath.Join(t.TempDir(), "missing.json"), broken} {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--mode=contract", "--endpoint=" + srv.URL, "--compare=" + path, "--no-save"}, &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "--compare") || calls.Load() != 0 {
			t.Errorf("run(--compare=%s) = %d after %d tool calls, want 1 after none (stderr=%s)", path, code, calls.Load(), stderr.String())
		}
	}
}

// errWriter fails like a closed pipe.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestCLISavesReportBeforePrinting(t *testing.T) {
	clearEvalEnv(t)
	out := filepath.Join(t.TempDir(), "report.json")
	var stderr bytes.Buffer
	if code := run([]string{"--endpoint=" + newMockMCP(t, nil).URL, "--out=" + out}, errWriter{}, &stderr); code != 1 {
		t.Errorf("run = %d, want 1 when the scorecard can't be printed", code)
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("the finished run was not saved: %v", err)
	}
}

// interrupt sends Ctrl-C to the test process and waits until run() has dropped the request in flight.
func interrupt(r *http.Request) {
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
}

// Ctrl-C must neither look like a finished run nor replace a baseline. Tests that interrupt may not run in parallel: the
// signal reaches every run() that is active in the process.
func TestCLIInterruptedRunFailsAndKeepsBaseline(t *testing.T) {
	const baseline = `{"version":"1.0"}`
	for _, mode := range []string{"contract", "agent", "all"} {
		t.Run(mode, func(t *testing.T) {
			clearEvalEnv(t)
			t.Setenv("GEMINI_API_KEY", "dummy")
			dir := t.TempDir()
			out := filepath.Join(dir, "baseline.json")
			if err := os.WriteFile(out, []byte(baseline), 0o600); err != nil {
				t.Fatal(err)
			}
			srv := newMockMCP(t, interrupt)
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"--mode=" + mode, "--endpoint=" + srv.URL, "--cases=../../eval/cases.yaml", "--case=single_nfl_current_week",
				"--gemini-url=" + srv.URL, "--out=" + out, "--out-dir=" + dir,
			}, &stdout, &stderr)
			if code == 0 || !strings.Contains(stderr.String(), "interrupted") {
				t.Errorf("run = %d, stderr=%q; want a failure that says interrupted", code, stderr.String())
			}
			if got, err := os.ReadFile(out); err != nil || string(got) != baseline {
				t.Errorf("--out was replaced: %s (err=%v)", got, err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Errorf("no case finished, but a report was saved: %v (err=%v)", entries, err)
			}
		})
	}
}

// The cases that finished before Ctrl-C have been paid for: keep them, but not in place of --out.
func TestCLIInterruptedAgentRunSavesFinishedCases(t *testing.T) {
	clearEvalEnv(t)
	var turns atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if turns.Add(1) > 2 { // the first case takes one agent and one judge turn
			interrupt(r)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":5,\"grounded\":true,\"complete\":true}"}}]}`))
	}))
	t.Cleanup(gw.Close)

	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "baseline.json")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"--mode=agent", "--endpoint=" + newMockMCP(t, nil).URL, "--cases=../../eval/cases.yaml", "--case=single_",
		"--gateway-url=" + gw.URL, "--model=m", "--out=" + out, "--out-dir=" + dir,
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "interrupted after 1 of 8 cases") {
		t.Errorf("run = %d, stderr=%q; want 1 and the number of finished cases", code, stderr.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("an incomplete report was written to --out (err=%v)", err)
	}
	saved, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("saved reports = %v (err=%v), want one", saved, err)
	}
	rep, err := eval.LoadReport(saved[0])
	if err != nil || rep.Agent == nil || rep.Agent.CaseCount != 1 || rep.Agent.ErrorCount != 0 {
		t.Errorf("saved report = %+v (err=%v), want only the finished case", rep, err)
	}
}

func TestCLIFlagsAndHelp(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(-h) = %d, want 0", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--mode=bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run(--mode=bogus) = %d, want 2", code)
	}
}

func TestCLIContractRunSavesReportWithEngineVersion(t *testing.T) {
	t.Parallel()

	toolsResp := `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"get_nfl_state",` +
		`"description":"Get the current NFL state (week, season, season type).",` +
		`"inputSchema":{"type":"object"}}]}}`
	callResp := `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text",` +
		`"text":"{\"week\":1,\"season\":\"2026\",\"seasonType\":\"regular\"}"}]}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(
				`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","serverInfo":{"name":"ff","version":"1.0.0"}}}`))
		case "tools/list":
			_, _ = w.Write([]byte(toolsResp))
		default:
			_, _ = w.Write([]byte(callResp))
		}
	}))
	t.Cleanup(srv.Close)

	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"--mode=contract",
		"--endpoint=" + srv.URL,
		"--engine-version=v1.5.1",
		"--out-dir=" + outDir,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(contract) = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Engine Version: v1.5.1") {
		t.Errorf("expected Engine Version: v1.5.1 in stdout, got: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "Saved JSON report:") {
		t.Errorf("expected saved report path in stdout, got: %s", stdout.String())
	}
}

// Findings 13 & 14: --mode=all fails fast before hitting MCP when GEMINI_API_KEY is unset
// or when --case matches zero cases; and if Layer 1 completes before Layer 2 fails,
// Layer 1's report is still printed and saved.
func TestCLIModeAllPreflightAndPartialSave(t *testing.T) {
	clearEvalEnv(t)

	var mcpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mcpHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"--mode=all",
		"--endpoint=" + srv.URL,
		"--cases=../../eval/cases.yaml",
		"--no-save",
	}, &stdout, &stderr)
	if code != 1 || mcpHits.Load() != 0 {
		t.Fatalf("expected immediate preflight failure (code=%d, mcpHits=%d, stderr=%s)",
			code, mcpHits.Load(), stderr.String())
	}

	// With GEMINI_API_KEY set, an unmatched --case filter also fails fast before hitting MCP.
	t.Setenv("GEMINI_API_KEY", "dummy-key")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"--mode=agent",
		"--endpoint=" + srv.URL,
		"--cases=../../eval/cases.yaml",
		"--case=nonexistent_case_id_xyz",
		"--no-save",
	}, &stdout, &stderr)
	if code != 1 || mcpHits.Load() != 0 {
		t.Fatalf("expected unmatched --case preflight failure (code=%d, mcpHits=%d, stderr=%s)",
			code, mcpHits.Load(), stderr.String())
	}

	// Simulate Layer 1 succeeding and MCP dropping before Layer 2 starts: verify contract JSON is still saved.
	var rpcCount atomic.Int32
	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		n := rpcCount.Add(1)
		// Fail once Layer 2 starts its DiscoverContext initialize (after Layer 1's ~15 calls).
		if req.Method == "initialize" && n > 1 {
			http.Error(w, "gateway down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(
				`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","serverInfo":{"name":"ff","version":"1.0.0"}}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"get_nfl_state",` +
				`"description":"Get the current NFL state (week, season, season type).","inputSchema":{"type":"object"}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text",` +
				`"text":"{\"week\":1,\"season\":\"2026\",\"seasonType\":\"regular\"}"}]}}`))
		}
	}))
	t.Cleanup(flakySrv.Close)

	outDir := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"--mode=all",
		"--endpoint=" + flakySrv.URL,
		"--cases=../../eval/cases.yaml",
		"--case=single_nfl_current_week",
		"--out-dir=" + outDir,
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on Layer 2 runtime failure, got %d", code)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected partial contract report saved in %s, got entries=%v err=%v", outDir, entries, err)
	}
}

func TestCLIAgentGatewayAutoSelectAndJudgeFlags(t *testing.T) {
	// Auto-selects agentgateway when AGENT_GATEWAY_URL is set and GEMINI_API_KEY is unset.
	clearEvalEnv(t)

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(
				`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","serverInfo":{"name":"ff","version":"1.0.0"}}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"get_nfl_state",` +
				`"description":"Get the current NFL state (week, season, season type).",` +
				`"inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text",` +
				`"text":"{\"week\":16,\"season\":\"2026\",\"seasonType\":\"regular\"}"}]}}`))
		}
	}))
	t.Cleanup(mcpSrv.Close)

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string           `json:"model"`
			Tools    []any            `json:"tools"`
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if len(body.Tools) > 0 && !strings.Contains(body.Model, "judge") {
			hasToolMsg := false
			for _, m := range body.Messages {
				if m["role"] == "tool" {
					hasToolMsg = true
				}
			}
			if !hasToolMsg {
				_, _ = w.Write([]byte(`{
					"model": "` + body.Model + `",
					"choices": [{"message": {"role": "assistant", "tool_calls": [
						{"id": "c1", "type": "function", "function": {"name": "get_nfl_state", "arguments": "{}"}}
					]}}],
					"usage": {"prompt_tokens": 50, "completion_tokens": 10, "total_tokens": 60}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"model": "` + body.Model + `",
				"choices": [{"message": {"role": "assistant", "content": "We are in regular season week 16 of 2026."}}],
				"usage": {"prompt_tokens": 80, "completion_tokens": 15, "total_tokens": 95}
			}`))
			return
		}
		judgeJSON := `{\"score\":5,\"grounded\":true,\"complete\":true,\"reasoning\":\"Grounded.\"}`
		_, _ = w.Write([]byte(`{
			"model": "` + body.Model + `",
			"choices": [{"message": {"role": "assistant", "content": "` + judgeJSON + `"}}],
			"usage": {"prompt_tokens": 120, "completion_tokens": 20, "total_tokens": 140}
		}`))
	}))
	t.Cleanup(gwSrv.Close)

	t.Setenv("AGENT_GATEWAY_URL", gwSrv.URL)

	// Missing --model / AGENT_GATEWAY_MODEL fails fast on agentgateway.
	var stdout, stderr bytes.Buffer
	if code := run([]string{
		"--mode=agent",
		"--endpoint=" + mcpSrv.URL,
		"--cases=../../eval/cases.yaml",
		"--case=single_nfl_current_week",
		"--no-save",
	}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "AGENT_GATEWAY_MODEL") {
		t.Fatalf("expected missing model failure, got code=%d stderr=%s", code, stderr.String())
	}

	// Run with candidate model + fixed judge model and verify JSON report metadata + --compare.
	outDir := t.TempDir()
	baseFile := outDir + "/baseline.json"
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{
		"--mode=agent",
		"--endpoint=" + mcpSrv.URL,
		"--cases=../../eval/cases.yaml",
		"--case=single_nfl_current_week",
		"--model=claude-sonnet-4-5",
		"--judge-model=gpt-4o-judge",
		"--out=" + baseFile,
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("baseline gateway run failed (code=%d): %s", code, stderr.String())
	}

	compFile := outDir + "/candidate.json"
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{
		"--mode=agent",
		"--endpoint=" + mcpSrv.URL,
		"--cases=../../eval/cases.yaml",
		"--case=single_nfl_current_week",
		"--model=gpt-4o",
		"--judge-model=gpt-4o-judge",
		"--compare=" + baseFile,
		"--out=" + compFile,
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("candidate gateway run failed (code=%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Candidate: agentgateway/claude-sonnet-4-5 -> agentgateway/gpt-4o") {
		t.Errorf("comparison output missing candidate model diff:\n%s", stdout.String())
	}
}

// The flag package stops at the first positional argument, so the flags after it would be lost.
func TestCLIRejectsPositionalArguments(t *testing.T) {
	clearEvalEnv(t)
	var stdout, stderr bytes.Buffer
	code := run([]string{"--endpoint=" + newMockMCP(t, nil).URL, "--no-save", "contract", "--strict"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), `"contract"`) {
		t.Errorf("run = %d, stderr=%q; want 2 and the argument", code, stderr.String())
	}
}

func TestCLIReportHidesEndpointCredentials(t *testing.T) {
	clearEvalEnv(t)
	endpoint := strings.Replace(newMockMCP(t, nil).URL, "http://", "http://user:pw-SECRET@", 1)
	out := filepath.Join(t.TempDir(), "report.json")
	var stdout, stderr bytes.Buffer
	run([]string{"--endpoint=" + endpoint, "--out=" + out}, &stdout, &stderr)
	saved, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String()+stderr.String()+string(saved), "SECRET") {
		t.Errorf("the password was printed or saved:\n%s", stdout.String())
	}
}
