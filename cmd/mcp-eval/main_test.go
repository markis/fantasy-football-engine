package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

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
	t.Setenv("GEMINI_API_KEY", "")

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
