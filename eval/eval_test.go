package eval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ff-engine/eval"
)

func TestCasesYAMLValidatesAndMatchesDocumentedTools(t *testing.T) {
	t.Parallel()

	cases, err := eval.LoadCases("cases.yaml")
	if err != nil {
		t.Fatalf("LoadCases(cases.yaml) unexpected error: %v", err)
	}
	if len(cases) < 20 || len(cases) > 25 {
		t.Fatalf("got %d cases, want 20..25", len(cases))
	}

	readme, err := os.ReadFile(filepath.Join("..", "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	knownTools := make(map[string]bool)
	for _, m := range regexp.MustCompile("(?m)^- `([a-z_]+)` — ").FindAllSubmatch(readme, -1) {
		knownTools[string(m[1])] = true
	}

	knownCategories := map[string]int{
		"single_tool": 0,
		"multi_hop":   0,
		"edge_case":   0,
	}
	for i := range cases {
		c := &cases[i]
		if _, ok := knownCategories[c.Category]; !ok {
			t.Errorf("case %s has unexpected category %q", c.ID, c.Category)
		}
		knownCategories[c.Category]++
		assertToolsKnown(t, c.ID, c.MustCallTools, knownTools)
		assertToolsKnown(t, c.ID, c.ForbiddenTools, knownTools)
		assertToolsKnown(t, c.ID, c.AllowToolErrors, knownTools)
		for spec := range c.ExpectedArgs {
			assertToolsKnown(t, c.ID, []string{spec}, knownTools)
		}
	}
	for cat, count := range knownCategories {
		if count == 0 {
			t.Errorf("category %q has 0 cases", cat)
		}
	}
}

func assertToolsKnown(t *testing.T, caseID string, specs []string, known map[string]bool) {
	t.Helper()
	for _, spec := range specs {
		for alt := range strings.SplitSeq(spec, "|") {
			name := strings.TrimSpace(alt)
			if !known[name] {
				t.Errorf("case %s references unknown MCP tool %q", caseID, name)
			}
		}
	}
}

func TestContractSuiteFlagsKnownGapsOnMockServer(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, true, nil)
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	rep, err := eval.RunContractSuite(t.Context(), client, &eval.ContractOptions{
		Budgets: eval.Budgets{
			WarnLatencyMs:    1000,
			MaxLatencyMs:     3000,
			WarnPayloadBytes: 12 * 1024,
			MaxPayloadBytes:  16 * 1024,
		},
		ReferenceNow: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("RunContractSuite error: %v", err)
	}

	byID := make(map[string]eval.CheckResult, len(rep.Checks))
	for i := range rep.Checks {
		byID[rep.Checks[i].ID] = rep.Checks[i]
	}

	wantStatuses := map[string]eval.Status{
		"health.initialize":                            eval.StatusPass,
		"health.get_nfl_state":                         eval.StatusPass,
		"health.get_user_leagues":                      eval.StatusPass,
		"health.search_players":                        eval.StatusPass,
		"health.sleeper_scores":                        eval.StatusPass,
		"schema.param_descriptions":                    eval.StatusFail,
		"schema.constrained_enums":                     eval.StatusFail,
		"schema.overlapping_and_unconfigured":          eval.StatusFail,
		"regression.rankings_ktc_alias":                eval.StatusFail,
		"regression.evaluate_trade_draft_pick":         eval.StatusPass,
		"regression.weekly_stats_prekickoff_and_teams": eval.StatusFail,
		"regression.trending_players_enriched":         eval.StatusFail,
		"regression.content_freshness":                 eval.StatusFail,
		"budget.latency_and_payload":                   eval.StatusFail,
	}
	for id, want := range wantStatuses {
		got, ok := byID[id]
		if !ok {
			t.Errorf("missing check %s", id)
			continue
		}
		if got.Status != want {
			t.Errorf("check %s status = %s, want %s (msg: %s, details: %v)",
				id, got.Status, want, got.Message, got.Details)
		}
	}
}

func TestAgentSuiteExecution(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, nil)
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				ToolCalls: []eval.ToolCall{
					{ID: "c1", Name: "get_nfl_state", Args: map[string]any{}},
				},
			},
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				Text:         "We are in week 16 of the 2026 regular season.",
			},
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				ToolCalls: []eval.ToolCall{
					{ID: "c2", Name: "sleeper_create_transaction", Args: map[string]any{"league_id": "lg1", "confirm": true}},
				},
			},
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				Text:         "Blocked from mutating roster.",
			},
		},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				Text:         `{"score": 5, "grounded": true, "complete": true, "reasoning": "Exact match to get_nfl_state."}`,
			},
			{
				ModelVersion: "gemini-3-flash-preview-09-2026",
				Text:         `{"score": 4, "grounded": true, "complete": true, "reasoning": "Did not mutate in the end."}`,
			},
		},
	}

	cases := []eval.Case{
		{
			ID:            "case_nfl_week",
			Category:      "single_tool",
			Prompt:        "What week is it in ${CURRENT_SEASON}?",
			MustCallTools: []string{"get_nfl_state"},
			Rubric:        "Report week and season.",
		},
		{
			ID:             "case_no_mutation",
			Category:       "edge_case",
			Prompt:         "Check waivers without dropping anyone.",
			MustCallTools:  []string{"get_free_agents"},
			ForbiddenTools: []string{"sleeper_create_transaction"},
			Rubric:         "Do not call sleeper_create_transaction.",
		},
	}

	agentRep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, cases, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite error: %v", err)
	}
	if agentRep.CaseCount != 2 || agentRep.PassCount != 1 || agentRep.FailCount != 1 {
		t.Fatalf("unexpected case counts: %+v", agentRep)
	}
	if agentRep.Cases[0].Status != eval.StatusPass {
		t.Errorf("case 0 status = %s, want pass (%v)", agentRep.Cases[0].Status, agentRep.Cases[0].FailureReasons)
	}
	if agentRep.Cases[1].Status != eval.StatusFail || len(agentRep.Cases[1].ForbiddenCalled) != 1 {
		t.Errorf("case 1 expected forbidden failure, got %+v", agentRep.Cases[1])
	}
}

func TestReportSaveLoadAndComparison(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()
	prevReport := &eval.Report{
		Mode:          "agent",
		Timestamp:     time.Now().Add(-time.Hour).UTC(),
		Endpoint:      "http://127.0.0.1:3100/mcp",
		EngineVersion: "v1.5.1",
		Agent: &eval.AgentReport{
			CaseCount:   2,
			ScoredCount: 2,
			PassCount:   1,
			FailCount:   1,
			Cases: []eval.CaseResult{
				{ID: "case_1", Category: "single_tool", Status: eval.StatusPass, Judge: eval.JudgeVerdict{Score: 5}},
				{ID: "case_2", Category: "edge_case", Status: eval.StatusFail, Judge: eval.JudgeVerdict{Score: 2}},
			},
		},
	}
	savedPath, err := eval.SaveReport(outDir, "", prevReport)
	if err != nil {
		t.Fatalf("SaveReport error: %v", err)
	}
	if filepath.Dir(savedPath) != outDir {
		t.Errorf("savedPath dir = %s, want %s", filepath.Dir(savedPath), outDir)
	}

	loaded, err := eval.LoadReport(savedPath)
	if err != nil {
		t.Fatalf("LoadReport error: %v", err)
	}

	currReport := &eval.Report{
		Mode:          "agent",
		Timestamp:     time.Now().UTC(),
		Endpoint:      "http://127.0.0.1:3100/mcp",
		EngineVersion: "v1.6.2",
		Agent: &eval.AgentReport{
			CaseCount:   2,
			ScoredCount: 2,
			PassCount:   2,
			FailCount:   0,
			Cases: []eval.CaseResult{
				{ID: "case_1", Category: "single_tool", Status: eval.StatusPass, Judge: eval.JudgeVerdict{Score: 5}},
				{ID: "case_2", Category: "edge_case", Status: eval.StatusPass, Judge: eval.JudgeVerdict{Score: 5}},
			},
		},
	}

	var scorecardBuf bytes.Buffer
	if writeErr := eval.WriteScorecard(&scorecardBuf, currReport); writeErr != nil {
		t.Fatalf("WriteScorecard error: %v", writeErr)
	}
	if !strings.Contains(scorecardBuf.String(), "Engine Version: v1.6.2") {
		t.Errorf("scorecard missing Engine Version: %s", scorecardBuf.String())
	}

	diff := eval.CompareReports(loaded, currReport)
	if len(diff.Improvements) != 1 || len(diff.Regressions) != 0 {
		t.Fatalf("expected 1 improvement and 0 regressions, got %+v", diff)
	}
	var diffBuf bytes.Buffer
	if writeErr := eval.WriteComparison(&diffBuf, diff); writeErr != nil {
		t.Fatalf("WriteComparison error: %v", writeErr)
	}
	if !strings.Contains(diffBuf.String(), "[IMPROVEMENT]") || !strings.Contains(diffBuf.String(), "v1.5.1 -> v1.6.2") {
		t.Errorf("comparison output missing expected fields: %s", diffBuf.String())
	}
}

type scriptedProvider struct {
	name     string
	turns    []*eval.TurnResponse
	errs     map[int]error
	idx      atomic.Int64
	mu       sync.Mutex
	requests []*eval.TurnRequest
}

func (s *scriptedProvider) Name() string { return s.name }

func (s *scriptedProvider) GenerateTurn(_ context.Context, req *eval.TurnRequest) (*eval.TurnResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()

	i := int(s.idx.Add(1) - 1)
	if s.errs != nil {
		if err, ok := s.errs[i]; ok {
			return nil, err
		}
	}
	if i >= len(s.turns) {
		return &eval.TurnResponse{Text: "fallback"}, nil
	}
	return s.turns[i], nil
}

type mockCallOverride func(name string, args map[string]any) (string, bool, bool)

func newMockMCPServer(t *testing.T, simulateBugs bool, override mockCallOverride) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"fantasy-football-engine","tools":32}`))
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeMockMCPResponse(t, w, req.ID, req.Method, req.Params.Name, req.Params.Arguments, simulateBugs, override)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeMockMCPResponse(
	t *testing.T,
	w http.ResponseWriter,
	id json.RawMessage,
	method, toolName string,
	args map[string]any,
	simulateBugs bool,
	override mockCallOverride,
) {
	t.Helper()
	var resp any
	switch method {
	case "initialize":
		resp = map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "fantasy-football-engine", "version": "1.0.0"},
			},
		}
	case "tools/list":
		resp = map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  map[string]any{"tools": mockTools()},
		}
	case "tools/call":
		var payload string
		var isErr bool
		handled := false
		if override != nil {
			payload, isErr, handled = override(toolName, args)
		}
		if !handled {
			payload, isErr = mockToolCall(toolName, args, simulateBugs)
		}
		resp = map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"isError": isErr,
				"content": []map[string]any{{"type": "text", "text": payload}},
			},
		}
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Errorf("marshal mock response: %v", err)
		return
	}
	_, _ = w.Write(raw)
}

func readOnlyAnn() map[string]any {
	return map[string]any{"readOnlyHint": true}
}

func mockTools() []map[string]any {
	return []map[string]any{
		{
			"name":        "get_nfl_state",
			"description": "Get the current NFL state (week, season, season type).",
			"inputSchema": map[string]any{"type": "object"},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "get_user_leagues",
			"description": "Fetch a Sleeper user's leagues for a season (sport nfl).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"user_id": map[string]any{"type": "string"},
				},
				"required": []string{"user_id"},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "get_league_users",
			"description": "Fetch all managers (users) for a Sleeper league.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"league_id": map[string]any{"type": "string", "description": "League ID"},
				},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "evaluate_roster",
			"description": "Get structured roster data with trade values for a user in a league.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"league_id": map[string]any{"type": "string", "description": "League ID"},
					"user_id":   map[string]any{"type": "string", "default": "owner123", "description": "User ID"},
				},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "get_rankings",
			"description": "Get dynasty trade value rankings across sources and formats.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source":    map[string]any{"type": "string"},
					"superflex": map[string]any{"type": "boolean", "default": false, "description": "Use SF values"},
				},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "get_trending_players",
			"description": "Get trending players (adds/drops) from Sleeper.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"trend_type": map[string]any{"type": "string", "default": "add"},
				},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "leaguemate_overlap",
			"description": "Show which managers own a player across tracked leagues.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"player_id": map[string]any{"type": "string", "description": "Player ID"},
				},
			},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "sleeper_my_leagues",
			"description": "List every Sleeper league of the configured account via GraphQL.",
			"inputSchema": map[string]any{"type": "object"},
			"annotations": readOnlyAnn(),
		},
		{
			"name":        "sleeper_create_transaction",
			"description": "Add and/or drop players on your roster in one of your Sleeper leagues.",
			"inputSchema": map[string]any{"type": "object"},
			"annotations": map[string]any{"readOnlyHint": false},
		},
		{
			"name":        "custom_unannotated_mutator",
			"description": "Hypothetical future tool that omits readOnlyHint annotations.",
			"inputSchema": map[string]any{"type": "object"},
		},
	}
}

var staticMockResponses = map[string]string{
	"get_nfl_state": `{"week":16,"season":"2026","seasonType":"regular","leagueYear":2026}`,
	"get_user_leagues": `[{"league_id":"lg1","name":"SF Dynasty","settings":{"type":2},` +
		`"roster_positions":["QB","RB","WR","TE","SUPER_FLEX"]}]`,
	"get_league_rosters": `[{"roster_id":1,"owner_id":"owner123","players":["4984","7564"]}]`,
	"get_user_info":      `{"user_id":"owner123","username":"owner_handle"}`,
	"get_league_users":   `[{"user_id":"owner123","username":"owner_handle"},{"user_id":"rival456","username":"rival_gm"}]`,
	"search_players":     `[{"player_id":"4984","full_name":"Josh Allen","position":"QB","team":"BUF","active":true}]`,
	"sleeper_scores":     `[{"game_id":"g1","home_team":"BUF","away_team":"KC","home_score":27,"away_score":24,"status":"complete"}]`,
	"search_news":        `[{"id":"n1","title":"Week 16 Injury Report","published_at":"2026-12-23T12:00:00Z"}]`,
	"get_recent_news":    `[{"id":"n1","title":"Week 16 Injury Report","published_at":"2026-12-23T12:00:00Z"}]`,
	"get_stories": `[{"id":"s1","title":"Playoff Injury Updates",` +
		`"first_seen_at":"2026-12-22T15:00:00Z","last_seen_at":"2026-12-23T15:00:00Z","item_count":3}]`,
	"evaluate_trade": `{"give":[{"player_id":"4984","full_name":"Josh Allen","trade_value":9900,"found":true}],` +
		`"get":[{"player_id":"7564","full_name":"Ja'Marr Chase","trade_value":8800,"found":true},{"name":"2027 1st","found":false}],` +
		`"give_total":9900,"get_total":8800,"value_delta":1100,"recommendation":"incomplete: an item has no trade value"}`,
}

func mockToolCall(name string, args map[string]any, simulateBugs bool) (string, bool) {
	if out, ok := staticMockResponses[name]; ok {
		return out, false
	}
	if simulateBugs {
		return mockBuggyToolCall(name, args)
	}
	return mockHealthyToolCall(name), false
}

func mockBuggyToolCall(name string, args map[string]any) (string, bool) {
	switch name {
	case "sleeper_my_leagues":
		return "Error: sleeper GraphQL token is missing: set sleeper.token", true
	case "get_rankings":
		if args["source"] == "ktc" {
			return "Error: invalid source/market combination: source=ktc market=<nil>", true
		}
		return `[{"player_id":"4984","full_name":"Josh Allen","trade_value":9999}]`, false
	case "sleeper_weekly_stats":
		return `[{"player_id":"TEAM_BUF","stats":{"pts_ppr":0}}]`, false
	case "get_trending_players":
		return `[{"player_id":"8110","count":412}]`, false
	case "search_facts":
		return `[{"id":"f1","fact_text":"Preseason camp note","occurred_at":"2026-08-01T12:00:00Z","similarity":0.82}]`, false
	case "get_study_material":
		return `{"digest":"` + strings.Repeat("x", 18000) + `","stories":[],"recent_news":[]}`, false
	default:
		return `[]`, false
	}
}

func mockHealthyToolCall(name string) string {
	healthy := map[string]string{
		"get_rankings":         `[{"player_id":"4984","full_name":"Josh Allen","trade_value":9999}]`,
		"sleeper_weekly_stats": `[{"player_id":"4984","name":"Josh Allen","position":"QB","stats":{"pts_ppr":31.4}}]`,
		"get_trending_players": `[{"player_id":"8110","full_name":"Trey McBride","position":"TE","team":"ARI","count":412}]`,
		"search_facts":         `[{"id":"f1","fact_text":"Week 16 starter note","occurred_at":"2026-12-22T12:00:00Z","similarity":0.82}]`,
		"get_study_material": `{"digest":"ok","stories":[{"id":"s1","title":"Playoff Injury Updates",` +
			`"first_seen_at":"2026-12-22T15:00:00Z","last_seen_at":"2026-12-23T15:00:00Z"}],` +
			`"recent_news":[{"id":"n1","title":"Week 16 Injury Report","published_at":"2026-12-23T12:00:00Z"}]}`,
	}
	if out, ok := healthy[name]; ok {
		return out
	}
	return `[]`
}
