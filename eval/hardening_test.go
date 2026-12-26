package eval_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ff-engine/eval"
)

const passVerdict = `{"score":5,"grounded":true,"complete":true,"reasoning":"ok"}`

// runScriptedCase runs one case against the healthy mock server. The agent takes turns, the judge always passes it.
func runScriptedCase(t *testing.T, evalCase *eval.Case, maxTurns int, turns ...*eval.TurnResponse) (eval.CaseResult, *scriptedProvider) {
	t.Helper()
	client := eval.NewClient(newMockMCPServer(t, false, func(name string, args map[string]any) (string, bool, bool) {
		if name == "evaluate_roster" && args["user_id"] == "nobody" {
			return "Error: roster not found", true, true
		}
		return "", false, false
	}).URL+"/mcp", "", 5*time.Second)
	judge := &scriptedProvider{name: "mock-judge", turns: []*eval.TurnResponse{{Text: passVerdict}}}
	evalCase.ID, evalCase.Category, evalCase.Prompt, evalCase.Rubric = "c", "single_tool", "Q", "R"
	rep, err := eval.RunAgentSuite(t.Context(), client, &scriptedProvider{name: "mock-agent", turns: turns}, judge,
		[]eval.Case{*evalCase}, eval.AgentOptions{UserID: "owner123", MaxTurns: maxTurns})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}
	return rep.Cases[0], judge
}

func callTurn(tool string, args map[string]any) *eval.TurnResponse {
	return &eval.TurnResponse{ToolCalls: []eval.ToolCall{{ID: "1", Name: tool, Args: args}}}
}

// The endpoint goes to the terminal and into saved reports, so credentials in the URL must not.
func TestClientHidesEndpointCredentials(t *testing.T) {
	t.Parallel()

	srv := newMockMCPServer(t, false, nil)
	withSecrets := strings.Replace(srv.URL, "http://", "http://user-SECRET:pw-SECRET@", 1) + "/mcp?token=q-SECRET"
	client := eval.NewClient(withSecrets, "", 5*time.Second)
	rep, err := eval.RunContractSuite(t.Context(), client, &eval.ContractOptions{UserID: "owner123"})
	if err != nil {
		t.Fatalf("the credentials must still reach the server: %v", err)
	}
	if strings.Contains(rep.Endpoint, "SECRET") || !strings.Contains(rep.Endpoint, strings.TrimPrefix(srv.URL, "http://")+"/mcp") {
		t.Errorf("report endpoint = %q, want the host and path without secrets", rep.Endpoint)
	}

	srv.Close()
	if _, err = client.Initialize(t.Context()); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("connection error = %v, want one without secrets", err)
	}
	bad := eval.NewClient("http://user:pw-SECRET/x@host/mcp", "", time.Second)
	if _, err = bad.Initialize(t.Context()); err == nil || strings.Contains(err.Error()+bad.Endpoint(), "SECRET") {
		t.Errorf("invalid URL: err=%v endpoint=%q, want no secrets", err, bad.Endpoint())
	}
}

func TestProviderConnectionErrorsHideURLSecrets(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	prov, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{BaseURL: srv.URL + "/v1?key=q-SECRET", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = prov.GenerateTurn(t.Context(), &eval.TurnRequest{}); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want one without the key", err)
	}
}

func TestFailedCallDoesNotSatisfyRequiredTool(t *testing.T) {
	t.Parallel()

	failing := callTurn("evaluate_roster", map[string]any{"user_id": "nobody"})
	answer := &eval.TurnResponse{Text: "Done."}
	required := []string{"evaluate_roster"}

	got, _ := runScriptedCase(t, &eval.Case{MustCallTools: required}, 0, failing, answer)
	if got.Status != eval.StatusFail || !slices.Equal(got.MissingTools, required) || got.Recall != 0 {
		t.Errorf("only a failed call: status=%s missing=%v recall=%v, want fail", got.Status, got.MissingTools, got.Recall)
	}
	got, _ = runScriptedCase(t, &eval.Case{MustCallTools: required}, 0, failing, callTurn("evaluate_roster", nil), answer)
	if got.Status != eval.StatusWarn || len(got.MissingTools) != 0 {
		t.Errorf("recovered call: status=%s missing=%v, want warn", got.Status, got.MissingTools)
	}
	got, _ = runScriptedCase(t, &eval.Case{MustCallTools: required, AllowToolErrors: required}, 0, failing, answer)
	if got.Status != eval.StatusPass {
		t.Errorf("allowed error: status=%s (%v), want pass", got.Status, got.FailureReasons)
	}
}

func TestRunningOutOfTurnsIsNamedAsTheReason(t *testing.T) {
	t.Parallel()

	call := callTurn("get_nfl_state", nil)
	got, judge := runScriptedCase(t, &eval.Case{}, 2, call, call, call)
	reasons := strings.Join(got.FailureReasons, "; ")
	if got.Status != eval.StatusFail || !strings.Contains(reasons, "no final answer within 2 turns") ||
		strings.Contains(reasons, "groundedness") {
		t.Errorf("status=%s reasons=%q, want a failure that names the turn limit only", got.Status, reasons)
	}
	if len(judge.requests) != 0 {
		t.Errorf("judge requests = %d, want none", len(judge.requests))
	}
}

func TestKeepTradeCutCaseChecksTheSource(t *testing.T) {
	t.Parallel()

	cases, err := eval.LoadCases("cases.yaml")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(cases, func(c eval.Case) bool { return c.ID == "single_sf_dynasty_rankings_ktc" })
	if i < 0 {
		t.Fatal("KeepTradeCut case not found")
	}
	for _, tc := range []struct {
		args map[string]any
		want eval.Status
	}{
		{args: map[string]any{"superflex": true, "source": "KeepTradeCut"}, want: eval.StatusPass},
		{args: map[string]any{"superflex": true, "source": "ktc"}, want: eval.StatusPass},
		{args: map[string]any{"superflex": true, "market": 0.0}, want: eval.StatusPass},
		{args: map[string]any{"superflex": true}, want: eval.StatusFail},
		{args: map[string]any{"superflex": true, "source": "Dynasty Daddy"}, want: eval.StatusFail},
		{args: map[string]any{"source": "KeepTradeCut"}, want: eval.StatusFail},
	} {
		got, _ := runScriptedCase(t, &eval.Case{MustCallTools: cases[i].MustCallTools, ExpectedArgs: cases[i].ExpectedArgs}, 0,
			callTurn("get_rankings", tc.args), &eval.TurnResponse{Text: "Josh Allen."})
		if got.Status != tc.want {
			t.Errorf("args %v: status=%s (%v), want %s", tc.args, got.Status, got.FailureReasons, tc.want)
		}
	}
}

func TestPlaceholdersInsideAnyOfAreExpanded(t *testing.T) {
	t.Parallel()

	got, _ := runScriptedCase(t, &eval.Case{ExpectedArgs: map[string]map[string]any{
		"evaluate_roster": {"any_of": []any{map[string]any{"league_id": "${LEAGUE_ID}"}}},
	}}, 0, callTurn("evaluate_roster", map[string]any{"league_id": "lg1"}), &eval.TurnResponse{Text: "Done."})
	if got.Status != eval.StatusPass {
		t.Errorf("status=%s (%v), want pass", got.Status, got.FailureReasons)
	}
}

func TestCasesRejectUnknownKeys(t *testing.T) {
	t.Parallel()

	const valid = "cases:\n  - {id: a, category: b, prompt: c, rubric: d, "
	if _, err := eval.ParseCases([]byte(valid + "must_call_tools: [x]}\n")); err != nil {
		t.Errorf("valid case: %v", err)
	}
	_, err := eval.ParseCases([]byte(valid + "must_call_tool: [x]}\n"))
	if !errors.Is(err, eval.ErrInvalidCase) || !strings.Contains(err.Error(), "must_call_tool") {
		t.Errorf("err = %v, want ErrInvalidCase that names the key", err)
	}
}

// Anthropic answers 529 when overloaded, and a dropped connection has no status at all.
func TestProvidersRetryOverloadAndDroppedConnections(t *testing.T) {
	t.Parallel()

	const reply = `{"choices":[{"message":{"content":"ok"}}],` +
		`"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}`
	failures := map[string]http.HandlerFunc{
		"overloaded": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(529) },
		"dropped":    func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"choices"`))
		},
	}
	for name, fail := range failures {
		for _, provider := range []string{"gateway", "gemini"} {
			t.Run(name+"/"+provider, func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if requests.Add(1) == 1 {
						fail(w, r)
						return
					}
					_, _ = w.Write([]byte(reply))
				}))
				t.Cleanup(srv.Close)
				var prov eval.Provider
				var err error
				if provider == "gateway" {
					prov, err = eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{BaseURL: srv.URL, Model: "m"})
				} else {
					prov, err = eval.NewGeminiProvider("k", "", srv.URL, 5*time.Second)
				}
				if err != nil {
					t.Fatal(err)
				}
				resp, err := prov.GenerateTurn(t.Context(), &eval.TurnRequest{Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}}})
				if err != nil || resp.Text != "ok" || requests.Load() != 2 {
					t.Errorf("err=%v requests=%d, want success on the second", err, requests.Load())
				}
			})
		}
	}
}

// A timeout has already cost the full wait and maybe the tokens, so it is not repeated.
func TestProviderTimeoutIsNotRetried(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		time.Sleep(200 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	prov, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{BaseURL: srv.URL, Model: "m", Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	// On a busy machine the client can give up before its request gets to the
	// handler, so none is fine too. Only a second one is a retry.
	if _, err = prov.GenerateTurn(t.Context(), &eval.TurnRequest{}); err == nil || requests.Load() > 1 {
		t.Errorf("err=%v requests=%d, want a failure without a retry", err, requests.Load())
	}
}

// Some backends parse the arguments of earlier calls and reject the whole request when they are not a JSON object.
func TestGatewaySendsBackOnlyValidToolArguments(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{`{superflex: true`, `[1]`, `  `} {
		encoded, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		gw := &scriptedGateway{replies: []string{
			`{"choices":[{"message":{"tool_calls":[{"id":"x","function":{"name":"get_rankings","arguments":` + string(encoded) + `}}]}}]}`,
			gatewayTextReply,
		}}
		prov := newScriptedGatewayProvider(t, gw)
		first, err := prov.GenerateTurn(t.Context(), &eval.TurnRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = prov.GenerateTurn(t.Context(), &eval.TurnRequest{Messages: []eval.ConversationMessage{
			{Role: "model", ToolCalls: first.ToolCalls},
		}}); err != nil {
			t.Fatal(err)
		}
		sent, err := json.Marshal(gw.requests[1]["messages"])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(sent), `"arguments":"{}"`) {
			t.Errorf("arguments %q came back as %s, want {}", raw, sent)
		}
	}
}

func TestGatewaySendsConfiguredHostHeader(t *testing.T) {
	t.Parallel()

	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		_, _ = w.Write([]byte(gatewayTextReply))
	}))
	t.Cleanup(srv.Close)
	prov, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: srv.URL, Model: "m", Headers: map[string]string{"host": "llm.internal"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = prov.GenerateTurn(t.Context(), &eval.TurnRequest{}); err != nil || host != "llm.internal" {
		t.Errorf("Host = %q (err=%v), want llm.internal", host, err)
	}
}

func TestNormalizeGatewayEndpointKeepsVersionInPath(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"https://gw.example.com/v1beta/openai/": "https://gw.example.com/v1beta/openai/chat/completions",
		"https://gw.example.com/api/paas/v4":    "https://gw.example.com/api/paas/v4/chat/completions",
		"https://gw.example.com/vertex":         "https://gw.example.com/vertex/v1/chat/completions",
	} {
		if got, err := eval.NormalizeGatewayEndpoint(in); err != nil || got != want {
			t.Errorf("NormalizeGatewayEndpoint(%q) = %q (err=%v), want %q", in, got, err, want)
		}
	}
}

func TestContractBudgets(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, budgets eval.Budgets, override mockCallOverride) (*eval.ContractReport, map[string]eval.CheckResult) {
		t.Helper()
		client := eval.NewClient(newMockMCPServer(t, false, override).URL+"/mcp", "", 5*time.Second)
		rep, err := eval.RunContractSuite(t.Context(), client, &eval.ContractOptions{UserID: "owner123", Budgets: budgets})
		if err != nil {
			t.Fatalf("RunContractSuite: %v", err)
		}
		byID := make(map[string]eval.CheckResult, len(rep.Checks))
		for i := range rep.Checks {
			byID[rep.Checks[i].ID] = rep.Checks[i]
		}
		return rep, byID
	}

	t.Run("tools/list has no payload budget", func(t *testing.T) {
		t.Parallel()
		// The largest mock tool reply is under 1000 bytes, the tool list is well over it.
		_, checks := run(t, eval.Budgets{WarnLatencyMs: 5000, MaxLatencyMs: 5000, WarnPayloadBytes: 1000, MaxPayloadBytes: 1000}, nil)
		if got := checks["budget.latency_and_payload"]; got.Status != eval.StatusPass {
			t.Errorf("status=%s details=%v, want pass", got.Status, got.Details)
		}
	})
	t.Run("a zero limit resets only itself", func(t *testing.T) {
		t.Parallel()
		rep, _ := run(t, eval.Budgets{WarnPayloadBytes: 700, MaxPayloadBytes: 900}, nil)
		want := eval.DefaultBudgets()
		want.WarnPayloadBytes, want.MaxPayloadBytes = 700, 900
		if rep.Budgets != want {
			t.Errorf("budgets = %+v, want %+v", rep.Budgets, want)
		}
	})
	t.Run("a game without a team fails", func(t *testing.T) {
		t.Parallel()
		_, checks := run(t, eval.DefaultBudgets(), func(name string, _ map[string]any) (string, bool, bool) {
			return `[{"game_id":"g1","home_team":"BUF","away_team":"KC"},{"game_id":"g2","home_team":"","away_team":"SF"}]`,
				false, name == "sleeper_scores"
		})
		if got := checks["health.sleeper_scores"]; got.Status != eval.StatusFail || !strings.Contains(got.Message, "g2") {
			t.Errorf("status=%s message=%q, want a failure that names g2", got.Status, got.Message)
		}
	})
}

func TestCompareFilteredRunWithFullBaseline(t *testing.T) {
	t.Parallel()

	baseline := &eval.Report{Agent: &eval.AgentReport{AvgJudgeScore: 3, Cases: []eval.CaseResult{
		{ID: "wanted", Category: "single_tool", Status: eval.StatusPass, Judge: eval.JudgeVerdict{Score: 5}},
		{ID: "wanted_but_gone", Category: "single_tool", Status: eval.StatusPass, Judge: eval.JudgeVerdict{Score: 5}},
		{ID: "other", Category: "edge_case", Status: eval.StatusFail, Judge: eval.JudgeVerdict{Score: 1}},
	}}}
	for name, opts := range map[string]eval.AgentOptions{
		"case":     {CaseFilter: "wanted"},
		"category": {Category: "SINGLE_TOOL"},
	} {
		client := eval.NewClient(newMockMCPServer(t, false, nil).URL+"/mcp", "", 5*time.Second)
		judge := &scriptedProvider{name: "j", turns: []*eval.TurnResponse{{Text: passVerdict}}}
		rep, err := eval.RunAgentSuite(t.Context(), client, &scriptedProvider{name: "a"}, judge, []eval.Case{
			{ID: "wanted", Category: "single_tool", Prompt: "Q", Rubric: "R"},
		}, opts)
		if err != nil {
			t.Fatal(err)
		}
		diff := eval.CompareReports(baseline, &eval.Report{Agent: rep})
		if !slices.Equal(diff.MissingFromCurr, []string{"agent:wanted_but_gone"}) {
			t.Errorf("%s: missing = %v, want only the case that the filter selects", name, diff.MissingFromCurr)
		}
		for _, d := range diff.MetricDeltas {
			if d.Name == "agent.avg_judge_score" && d.Before != 5 {
				t.Errorf("%s: baseline score = %v, want the average of the selected cases", name, d.Before)
			}
		}
	}
}

func TestComparisonShowsErrorAndJudgeChanges(t *testing.T) {
	t.Parallel()

	report := func(judge string, first, second eval.Status) *eval.Report {
		return &eval.Report{Agent: &eval.AgentReport{JudgeProvider: "gemini", JudgeModel: judge, Cases: []eval.CaseResult{
			{ID: "case_a", Status: first}, {ID: "case_b", Status: second},
		}}}
	}
	diff := eval.CompareReports(report("old", eval.StatusFail, eval.StatusError), report("new", eval.StatusError, eval.StatusFail))
	if len(diff.Regressions)+len(diff.Improvements) != 0 {
		t.Errorf("an error says nothing about the agent, got %+v", diff)
	}
	var buf bytes.Buffer
	if err := eval.WriteComparison(&buf, diff); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "[CHANGED]") != 2 || !strings.Contains(out, "case_a") || !strings.Contains(out, "case_b") {
		t.Errorf("both changes must be shown:\n%s", out)
	}
	if !strings.Contains(out, "Judge: gemini/old -> gemini/new") {
		t.Errorf("the changed judge must be shown:\n%s", out)
	}
}

// The README names the test that validates cases.yaml.
func TestREADMENamesExistingTests(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "`TestCasesYAMLValidatesAndMatchesDocumentedTools`") {
		t.Error("README.md does not name the test that validates cases.yaml")
	}
}
