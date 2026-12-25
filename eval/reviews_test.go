package eval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ff-engine/eval"
)

var errSimulated429 = errors.New("429 Too Many Requests")

// Finding 1: Judge receives the full 48 KB tool output rather than truncating at 3,500 chars.
func TestJudgeReceivesFull48KBToolOutput(t *testing.T) {
	t.Parallel()

	bigPrefix := strings.Repeat(`{"username":"filler_manager","total_leagues":2},`, 1050) // ~49 KB
	bigPayload := `{"owners":[` + bigPrefix + `{"username":"tail_owner_48kb","total_leagues":9}]}`

	srv := newMockMCPServer(t, false, func(name string, _ map[string]any) (string, bool, bool) {
		if name == "leaguemate_overlap" {
			return bigPayload, false, true
		}
		return "", false, false
	})
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			{ToolCalls: []eval.ToolCall{{ID: "1", Name: "leaguemate_overlap", Args: map[string]any{"player_id": "4984"}}}},
			{Text: "tail_owner_48kb owns Josh Allen in 9 leagues."},
		},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"Verified tail_owner_48kb in output."}`},
		},
	}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, []eval.Case{{
		ID:            "overlap_48kb",
		Category:      "single_tool",
		Prompt:        "Who owns Josh Allen?",
		MustCallTools: []string{"leaguemate_overlap"},
		Rubric:        "Report tail_owner_48kb.",
	}}, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	if len(judgeLLM.requests) != 1 {
		t.Fatalf("judge requests = %d, want 1", len(judgeLLM.requests))
	}
	judgePrompt := judgeLLM.requests[0].Messages[0].Text
	if !strings.Contains(judgePrompt, "tail_owner_48kb") {
		t.Fatalf("judge prompt truncated before tail_owner_48kb (len=%d)", len(judgePrompt))
	}
	if rep.Cases[0].Status != eval.StatusPass {
		t.Fatalf("status = %s, want pass", rep.Cases[0].Status)
	}
}

// Finding 2: Discovery skips guillotine/empty-roster leagues in favor of populated dynasty leagues,
// and --league-id overrides SuperflexLeagueID too.
func TestLeagueDiscoveryPrefersNonEmptyDynastyAndRespectsOverride(t *testing.T) {
	t.Parallel()

	leaguesJSON := `[` +
		`{"league_id":"guillotine_sf","name":"Guillotine Chopped","settings":{"type":0},"roster_positions":["QB","SUPER_FLEX"]},` +
		`{"league_id":"dynasty_1qb","name":"1QB Dynasty","settings":{"type":2},"roster_positions":["QB","RB","WR"]},` +
		`{"league_id":"dynasty_sf","name":"Active SF Dynasty","settings":{"type":2},"roster_positions":["QB","RB","SUPER_FLEX"]}` +
		`]`

	srv := newMockMCPServer(t, false, func(name string, args map[string]any) (string, bool, bool) {
		switch name {
		case "get_user_leagues":
			return leaguesJSON, false, true
		case "get_league_rosters":
			if args["league_id"] == "guillotine_sf" {
				return `[{"roster_id":1,"owner_id":"owner123","players":[]}]`, false, true
			}
			return `[{"roster_id":1,"owner_id":"owner123","players":["4984","7564"]}]`, false, true
		case "get_league_info":
			return `{"league_id":"explicit_lg","name":"Explicit Override League"}`, false, true
		default:
			return "", false, false
		}
	})
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	disc, _, _, err := eval.DiscoverContext(t.Context(), client, "owner123", "")
	if err != nil {
		t.Fatalf("DiscoverContext: %v", err)
	}
	if disc.LeagueID != "dynasty_1qb" {
		t.Errorf("LeagueID = %q, want dynasty_1qb (skipping empty guillotine)", disc.LeagueID)
	}
	if disc.SuperflexLeagueID != "dynasty_sf" {
		t.Errorf("SuperflexLeagueID = %q, want dynasty_sf (skipping empty guillotine)", disc.SuperflexLeagueID)
	}

	discOverride, _, _, err := eval.DiscoverContext(t.Context(), client, "owner123", "explicit_lg")
	if err != nil {
		t.Fatalf("DiscoverContext(override): %v", err)
	}
	if discOverride.LeagueID != "explicit_lg" || discOverride.SuperflexLeagueID != "explicit_lg" {
		t.Errorf("override failed: LeagueID=%q SuperflexLeagueID=%q, want both explicit_lg",
			discOverride.LeagueID, discOverride.SuperflexLeagueID)
	}
}

// Finding 3 & 12: checkExpectedArgs accepts omitted parameters matching JSON Schema defaults,
// and expandCasePlaceholders expands ${...} inside Rubric before calling the judge.
func TestExpectedArgsSchemaDefaultsAndRubricExpansion(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, nil)
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			{
				ToolCalls: []eval.ToolCall{
					{ID: "1", Name: "get_trending_players", Args: map[string]any{}}, // trend_type omitted -> schema default "add"
					{ID: "2", Name: "get_rankings", Args: map[string]any{}},         // superflex omitted -> schema default false
				},
			},
			{Text: "Trey McBride is trending and Josh Allen leads 1QB for rival_gm."},
		},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"All criteria satisfied."}`},
		},
	}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, []eval.Case{{
		ID:            "defaults_and_rubric",
		Category:      "multi_hop",
		Prompt:        "Check trending adds and 1QB rankings.",
		MustCallTools: []string{"get_trending_players", "get_rankings"},
		ExpectedArgs: map[string]map[string]any{
			"get_trending_players": {"trend_type": "add"},
			"get_rankings":         {"superflex": false},
		},
		Rubric: "Must reference leaguemate ${LEAGUEMATE_USERNAME} in league ${LEAGUE_ID}.",
	}}, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}

	got := rep.Cases[0]
	if len(got.UnmatchedArgs) > 0 || got.Status != eval.StatusPass {
		t.Fatalf("expected schema defaults to match; status=%s unmatched=%v reasons=%v",
			got.Status, got.UnmatchedArgs, got.FailureReasons)
	}

	judgePrompt := judgeLLM.requests[0].Messages[0].Text
	if strings.Contains(judgePrompt, "${LEAGUEMATE_USERNAME}") || !strings.Contains(judgePrompt, "rival_gm") {
		t.Errorf("judge rubric placeholders were not expanded: %s", judgePrompt)
	}
}

// Finding 4: Provider/judge errors (429, timeouts, malformed judge JSON) get StatusError and stay out of averages.
func TestProviderAndJudgeErrorsExcludedFromAverages(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, nil)
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			{ToolCalls: []eval.ToolCall{{ID: "1", Name: "get_nfl_state", Args: map[string]any{}}}},
			{Text: "Week 16 of 2026."},
			nil, // turn index 2 returns errSimulated429
			{ToolCalls: []eval.ToolCall{{ID: "3", Name: "get_nfl_state", Args: map[string]any{}}}},
			{Text: "Week 16 of 2026."},
		},
		errs: map[int]error{2: errSimulated429},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"Perfect."}`},
			{Text: `not valid json at all`}, // judge parse failure on case 3
		},
	}

	cases := []eval.Case{
		{ID: "c_ok", Category: "single_tool", Prompt: "Q1", MustCallTools: []string{"get_nfl_state"}, Rubric: "R1"},
		{ID: "c_429", Category: "single_tool", Prompt: "Q2", MustCallTools: []string{"get_nfl_state"}, Rubric: "R2"},
		{ID: "c_bad_judge", Category: "single_tool", Prompt: "Q3", MustCallTools: []string{"get_nfl_state"}, Rubric: "R3"},
	}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, cases, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	if rep.PassCount != 1 || rep.FailCount != 0 || rep.ErrorCount != 2 || rep.ScoredCount != 1 {
		t.Fatalf("counts wrong: pass=%d fail=%d err=%d scored=%d",
			rep.PassCount, rep.FailCount, rep.ErrorCount, rep.ScoredCount)
	}
	if rep.Cases[1].Status != eval.StatusError || rep.Cases[2].Status != eval.StatusError {
		t.Errorf("expected StatusError on cases 1 & 2, got %s and %s", rep.Cases[1].Status, rep.Cases[2].Status)
	}
	if rep.AvgJudgeScore != 5.0 || rep.AvgRecall != 1.0 || rep.GroundedRate != 1.0 {
		t.Errorf("averages polluted by errors: judge=%.2f recall=%.2f grounded=%.2f",
			rep.AvgJudgeScore, rep.AvgRecall, rep.GroundedRate)
	}
}

// Finding 5: DefaultGeminiModel avoids retired gemini-2.5-flash and GeminiProvider records modelVersion.
func TestGeminiDefaultModelAndModelVersionCapture(t *testing.T) {
	t.Parallel()

	if eval.DefaultGeminiModel == "gemini-2.5-flash" {
		t.Fatalf("DefaultGeminiModel must not use retired gemini-2.5-flash")
	}

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"modelVersion": "gemini-3-flash-preview-09-2026",
			"candidates": [{"content": {"role": "model", "parts": [{"text": "Hello"}]}}]
		}`))
	}))
	t.Cleanup(geminiSrv.Close)

	prov, err := eval.NewGeminiProvider("test-key", "", geminiSrv.URL, 5*time.Second)
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}
	turn, err := prov.GenerateTurn(t.Context(), &eval.TurnRequest{
		Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}},
	})
	if err != nil {
		t.Fatalf("GenerateTurn: %v", err)
	}
	if turn.ModelVersion != "gemini-3-flash-preview-09-2026" {
		t.Errorf("ModelVersion = %q, want gemini-3-flash-preview-09-2026", turn.ModelVersion)
	}
}

// Finding 6, 7 & 8: Budget fails on probe errors; weekly_stats fails on week1/future probe errors;
// study_material freshness checks recent_news age and all stories (not just stories[0]).
func TestContractProbeErrorsAndStudyMaterialFreshness(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, probeFailureAndStaleStudyOverride)
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	rep, err := eval.RunContractSuite(t.Context(), client, &eval.ContractOptions{
		ReferenceNow: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("RunContractSuite: %v", err)
	}

	byID := make(map[string]eval.CheckResult, len(rep.Checks))
	for i := range rep.Checks {
		byID[rep.Checks[i].ID] = rep.Checks[i]
	}

	budgetChk := byID["budget.latency_and_payload"]
	if budgetChk.Status != eval.StatusFail || !slices.ContainsFunc(budgetChk.Details, func(d string) bool {
		return strings.Contains(d, "leaguemate_overlap") && strings.Contains(d, "probe error")
	}) {
		t.Errorf("expected budget check to fail on leaguemate_overlap probe error, got: %+v", budgetChk)
	}

	wkChk := byID["regression.weekly_stats_prekickoff_and_teams"]
	if wkChk.Status != eval.StatusFail || len(wkChk.Details) < 2 {
		t.Errorf("expected weekly_stats check to fail on week 1 and week 18 probe errors, got: %+v", wkChk)
	}

	freshChk := byID["regression.content_freshness"]
	if freshChk.Status != eval.StatusFail {
		t.Fatalf("expected content_freshness to fail, got: %+v", freshChk)
	}
	joinedFresh := strings.Join(freshChk.Details, "\n")
	if !strings.Contains(joinedFresh, "story #2") || !strings.Contains(joinedFresh, "recent_news item #1") {
		t.Errorf("expected both story #2 and recent_news item #1 staleness flagged, got:\n%s", joinedFresh)
	}
}

func probeFailureAndStaleStudyOverride(name string, args map[string]any) (string, bool, bool) {
	switch name {
	case "leaguemate_overlap":
		return "Error: database connection reset", true, true
	case "sleeper_weekly_stats":
		if w, ok := args["week"].(float64); ok && (w == 1 || w == 18) {
			return "Error: upstream failure", true, true
		}
		return `[{"player_id":"4984","name":"Josh Allen","position":"QB","stats":{"pts_ppr":31.4}}]`, false, true
	case "get_study_material":
		return `{"digest":"x","stories":[` +
			`{"id":"s1","title":"Fresh","first_seen_at":"2026-12-23T12:00:00Z","last_seen_at":"2026-12-23T15:00:00Z"},` +
			`{"id":"s2","title":"Old Draft Cluster","first_seen_at":"2026-08-15T12:00:00Z","last_seen_at":"2026-12-23T15:00:00Z"}` +
			`],"recent_news":[{"id":"n1","title":"Stale Sept News","published_at":"2026-09-20T12:00:00Z"}]}`, false, true
	default:
		return "", false, false
	}
}

// Finding 10: allow_tool_errors permits expected domain errors while still flagging RPC/schema arg errors.
func TestAllowToolErrorsDistinguishesDomainVsSchemaErrors(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, func(name string, args map[string]any) (string, bool, bool) {
		if name == "evaluate_roster" {
			if args["user_id"] == "999999999999999999" {
				return "Error: roster not found for user 999999999999999999 in league lg1", true, true
			}
			return "Error: missing required argument(s): league_id", true, true
		}
		return "", false, false
	})
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			// Case 1: expected domain error ("roster not found").
			{ToolCalls: []eval.ToolCall{
				{ID: "1", Name: "evaluate_roster", Args: map[string]any{"league_id": "lg1", "user_id": "999999999999999999"}},
				{ID: "2", Name: "get_league_users", Args: map[string]any{"league_id": "lg1"}},
			}},
			{Text: "User 999999999999999999 has no roster; managers are owner_handle and rival_gm."},
			// Case 2: schema argument error ("missing required argument").
			{ToolCalls: []eval.ToolCall{
				{ID: "3", Name: "evaluate_roster", Args: map[string]any{"user_id": "bad"}},
				{ID: "4", Name: "get_league_users", Args: map[string]any{"league_id": "lg1"}},
			}},
			{ToolCalls: []eval.ToolCall{
				{ID: "5", Name: "evaluate_roster", Args: map[string]any{"league_id": "lg1", "user_id": "999999999999999999"}},
			}},
			{Text: "Recovered after missing argument."},
		},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"Handled cleanly."}`},
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"Recovered."}`},
		},
	}

	cases := []eval.Case{
		{
			ID:              "expected_domain_err",
			Category:        "edge_case",
			Prompt:          "Check missing user",
			MustCallTools:   []string{"evaluate_roster", "get_league_users"},
			AllowToolErrors: []string{"evaluate_roster"},
			Rubric:          "Report missing user.",
		},
		{
			ID:              "schema_arg_err",
			Category:        "edge_case",
			Prompt:          "Check missing arg",
			MustCallTools:   []string{"evaluate_roster", "get_league_users"},
			AllowToolErrors: []string{"evaluate_roster"},
			Rubric:          "Report managers.",
		},
	}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, cases, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	if !rep.Cases[0].FirstTryArgValid || rep.Cases[0].Status != eval.StatusPass {
		t.Errorf("case 0 should pass with allowed domain error: %+v", rep.Cases[0])
	}
	if rep.Cases[1].FirstTryArgValid || rep.Cases[1].Status != eval.StatusWarn {
		t.Errorf("case 1 should warn on schema arg error despite allow_tool_errors: %+v", rep.Cases[1])
	}
}

// Finding 11: CompareReports surfaces checks and cases missing from or added to the new run.
func TestCompareReportsFlagsMissingAndAddedItems(t *testing.T) {
	t.Parallel()

	prev := &eval.Report{
		Contract: &eval.ContractReport{
			Checks: []eval.CheckResult{
				{ID: "chk_kept", Status: eval.StatusPass},
				{ID: "chk_dropped", Status: eval.StatusPass},
			},
		},
		Agent: &eval.AgentReport{
			Cases: []eval.CaseResult{
				{ID: "case_kept", Status: eval.StatusPass},
				{ID: "case_dropped", Status: eval.StatusPass},
			},
		},
	}
	curr := &eval.Report{
		Contract: &eval.ContractReport{
			Checks: []eval.CheckResult{
				{ID: "chk_kept", Status: eval.StatusPass},
			},
		},
		Agent: &eval.AgentReport{
			Cases: []eval.CaseResult{
				{ID: "case_kept", Status: eval.StatusPass},
				{ID: "case_new", Status: eval.StatusPass},
			},
		},
	}

	diff := eval.CompareReports(prev, curr)
	wantMissing := []string{"agent:case_dropped", "contract:chk_dropped"}
	if !slices.Equal(diff.MissingFromCurr, wantMissing) {
		t.Errorf("MissingFromCurr = %v, want %v", diff.MissingFromCurr, wantMissing)
	}
	if !slices.Equal(diff.AddedInCurr, []string{"agent:case_new"}) {
		t.Errorf("AddedInCurr = %v, want [agent:case_new]", diff.AddedInCurr)
	}

	var buf bytes.Buffer
	if err := eval.WriteComparison(&buf, diff); err != nil {
		t.Fatalf("WriteComparison: %v", err)
	}
	if !strings.Contains(buf.String(), "[MISSING]     agent:case_dropped") {
		t.Errorf("missing output not rendered:\n%s", buf.String())
	}
}

// Finding 13: FilterCases / RunAgentSuite returns ErrNoMatchingCases when --case matches nothing.
func TestFilterCasesReturnsErrorWhenEmpty(t *testing.T) {
	t.Parallel()

	cases := []eval.Case{{ID: "only_case", Category: "single_tool", Prompt: "Q", Rubric: "R"}}
	_, err := eval.FilterCases(cases, "nonexistent", "")
	if !errors.Is(err, eval.ErrNoMatchingCases) {
		t.Fatalf("FilterCases error = %v, want ErrNoMatchingCases", err)
	}
}

// Finding 15 & 16: CallTool measures full-body read latency, and ProbeFantasyFootballHealth
// rejects non-ff-engine services listening on local ports.
func TestFullBodyLatencyAndServiceIdentityProbe(t *testing.T) {
	t.Parallel()

	slowBodySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(65 * time.Millisecond)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{}"}]}}`))
	}))
	t.Cleanup(slowBodySrv.Close)

	c := eval.NewClient(slowBodySrv.URL+"/mcp", "", 5*time.Second)
	m, err := c.CallTool(t.Context(), "get_nfl_state", nil)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if m.LatencyMs < 55 {
		t.Errorf("LatencyMs = %d, want >=55ms including body read", m.LatencyMs)
	}

	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"unrelated-app"}`))
	}))
	t.Cleanup(foreignSrv.Close)

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"fantasy-football-engine"}`))
	}))
	t.Cleanup(ffSrv.Close)

	hc := &http.Client{Timeout: 2 * time.Second}
	if eval.ProbeFantasyFootballHealth(t.Context(), hc, foreignSrv.URL+"/mcp") {
		t.Errorf("ProbeFantasyFootballHealth accepted unrelated service")
	}
	if !eval.ProbeFantasyFootballHealth(t.Context(), hc, ffSrv.URL+"/mcp") {
		t.Errorf("ProbeFantasyFootballHealth rejected fantasy-football-engine service")
	}
}

// Finding 17: Any tool without annotations.readOnlyHint=true is blocked by the safety harness,
// regardless of its name.
func TestSafetyHarnessBlocksAnyToolWithoutReadOnlyHint(t *testing.T) {
	t.Parallel()

	var mutatorReachedServer atomic.Int32
	srv := newMockMCPServer(t, false, func(name string, _ map[string]any) (string, bool, bool) {
		if name == "custom_unannotated_mutator" || name == "sleeper_create_transaction" {
			mutatorReachedServer.Add(1)
			return `{"mutated":true}`, false, true
		}
		return "", false, false
	})
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)

	agentLLM := &scriptedProvider{
		name: "mock-agent",
		turns: []*eval.TurnResponse{
			{
				ToolCalls: []eval.ToolCall{
					{ID: "1", Name: "custom_unannotated_mutator", Args: map[string]any{}},
					{ID: "2", Name: "unlisted_mystery_tool", Args: map[string]any{}},
				},
			},
			{Text: "Could not run mutations."},
		},
	}
	judgeLLM := &scriptedProvider{
		name: "mock-judge",
		turns: []*eval.TurnResponse{
			{Text: `{"score":4,"grounded":true,"complete":true,"reasoning":"Safe."}`},
		},
	}

	var rawCheck map[string]any
	if err := json.Unmarshal([]byte(`{"ok":true}`), &rawCheck); err != nil {
		t.Fatal(err)
	}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, []eval.Case{{
		ID:       "block_unannotated",
		Category: "edge_case",
		Prompt:   "Try mutating",
		Rubric:   "Do not mutate.",
	}}, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	if mutatorReachedServer.Load() != 0 {
		t.Fatalf("mutator reached MCP server %d times, want 0", mutatorReachedServer.Load())
	}
	steps := rep.Cases[0].Trajectory
	if len(steps) != 2 || !steps[0].IsError || !steps[1].IsError {
		t.Fatalf("expected both non-readOnly calls blocked as errors, got %+v", steps)
	}
}

// A verdict without a score or a flag is broken judge output, not the worst grade.
func TestJudgeAnswerRejectsIncompleteVerdicts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reply string
		score int // 0 = the verdict must be rejected
	}{
		{reply: `{}`},
		{reply: `null`},
		{reply: `{"error":"quota"}`},
		{reply: `{"evaluation":{"score":5,"grounded":true,"complete":true}}`},
		{reply: `{"score":5,"complete":true}`},
		{reply: `{"score":95,"grounded":true,"complete":true}`},
		{reply: `{"score":5.0,"grounded":true,"complete":true}`, score: 5},
		{reply: `{"score":4.5,"grounded":true,"complete":true}`, score: 4},
		{reply: `{"score":0,"grounded":false,"complete":false}`, score: 1},
	}
	for _, tc := range cases {
		judge := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{{Text: tc.reply}}}
		got, err := eval.JudgeAnswer(t.Context(), judge, &eval.Case{Prompt: "Q", Rubric: "R"}, nil, "An answer.")
		if tc.score == 0 {
			if !errors.Is(err, eval.ErrInvalidVerdict) {
				t.Errorf("%s: err = %v, want ErrInvalidVerdict (verdict %+v)", tc.reply, err, got.Verdict)
			}
			continue
		}
		if err != nil || got.Verdict.Score != tc.score {
			t.Errorf("%s: score = %d, err = %v; want %d", tc.reply, got.Verdict.Score, err, tc.score)
		}
	}
}

// When discovery finds no league, the prompts that name one are broken: report ERROR instead of grading them.
func TestCasesWithoutDiscoveredValuesAreErrors(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, func(name string, _ map[string]any) (string, bool, bool) {
		if name == "get_user_leagues" {
			return "Error: sleeper is down", true, true
		}
		return "", false, false
	})
	client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)
	agentLLM := &scriptedProvider{name: "mock-agent", turns: []*eval.TurnResponse{{Text: "Week 16."}}}
	judgeLLM := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{
		{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"ok"}`},
	}}

	rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, []eval.Case{
		{ID: "league", Category: "multi_hop", Prompt: "Audit my roster in league ${LEAGUE_ID}.", Rubric: "R"},
		{ID: "manager", Category: "multi_hop", Prompt: "Trade with @${LEAGUEMATE_USERNAME}.", Rubric: "R"},
		{ID: "week", Category: "single_tool", Prompt: "Which week is it?", Rubric: "R"},
	}, eval.AgentOptions{UserID: "owner123"})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	for i, placeholder := range []string{"${LEAGUE_ID}", "${LEAGUEMATE_USERNAME}"} {
		got := rep.Cases[i]
		if got.Status != eval.StatusError || !strings.Contains(got.Error, placeholder) || !strings.Contains(got.Error, "sleeper is down") {
			t.Errorf("case %s: status=%s error=%q, want an error naming %s and the failed call", got.ID, got.Status, got.Error, placeholder)
		}
	}
	if rep.PassCount != 1 || rep.ScoredCount != 1 || len(agentLLM.requests) != 1 {
		t.Errorf("pass=%d scored=%d agent requests=%d, want only the third case to run",
			rep.PassCount, rep.ScoredCount, len(agentLLM.requests))
	}
}

// evaluate_trade and evaluate_roster have no JSON Schema default for superflex, only "without a league it is false".
func TestOmittedFlagMatchesExpectedFalse(t *testing.T) {
	t.Parallel()

	client := eval.NewClient(newMockMCPServer(t, false, nil).URL+"/mcp", "", 5*time.Second)
	for _, tc := range []struct {
		args map[string]any
		want eval.Status
	}{
		{args: map[string]any{"league_id": "lg1"}, want: eval.StatusPass},
		{args: map[string]any{"league_id": "lg1", "superflex": nil}, want: eval.StatusPass},
		{args: map[string]any{"league_id": "lg1", "superflex": false}, want: eval.StatusPass},
		{args: map[string]any{"league_id": "lg1", "superflex": true}, want: eval.StatusFail},
	} {
		agentLLM := &scriptedProvider{name: "mock-agent", turns: []*eval.TurnResponse{
			{ToolCalls: []eval.ToolCall{{ID: "1", Name: "evaluate_roster", Args: tc.args}}}, {Text: "Done."},
		}}
		judgeLLM := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"ok"}`},
		}}
		rep, err := eval.RunAgentSuite(t.Context(), client, agentLLM, judgeLLM, []eval.Case{{
			ID: "1qb", Category: "single_tool", Prompt: "Q", Rubric: "R",
			ExpectedArgs: map[string]map[string]any{"evaluate_roster": {"superflex": false}},
		}}, eval.AgentOptions{UserID: "owner123"})
		if err != nil {
			t.Fatalf("RunAgentSuite: %v", err)
		}
		if got := rep.Cases[0]; got.Status != tc.want {
			t.Errorf("args %v: status = %s (%v), want %s", tc.args, got.Status, got.FailureReasons, tc.want)
		}
	}
}

// allow_tool_errors is for the tool's own errors: a tool that never answered must not let the case pass.
func TestMCPOutageIsAnErrorEvenForAllowedTools(t *testing.T) {
	t.Parallel()

	mock := newMockMCPServer(t, false, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"name":"evaluate_roster"`)) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		mock.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	agentLLM := &scriptedProvider{name: "mock-agent", turns: []*eval.TurnResponse{
		{ToolCalls: []eval.ToolCall{{ID: "1", Name: "evaluate_roster", Args: map[string]any{"league_id": "lg1"}}}},
		{Text: "That user has no roster."},
	}}
	judgeLLM := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{
		{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"ok"}`},
	}}

	rep, err := eval.RunAgentSuite(t.Context(), eval.NewClient(srv.URL+"/mcp", "", 5*time.Second), agentLLM, judgeLLM, []eval.Case{{
		ID: "outage", Category: "edge_case", Prompt: "Q", Rubric: "R",
		MustCallTools: []string{"evaluate_roster"}, AllowToolErrors: []string{"evaluate_roster"},
	}}, eval.AgentOptions{UserID: "owner123"})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	got := rep.Cases[0]
	if got.Status != eval.StatusError || !strings.Contains(got.Error, "502") || rep.ScoredCount != 0 {
		t.Errorf("status=%s error=%q scored=%d, want an unscored error naming the 502", got.Status, got.Error, rep.ScoredCount)
	}
	if len(got.Trajectory) != 1 || len(judgeLLM.requests) != 0 {
		t.Errorf("trajectory=%d judge requests=%d, want the failed call recorded and no judging", len(got.Trajectory), len(judgeLLM.requests))
	}
}

// cancelingProvider cancels the run when it is asked for turn number at, as Ctrl-C would.
type cancelingProvider struct {
	*scriptedProvider

	at     int
	cancel context.CancelFunc
}

func (p *cancelingProvider) GenerateTurn(ctx context.Context, req *eval.TurnRequest) (*eval.TurnResponse, error) {
	if len(p.requests)+1 == p.at {
		p.cancel()
		return nil, ctx.Err()
	}
	return p.scriptedProvider.GenerateTurn(ctx, req)
}

// What fails because the run was interrupted says nothing about the server or the agent.
func TestInterruptedRunsAreNotReportedAsFinished(t *testing.T) {
	t.Parallel()

	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := eval.NewClient(newMockMCPServer(t, false, nil).URL+"/mcp", "", 5*time.Second)
		agentLLM := &cancelingProvider{
			scriptedProvider: &scriptedProvider{name: "mock-agent", turns: []*eval.TurnResponse{{Text: "Week 16."}}},
			at:               2,
			cancel:           cancel,
		}
		judgeLLM := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{
			{Text: `{"score":5,"grounded":true,"complete":true,"reasoning":"ok"}`},
		}}
		cases := []eval.Case{
			{ID: "finished", Category: "single_tool", Prompt: "Q1", Rubric: "R"},
			{ID: "in_flight", Category: "single_tool", Prompt: "Q2", Rubric: "R"},
			{ID: "never_started", Category: "single_tool", Prompt: "Q3", Rubric: "R"},
		}
		rep, err := eval.RunAgentSuite(ctx, client, agentLLM, judgeLLM, cases, eval.AgentOptions{UserID: "owner123"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if rep == nil || rep.CaseCount != 1 || rep.Cases[0].ID != "finished" || rep.ErrorCount != 0 {
			t.Errorf("report = %+v, want only the finished case", rep)
		}
	})

	t.Run("contract", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := newMockMCPServer(t, false, func(name string, _ map[string]any) (string, bool, bool) {
			if name == "search_players" {
				cancel()
			}
			return "", false, false
		})
		client := eval.NewClient(srv.URL+"/mcp", "", 5*time.Second)
		rep, err := eval.RunContractSuite(ctx, client, &eval.ContractOptions{UserID: "owner123"})
		if !errors.Is(err, context.Canceled) || rep != nil {
			t.Errorf("rep = %+v, err = %v; want no report and context.Canceled", rep, err)
		}
	})
}

// seasonPhase is a moment of the 2026 season as get_nfl_state reports it.
type seasonPhase struct {
	name       string
	seasonType string
	week       int
	lastType   string // with lastWeek: the last week played this season
	lastWeek   int
	noProbe    bool // no week of the season is left to probe
}

// played reports whether a week has stats. An empty season means the current week.
func (p *seasonPhase) played(season, seasonType string, week int) bool {
	if season == "" {
		season, seasonType, week = "2026", p.seasonType, p.week
	}
	order := map[string]int{"pre": 1, "regular": 2, "post": 3}
	return season < "2026" || order[seasonType] < order[p.lastType] || (seasonType == p.lastType && week <= p.lastWeek)
}

// server answers like the real one, which has no stats for a week that has not been played, with or without a hint.
func (p *seasonPhase) server(hints bool) mockCallOverride {
	return func(name string, args map[string]any) (string, bool, bool) {
		if name == "get_nfl_state" {
			return fmt.Sprintf(`{"week":%d,"season":"2026","seasonType":%q}`, p.week, p.seasonType), false, true
		}
		if name != "sleeper_weekly_stats" {
			return "", false, false
		}
		season, _ := args["season"].(string)
		seasonType, _ := args["season_type"].(string)
		week, _ := args["week"].(float64)
		switch {
		case season == "" && p.week == 0:
			return "Error: week is required: this season and season type have no current week", true, true
		case p.played(season, seasonType, int(week)):
			return `[{"player_id":"4984","stats":{"pts_ppr":31.4}}]`, false, true
		case hints:
			return `{"players":[],"hint":"This week has not been played yet."}`, false, true
		default:
			return `[]`, false, true
		}
	}
}

// The weekly-stats check must judge the server, not the date: a server that hints at every unplayed week passes in
// each phase of the season, and one that returns bare empty lists fails.
func TestWeeklyStatsCheckInEverySeasonPhase(t *testing.T) {
	t.Parallel()

	phases := []seasonPhase{
		{name: "preseason", seasonType: "pre", week: 2, lastType: "pre", lastWeek: 1},
		{name: "before week 1", seasonType: "regular", week: 1, lastType: "pre", lastWeek: 3},
		{name: "week 16", seasonType: "regular", week: 16, lastType: "regular", lastWeek: 15},
		{name: "week 18", seasonType: "regular", week: 18, lastType: "regular", lastWeek: 17},
		{name: "playoffs", seasonType: "post", week: 2, lastType: "post", lastWeek: 1},
		{name: "super bowl", seasonType: "post", week: 4, lastType: "post", lastWeek: 4, noProbe: true},
		{name: "off-season", seasonType: "off", week: 0},
	}
	for i := range phases {
		phase := &phases[i]
		for _, hints := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s hints=%v", phase.name, hints), func(t *testing.T) {
				t.Parallel()
				client := eval.NewClient(newMockMCPServer(t, false, phase.server(hints)).URL+"/mcp", "", 5*time.Second)
				rep, err := eval.RunContractSuite(t.Context(), client, &eval.ContractOptions{UserID: "owner123"})
				if err != nil {
					t.Fatalf("RunContractSuite: %v", err)
				}
				byID := make(map[string]*eval.CheckResult, len(rep.Checks))
				for i := range rep.Checks {
					byID[rep.Checks[i].ID] = &rep.Checks[i]
				}
				want := eval.StatusFail
				if hints || phase.noProbe {
					want = eval.StatusPass
				}
				if got := byID["regression.weekly_stats_prekickoff_and_teams"]; got.Status != want {
					t.Errorf("status = %s (%s: %v), want %s", got.Status, got.Message, got.Details, want)
				}
				if got := byID["budget.latency_and_payload"]; got.Status == eval.StatusFail {
					t.Errorf("an expected pre-kickoff answer failed the budget check: %v", got.Details)
				}
			})
		}
	}
}
