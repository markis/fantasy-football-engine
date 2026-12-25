package eval_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ff-engine/eval"
)

func TestNormalizeGatewayEndpointAndHeaders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{in: "https://gw.example.com", want: "https://gw.example.com/v1/chat/completions"},
		{in: "https://gw.example.com/", want: "https://gw.example.com/v1/chat/completions"},
		{in: "https://gw.example.com/v1", want: "https://gw.example.com/v1/chat/completions"},
		{in: "https://gw.example.com/v1/", want: "https://gw.example.com/v1/chat/completions"},
		{in: "https://gw.example.com/v1/chat/completions", want: "https://gw.example.com/v1/chat/completions"},
		{in: "http://127.0.0.1:8080/openai/v1", want: "http://127.0.0.1:8080/openai/v1/chat/completions"},
		{in: "http://127.0.0.1:8080/chat/completions", want: "http://127.0.0.1:8080/chat/completions"},
	}
	for _, tc := range cases {
		got, err := eval.NormalizeGatewayEndpoint(tc.in)
		if err != nil {
			t.Fatalf("NormalizeGatewayEndpoint(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeGatewayEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if _, err := eval.NormalizeGatewayEndpoint(""); !errors.Is(err, eval.ErrMissingGatewayURL) {
		t.Errorf("empty URL error = %v, want ErrMissingGatewayURL", err)
	}
	if _, err := eval.NormalizeGatewayEndpoint("not-a-url"); !errors.Is(err, eval.ErrMissingGatewayURL) {
		t.Errorf("invalid URL error = %v, want ErrMissingGatewayURL", err)
	}

	kvHeaders, err := eval.ParseGatewayHeaders("X-Route=eval-lane, X-Tenant = ff ")
	if err != nil {
		t.Fatalf("ParseGatewayHeaders(kv): %v", err)
	}
	if kvHeaders["X-Route"] != "eval-lane" || kvHeaders["X-Tenant"] != "ff" {
		t.Errorf("kvHeaders = %v", kvHeaders)
	}

	jsonHeaders, err := eval.ParseGatewayHeaders(`{"X-Gateway-Policy":"strict","X-Env":"staging"}`)
	if err != nil {
		t.Fatalf("ParseGatewayHeaders(json): %v", err)
	}
	if jsonHeaders["X-Gateway-Policy"] != "strict" || jsonHeaders["X-Env"] != "staging" {
		t.Errorf("jsonHeaders = %v", jsonHeaders)
	}

	if _, err := eval.ParseGatewayHeaders("broken_header_without_sep"); !errors.Is(err, eval.ErrInvalidGatewayHeaders) {
		t.Errorf("expected ErrInvalidGatewayHeaders, got %v", err)
	}
}

func TestAgentGatewayOptionalAuthHeadersAndSchemaSanitization(t *testing.T) {
	t.Parallel()

	var gotPath, gotAuth, gotCustom string
	var gotBody map[string]any

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Gateway-Tenant")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "claude-sonnet-4-5-20260901",
			"choices": [{"message": {"role": "assistant", "content": "ok"}}],
			"usage": {"prompt_tokens": 42, "completion_tokens": 8, "total_tokens": 50}
		}`))
	}))
	t.Cleanup(gw.Close)

	// 1. Without API key: Authorization header must be omitted; custom header must be sent.
	noAuthProv, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: gw.URL, // bare host URL -> normalized to /v1/chat/completions
		Model:   "claude-sonnet-4-5",
		Headers: map[string]string{"x-gateway-tenant": "homelab"},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAgentGatewayProvider: %v", err)
	}

	resp, err := noAuthProv.GenerateTurn(t.Context(), &eval.TurnRequest{
		SystemPrompt: "Be concise.",
		Messages:     []eval.ConversationMessage{{Role: "user", Text: "Ping"}},
		Tools: []eval.ToolDef{{
			Name:        "get_nfl_state",
			Description: "Get current NFL state.",
			InputSchema: map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema"},
		}},
	})
	if err != nil {
		t.Fatalf("GenerateTurn: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "" {
		t.Errorf("Authorization = %q, want empty when APIKey is unset", gotAuth)
	}
	if gotCustom != "homelab" {
		t.Errorf("X-Gateway-Tenant = %q, want homelab", gotCustom)
	}
	if resp.ModelVersion != "claude-sonnet-4-5-20260901" || resp.Usage.TotalTokens != 50 {
		t.Errorf("unexpected response metadata: version=%q usage=%+v", resp.ModelVersion, resp.Usage)
	}

	// Verify empty inputSchema was sanitized to {type: "object", properties: {}}.
	toolsArr, _ := gotBody["tools"].([]any)
	firstTool, _ := toolsArr[0].(map[string]any)
	fnMap, _ := firstTool["function"].(map[string]any)
	paramsMap, _ := fnMap["parameters"].(map[string]any)
	if paramsMap["type"] != "object" {
		t.Errorf("parameters.type = %v, want object", paramsMap["type"])
	}
	if props, ok := paramsMap["properties"].(map[string]any); !ok || props == nil {
		t.Errorf("parameters.properties = %T (%v), want empty object {}", paramsMap["properties"], paramsMap["properties"])
	}
	if _, hasSchema := paramsMap["$schema"]; hasSchema {
		t.Errorf("$schema should be stripped from parameters: %v", paramsMap)
	}

	// 2. With API key: Authorization: Bearer <key> must be sent.
	withAuthProv, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: gw.URL + "/v1",
		APIKey:  "gw-secret-token",
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewAgentGatewayProvider(auth): %v", err)
	}
	if _, err := withAuthProv.GenerateTurn(t.Context(), &eval.TurnRequest{
		Messages: []eval.ConversationMessage{{Role: "user", Text: "Ping"}},
	}); err != nil {
		t.Fatalf("GenerateTurn(auth): %v", err)
	}
	if gotAuth != "Bearer gw-secret-token" {
		t.Errorf("Authorization = %q, want Bearer gw-secret-token", gotAuth)
	}
}

func TestAgentGatewayParallelToolCallsAndTokenUsageInLoop(t *testing.T) {
	t.Parallel()

	mcpSrv := newMockMCPServer(t, false, nil)
	mcpClient := eval.NewClient(mcpSrv.URL+"/mcp", "", 5*time.Second)

	var capturedRequests []map[string]any
	gw := newParallelCallsMockGateway(t, &capturedRequests)

	agentProv, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: gw.URL,
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("agentProv: %v", err)
	}
	judgeProv, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: gw.URL,
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("judgeProv: %v", err)
	}

	rep, err := eval.RunAgentSuite(t.Context(), mcpClient, agentProv, judgeProv, []eval.Case{{
		ID:            "parallel_calls",
		Category:      "multi_hop",
		Prompt:        "Check current week and Superflex rankings.",
		MustCallTools: []string{"get_nfl_state", "get_rankings"},
		ExpectedArgs:  map[string]map[string]any{"get_rankings": {"superflex": true}},
		Rubric:        "State week 16 and Josh Allen.",
	}}, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}

	assertParallelGatewayReport(t, rep)
	turn2Msgs, _ := capturedRequests[1]["messages"].([]any)
	assertGatewayToolMessagesMatch(t, turn2Msgs)
}

func newParallelCallsMockGateway(t *testing.T, capturedRequests *[]map[string]any) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	turnNum := 0

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		*capturedRequests = append(*capturedRequests, body)
		turnNum++
		curr := turnNum
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch curr {
		case 1:
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o-2026-08",
				"choices": [{
					"message": {
						"role": "assistant",
						"content": null,
						"tool_calls": [
							{"id": "call_nfl_1", "type": "function", "function": {"name": "get_nfl_state", "arguments": ""}},
							{"id": "call_rnk_2", "type": "function", "function": {"name": "get_rankings", "arguments": "{\"superflex\":true}"}}
						]
					}
				}],
				"usage": {"prompt_tokens": 200, "completion_tokens": 40, "total_tokens": 240}
			}`))
		case 2:
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o-2026-08",
				"choices": [{"message": {"role": "assistant", "content": "It is Week 16 of 2026 and Josh Allen is #1 (9999)."}}],
				"usage": {"prompt_tokens": 310, "completion_tokens": 25, "total_tokens": 335}
			}`))
		default:
			judgeJSON := `{\"score\":5,\"grounded\":true,\"complete\":true,\"reasoning\":\"Accurate.\"}`
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o-mini-judge",
				"choices": [{"message": {"role": "assistant", "content": "` + judgeJSON + `"}}],
				"usage": {"prompt_tokens": 400, "completion_tokens": 30, "total_tokens": 430}
			}`))
		}
	}))
	t.Cleanup(gw.Close)
	return gw
}

func assertParallelGatewayReport(t *testing.T, rep *eval.AgentReport) {
	t.Helper()
	if rep.Provider != "agentgateway" || rep.Model != "gpt-4o" || rep.JudgeProvider != "agentgateway" || rep.JudgeModel != "gpt-4o-mini" {
		t.Errorf("unexpected provider/model metadata: %+v", rep)
	}
	if rep.PassCount != 1 || rep.Cases[0].ToolCalls != 2 {
		t.Fatalf("expected pass with 2 parallel tool calls, got %+v", rep.Cases[0])
	}
	if rep.TokenUsage.PromptTokens != 510 || rep.TokenUsage.CompletionTokens != 65 || rep.TokenUsage.TotalTokens != 575 {
		t.Errorf("unexpected agent TokenUsage: %+v (want 510/65/575)", rep.TokenUsage)
	}
	if rep.JudgeTokenUsage.TotalTokens != 430 {
		t.Errorf("unexpected JudgeTokenUsage: %+v (want 430)", rep.JudgeTokenUsage)
	}

	var scorecard bytes.Buffer
	if err := eval.WriteScorecard(&scorecard, &eval.Report{
		Mode:  "agent",
		Agent: rep,
	}); err != nil {
		t.Fatalf("WriteScorecard: %v", err)
	}
	if !strings.Contains(scorecard.String(), "agentgateway/gpt-4o") || !strings.Contains(scorecard.String(), "Tokens: agent=575") {
		t.Errorf("scorecard missing provider/model or token summary:\n%s", scorecard.String())
	}
}

func assertGatewayToolMessagesMatch(t *testing.T, turn2Msgs []any) {
	t.Helper()
	var toolMsgs []map[string]any
	for _, raw := range turn2Msgs {
		m, _ := raw.(map[string]any)
		if m["role"] == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
	}
	if len(toolMsgs) != 2 {
		t.Fatalf("got %d role=tool messages in turn 2, want 2: %v", len(toolMsgs), turn2Msgs)
	}
	if toolMsgs[0]["tool_call_id"] != "call_nfl_1" || toolMsgs[0]["name"] != "get_nfl_state" {
		t.Errorf("toolMsgs[0] = %v", toolMsgs[0])
	}
	if toolMsgs[1]["tool_call_id"] != "call_rnk_2" || toolMsgs[1]["name"] != "get_rankings" {
		t.Errorf("toolMsgs[1] = %v", toolMsgs[1])
	}
}

func TestAgentGatewayMalformedToolArgsSelfCorrection(t *testing.T) {
	t.Parallel()

	mcpSrv := newMockMCPServer(t, false, nil)
	mcpClient := eval.NewClient(mcpSrv.URL+"/mcp", "", 5*time.Second)

	var mu sync.Mutex
	var capturedTurn2 map[string]any
	turn := 0

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		turn++
		curr := turn
		if curr == 2 {
			capturedTurn2 = body
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch curr {
		case 1:
			// Model emits truncated/non-JSON arguments on turn 1!
			_, _ = w.Write([]byte(`{
				"model": "qwen-coder",
				"choices": [{
					"message": {
						"role": "assistant",
						"tool_calls": [
							{"id": "bad_call_1", "type": "function", "function": {"name": "get_rankings", "arguments": "{superflex: true"}}
						]
					}
				}]
			}`))
		case 2:
			// Model sees the JSON parse error in role=tool and self-corrects!
			_, _ = w.Write([]byte(`{
				"model": "qwen-coder",
				"choices": [{
					"message": {
						"role": "assistant",
						"tool_calls": [
							{"id": "good_call_2", "type": "function", "function": {"name": "get_rankings", "arguments": "{\"superflex\": true}"}}
						]
					}
				}]
			}`))
		case 3:
			_, _ = w.Write([]byte(`{
				"model": "qwen-coder",
				"choices": [{"message": {"role": "assistant", "content": "Josh Allen is #1 in Superflex."}}]
			}`))
		default:
			judgeJSON := `{\"score\":5,\"grounded\":true,\"complete\":true,\"reasoning\":\"Recovered cleanly.\"}`
			_, _ = w.Write([]byte(`{
				"model": "judge-model",
				"choices": [{"message": {"role": "assistant", "content": "` + judgeJSON + `"}}]
			}`))
		}
	}))
	t.Cleanup(gw.Close)

	prov, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
		BaseURL: gw.URL,
		Model:   "qwen-coder",
	})
	if err != nil {
		t.Fatalf("NewAgentGatewayProvider: %v", err)
	}

	rep, err := eval.RunAgentSuite(t.Context(), mcpClient, prov, prov, []eval.Case{{
		ID:            "malformed_self_correct",
		Category:      "single_tool",
		Prompt:        "Top SF player?",
		MustCallTools: []string{"get_rankings"},
		ExpectedArgs:  map[string]map[string]any{"get_rankings": {"superflex": true}},
		Rubric:        "Name Josh Allen.",
	}}, eval.AgentOptions{})
	if err != nil {
		t.Fatalf("RunAgentSuite: %v", err)
	}

	got := rep.Cases[0]
	if got.FirstTryArgValid {
		t.Errorf("FirstTryArgValid = true, want false after malformed turn-1 JSON")
	}
	if got.UnexpectedToolErrors != 1 || got.ToolCalls != 2 {
		t.Errorf("unexpected tool call/error counts: calls=%d unexpectedErrs=%d", got.ToolCalls, got.UnexpectedToolErrors)
	}
	if got.Status != eval.StatusWarn {
		t.Errorf("status = %s, want warn (recovered on retry with 5/5 grounded answer)", got.Status)
	}

	// Confirm the malformed argument error was fed back to the model in turn 2 with matching tool_call_id.
	rawTurn2JSON, marshalErr := json.Marshal(capturedTurn2)
	if marshalErr != nil {
		t.Fatalf("marshal capturedTurn2: %v", marshalErr)
	}
	turn2Str := string(rawTurn2JSON)
	if !strings.Contains(turn2Str, "bad_call_1") || !strings.Contains(turn2Str, "invalid JSON in tool call arguments") {
		t.Errorf("turn 2 did not feed parse error back to model: %s", turn2Str)
	}
}

// gatewayRule makes the mock gateway reject every request that carries field.
type gatewayRule struct {
	field   string
	status  int
	message string
}

// scriptedGateway is a mock /chat/completions endpoint. It applies its rules first, then answers each accepted
// request with the next reply (the last one repeats), and records every request body.
type scriptedGateway struct {
	rules    []gatewayRule
	replies  []string
	mu       sync.Mutex
	accepted int
	requests []map[string]any
}

func (g *scriptedGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, body)
	w.Header().Set("Content-Type", "application/json")
	for _, rule := range g.rules {
		if _, ok := body[rule.field]; ok {
			w.WriteHeader(rule.status)
			_, _ = w.Write([]byte(`{"error":{"message":"` + rule.message + `"}}`))
			return
		}
	}
	_, _ = w.Write([]byte(g.replies[min(g.accepted, len(g.replies)-1)]))
	g.accepted++
}

func newScriptedGatewayProvider(t *testing.T, g *scriptedGateway) *eval.AgentGatewayProvider {
	t.Helper()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	prov, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{BaseURL: srv.URL, Model: "test-model"})
	if err != nil {
		t.Fatalf("NewAgentGatewayProvider: %v", err)
	}
	return prov
}

const gatewayTextReply = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`

// Newer Claude and GPT-5 models reject temperature 0, and a gateway may translate json_object into something the
// backend rejects without naming response_format, or answer 422.
func TestAgentGatewayRetriesWithoutRejectedOptions(t *testing.T) {
	t.Parallel()

	temperature := gatewayRule{"temperature", http.StatusBadRequest, "`temperature` is deprecated for this model."}
	schema := gatewayRule{
		"response_format", http.StatusBadRequest,
		"output_config.format.schema: For 'object' type, 'additionalProperties' must be explicitly set to false",
	}
	cases := []struct {
		name     string
		rules    []gatewayRule
		jsonMode bool
		requests int // for the first turn; the next one must not repeat the rejected request
	}{
		{name: "temperature", rules: []gatewayRule{temperature}, requests: 2},
		{name: "json mode, other wording", rules: []gatewayRule{schema}, jsonMode: true, requests: 2},
		{
			name:     "json mode, 422",
			rules:    []gatewayRule{{"response_format", http.StatusUnprocessableEntity, "missing field `value`"}},
			jsonMode: true, requests: 2,
		},
		{name: "both", rules: []gatewayRule{temperature, schema}, jsonMode: true, requests: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gw := &scriptedGateway{rules: tc.rules, replies: []string{gatewayTextReply}}
			prov := newScriptedGatewayProvider(t, gw)
			req := &eval.TurnRequest{Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}}, JSONMode: tc.jsonMode}
			for turn := range 2 {
				if _, err := prov.GenerateTurn(t.Context(), req); err != nil {
					t.Fatalf("turn %d: %v", turn+1, err)
				}
				if want := tc.requests + turn; len(gw.requests) != want {
					t.Fatalf("after turn %d the gateway got %d requests, want %d", turn+1, len(gw.requests), want)
				}
			}
			if _, sent := gw.requests[0]["temperature"]; !sent {
				t.Errorf("the first request must still ask for temperature 0: %v", gw.requests[0])
			}
		})
	}
}

func TestAgentGatewayReturnsOtherRejections(t *testing.T) {
	t.Parallel()

	gw := &scriptedGateway{rules: []gatewayRule{{"messages", http.StatusBadRequest, "context length exceeded"}}}
	prov := newScriptedGatewayProvider(t, gw)
	_, err := prov.GenerateTurn(t.Context(), &eval.TurnRequest{Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}}})
	if !errors.Is(err, eval.ErrLLMHTTP) || !strings.Contains(err.Error(), "context length exceeded") {
		t.Errorf("err = %v, want the gateway's rejection", err)
	}
	if len(gw.requests) != 1 {
		t.Errorf("gateway got %d requests, want 1", len(gw.requests))
	}
}

// Gemini 3 rejects a turn whose tool call comes back without its thought signature, DeepSeek one without the
// reasoning_content that came with the call.
func TestAgentGatewayReturnsProviderStateWithToolCalls(t *testing.T) {
	t.Parallel()

	gw := &scriptedGateway{replies: []string{
		`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"reasoning_content":"Need the week. ",` +
			`"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_nfl_state","arguments":"{}"},` +
			`"extra_content":{"google":{"thought_signature":"c2ln+/="}}},` +
			`{"id":"c2","type":"function","function":{"name":"get_rankings","arguments":"{}"}}]}}]}`,
		gatewayTextReply,
		`{"choices":[{"message":{"content":"{\"score\":5,\"grounded\":true,\"complete\":true,\"reasoning\":\"ok\"}"}}]}`,
	}}
	prov := newScriptedGatewayProvider(t, gw)
	mcp := eval.NewClient(newMockMCPServer(t, false, nil).URL+"/mcp", "", 5*time.Second)
	rep, err := eval.RunAgentSuite(t.Context(), mcp, prov, nil, []eval.Case{{
		ID: "state", Category: "single_tool", Prompt: "Which week is it?", Rubric: "Week 16.",
	}}, eval.AgentOptions{})
	if err != nil || rep.PassCount != 1 {
		t.Fatalf("RunAgentSuite: err=%v report=%+v", err, rep)
	}

	history, _ := gw.requests[1]["messages"].([]any)
	assistant, _ := history[2].(map[string]any)
	if assistant["role"] != "assistant" || assistant["reasoning_content"] != "Need the week. " {
		t.Errorf("reasoning_content was not returned unchanged: %v", assistant)
	}
	calls, _ := assistant["tool_calls"].([]any)
	first, _ := calls[0].(map[string]any)
	extra, _ := first["extra_content"].(map[string]any)
	google, _ := extra["google"].(map[string]any)
	if google["thought_signature"] != "c2ln+/=" {
		t.Errorf("extra_content was not returned unchanged: %v", first)
	}
	if second, _ := calls[1].(map[string]any); second["extra_content"] != nil {
		t.Errorf("second call got extra_content that the model did not send: %v", second)
	}
}

// A reply that was blocked, cut off or broken by the provider is no answer to grade.
func TestProvidersRejectIncompleteReplies(t *testing.T) {
	t.Parallel()

	gateway := func(t *testing.T, reply string) eval.Provider {
		t.Helper()
		return newScriptedGatewayProvider(t, &scriptedGateway{replies: []string{reply}})
	}
	gemini := func(t *testing.T, reply string) eval.Provider {
		t.Helper()
		srv := httptest.NewServer(&scriptedGateway{replies: []string{reply}})
		t.Cleanup(srv.Close)
		prov, err := eval.NewGeminiProvider("test-key", "", srv.URL, 5*time.Second)
		if err != nil {
			t.Fatalf("NewGeminiProvider: %v", err)
		}
		return prov
	}
	cases := []struct {
		name     string
		provider func(*testing.T, string) eval.Provider
		reply    string
		reason   string
	}{
		{"gateway blocked", gateway, `{"choices":[{"finish_reason":"content_filter","message":{"content":null}}]}`, "content_filter"},
		{"gateway cut off", gateway, `{"choices":[{"finish_reason":"length","message":{"content":"The top"}}]}`, "length"},
		{
			"gateway upstream error", gateway,
			`{"choices":[{"error":{"code":502,"message":"upstream died"},"message":{"content":""}}]}`, "upstream died",
		},
		{
			"gemini malformed call", gemini,
			`{"candidates":[{"content":{},"finishReason":"MALFORMED_FUNCTION_CALL","finishMessage":"Malformed function call: x"}]}`,
			"MALFORMED_FUNCTION_CALL",
		},
		{
			"gemini cut off", gemini,
			`{"candidates":[{"content":{"parts":[{"text":"The top"}]},"finishReason":"MAX_TOKENS"}]}`, "MAX_TOKENS",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := tc.provider(t, tc.reply).GenerateTurn(t.Context(), &eval.TurnRequest{
				Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}},
			})
			if !errors.Is(err, eval.ErrIncompleteResponse) || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("err = %v, want ErrIncompleteResponse naming %s", err, tc.reason)
			}
		})
	}
}

// net/http strips only Authorization and cookies when a redirect leaves the host, so API keys in other headers
// would follow it, and on a 307 the prompts as well.
func TestProvidersKeepSecretsOnConfiguredHost(t *testing.T) {
	t.Parallel()

	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
	t.Cleanup(other.Close)
	// The same machine under another host name, which net/http treats as another host.
	otherHost := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)

	newProvider := map[string]func(string) (eval.Provider, error){
		"gateway": func(url string) (eval.Provider, error) {
			return eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
				BaseURL: url, Model: "m", Headers: map[string]string{"X-Api-Key": "hdr-secret"},
			})
		},
		"gemini": func(url string) (eval.Provider, error) {
			return eval.NewGeminiProvider("test-key", "", url, 5*time.Second)
		},
	}
	redirecting := func(t *testing.T, target string) string {
		t.Helper()
		mux := http.NewServeMux()
		mux.Handle("/moved", &scriptedGateway{replies: []string{
			`{"choices":[{"message":{"content":"ok"}}],"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`,
		}})
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	req := &eval.TurnRequest{Messages: []eval.ConversationMessage{{Role: "user", Text: "Hi"}}}
	for name, newProv := range newProvider {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			away, awayErr := newProv(redirecting(t, otherHost))
			same, sameErr := newProv(redirecting(t, "/moved"))
			if awayErr != nil || sameErr != nil {
				t.Fatalf("new provider: %v, %v", awayErr, sameErr)
			}
			if _, err := away.GenerateTurn(t.Context(), req); !errors.Is(err, eval.ErrLLMHTTP) || leaked.Load() != 0 {
				t.Errorf("redirect to another host: err=%v, requests there=%d; want ErrLLMHTTP and none", err, leaked.Load())
			}
			if _, err := same.GenerateTurn(t.Context(), req); err != nil {
				t.Errorf("redirect on the same host: %v", err)
			}
		})
	}
}
