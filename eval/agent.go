package eval

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMaxAgentTurns = 10
	warnToolCallCount    = 10
	expectedArgsAnyOf    = "any_of"

	// agentNeutralSystemPrompt intentionally provides ZERO hand-written skill hints,
	// tool names, argument values, or workflow recipes so Layer 2 measures true
	// out-of-the-box MCP schema and description ergonomics.
	agentNeutralSystemPrompt = "You are a fantasy football assistant. Use the available tools to answer the user's " +
		"question accurately based on the returned tool data. Do not fabricate stats, rankings, roster holdings, " +
		"trade values, or news that are not supported by tool outputs. If the tools do not contain the requested " +
		"information, clearly state what cannot be verified."
)

// AgentOptions configures Layer 2 trajectory execution.
type AgentOptions struct {
	UserID     string
	LeagueID   string
	CaseFilter string
	Category   string
	MaxTurns   int
}

type caseRunOutcome struct {
	trajectory    []TrajectoryStep
	finalAnswer   string
	answeredModel string
	usage         TokenUsage
	latencyMs     int64
	totalPayload  int
	outOfTurns    string // set when the agent was still calling tools at the turn limit
	loopErr       error
}

// FilterCases returns the subset of cases matching idFilter and categoryFilter,
// or ErrNoMatchingCases when the filter matches nothing.
func FilterCases(cases []Case, idFilter, categoryFilter string) ([]Case, error) {
	if strings.TrimSpace(idFilter) == "" && strings.TrimSpace(categoryFilter) == "" {
		if len(cases) == 0 {
			return nil, fmt.Errorf("%w: case suite is empty", ErrNoMatchingCases)
		}
		return cases, nil
	}
	out := make([]Case, 0, len(cases))
	for i := range cases {
		c := &cases[i]
		if matchesCaseFilter(c.ID, c.Category, idFilter, categoryFilter) {
			out = append(out, *c)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: case=%q category=%q matched 0 of %d cases",
			ErrNoMatchingCases, idFilter, categoryFilter, len(cases))
	}
	return out, nil
}

// matchesCaseFilter reports whether --case and --category select a case. An empty filter selects all.
func matchesCaseFilter(id, category, idFilter, categoryFilter string) bool {
	idFilter = strings.TrimSpace(idFilter)
	categoryFilter = strings.TrimSpace(categoryFilter)
	return strings.Contains(id, idFilter) && (categoryFilter == "" || strings.EqualFold(category, categoryFilter))
}

// placeholder is a ${...} name in cases.yaml with its discovered value. A case that uses an unknown one can't run.
type placeholder struct {
	name  string
	value string
	known bool
}

// RunAgentSuite executes all matching Layer 2 cases against client using agentProvider and judgeProvider.
// When ctx is canceled it returns the cases that finished together with the error.
func RunAgentSuite(
	ctx context.Context,
	client *Client,
	agentProvider Provider,
	judgeProvider Provider,
	cases []Case,
	opts AgentOptions,
) (*AgentReport, error) {
	start := time.Now()
	if opts.MaxTurns <= 0 {
		opts.MaxTurns = defaultMaxAgentTurns
	}
	if judgeProvider == nil {
		judgeProvider = agentProvider
	}

	filtered, err := FilterCases(cases, opts.CaseFilter, opts.Category)
	if err != nil {
		return nil, err
	}

	disc, tools, _, err := DiscoverContext(ctx, client, opts.UserID, opts.LeagueID)
	if err != nil {
		return nil, fmt.Errorf("discover mcp context and tools: %w", err)
	}
	placeholders := casePlaceholders(&disc)

	toolsByName := make(map[string]ToolDef, len(tools))
	for _, t := range tools {
		toolsByName[t.Name] = t
	}

	results := make([]CaseResult, 0, len(filtered))
	var totalJudgeUsage TokenUsage
	var runErr error
	for i := range filtered {
		var res CaseResult
		var judgeUsage TokenUsage
		if expanded, missing := expandCasePlaceholders(&filtered[i], placeholders); len(missing) > 0 {
			res = undiscoveredCaseResult(&filtered[i], missing, disc.failedCalls)
		} else {
			res, judgeUsage = runSingleCase(ctx, client, agentProvider, judgeProvider, tools, toolsByName, &expanded, opts.MaxTurns)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// This case failed because the run was canceled, which says nothing about the agent.
			runErr = fmt.Errorf("interrupted after %d of %d cases: %w", len(results), len(filtered), ctxErr)
			break
		}
		totalJudgeUsage.Add(judgeUsage)
		results = append(results, res)
	}

	report := summarizeAgentReport(client.Endpoint(), agentProvider.Name(), judgeProvider.Name(), start, results, totalJudgeUsage)
	report.CaseFilter = strings.TrimSpace(opts.CaseFilter)
	report.CategoryFilter = strings.TrimSpace(opts.Category)
	return report, runErr
}

func casePlaceholders(disc *DiscoveredContext) []placeholder {
	sfLeagueID := disc.SuperflexLeagueID
	sfLeagueName := disc.SuperflexLeagueName
	if sfLeagueID == "" {
		sfLeagueID = disc.LeagueID
		sfLeagueName = disc.LeagueName
	}
	return []placeholder{
		{"${USER_ID}", disc.UserID, disc.UserID != ""},
		{"${USERNAME}", disc.Username, disc.Username != ""},
		{"${LEAGUE_ID}", disc.LeagueID, disc.LeagueID != ""},
		{"${LEAGUE_NAME}", disc.LeagueName, true}, // only ever shown next to the id
		{"${SUPERFLEX_LEAGUE_ID}", sfLeagueID, sfLeagueID != ""},
		{"${SUPERFLEX_LEAGUE_NAME}", sfLeagueName, true},
		{"${LEAGUEMATE_USERNAME}", disc.LeaguemateUsername, disc.LeaguemateUsername != ""},
		{"${SAMPLE_PLAYER_ID}", disc.SamplePlayerID, disc.SamplePlayerID != ""},
		{"${CURRENT_SEASON}", disc.CurrentSeason, disc.CurrentSeason != ""},
		{"${CURRENT_WEEK}", strconv.Itoa(disc.CurrentWeek), disc.CurrentSeason != ""}, // week 0 is valid between seasons
	}
}

// undiscoveredCaseResult reports a case that was not run because its prompt would lack an id or a name. The failed
// discovery calls, if any, say why.
func undiscoveredCaseResult(c *Case, missing, failedCalls []string) CaseResult {
	reasons := append([]string{"not run: discovery found no value for " + strings.Join(missing, ", ")}, failedCalls...)
	return CaseResult{
		ID:             c.ID,
		Category:       c.Category,
		Prompt:         c.Prompt,
		Status:         StatusError,
		Error:          strings.Join(reasons, "; "),
		FailureReasons: reasons,
	}
}

// expandCasePlaceholders fills in the values, and lists the placeholders in c that have none.
func expandCasePlaceholders(c *Case, values []placeholder) (Case, []string) {
	text := fmt.Sprint(c.Prompt, c.Context, c.Rubric, c.ExpectedArgs)
	var missing []string
	oldNew := make([]string, 0, 2*len(values))
	for _, v := range values {
		oldNew = append(oldNew, v.name, v.value)
		if !v.known && strings.Contains(text, v.name) {
			missing = append(missing, v.name)
		}
	}
	replacer := strings.NewReplacer(oldNew...)
	out := *c
	out.Prompt = replacer.Replace(c.Prompt)
	out.Context = replacer.Replace(c.Context)
	out.Rubric = replacer.Replace(c.Rubric)
	if len(c.ExpectedArgs) > 0 {
		out.ExpectedArgs = make(map[string]map[string]any, len(c.ExpectedArgs))
		for toolName, argsMap := range c.ExpectedArgs {
			out.ExpectedArgs[toolName] = expandArgMap(argsMap, replacer)
		}
	}
	return out, missing
}

func expandArgMap(args map[string]any, replacer *strings.Replacer) map[string]any {
	out := maps.Clone(args)
	for k, v := range out {
		out[k] = expandArgValue(v, replacer)
	}
	return out
}

func expandArgValue(value any, replacer *strings.Replacer) any {
	switch v := value.(type) {
	case string:
		return replacer.Replace(v)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = expandArgValue(v[i], replacer)
		}
		return out
	case map[string]any:
		return expandArgMap(v, replacer)
	default:
		return value
	}
}

func runSingleCase(
	ctx context.Context,
	client *Client,
	agentProvider Provider,
	judgeProvider Provider,
	tools []ToolDef,
	toolsByName map[string]ToolDef,
	evalCase *Case,
	maxTurns int,
) (CaseResult, TokenUsage) {
	caseStart := time.Now()
	userText := evalCase.Prompt
	if strings.TrimSpace(evalCase.Context) != "" {
		userText = evalCase.Prompt + "\n\nContext: " + evalCase.Context
	}

	messages := []ConversationMessage{
		{Role: roleUser, Text: userText},
	}
	var outcome caseRunOutcome
	answered := false

	for turn := 1; turn <= maxTurns; turn++ {
		resp, err := agentProvider.GenerateTurn(ctx, &TurnRequest{
			SystemPrompt: agentNeutralSystemPrompt,
			Messages:     messages,
			Tools:        tools,
			Temperature:  0.0,
		})
		if err != nil {
			outcome.loopErr = fmt.Errorf("agent provider error: %w", err)
			break
		}
		outcome.usage.Add(resp.Usage)
		if resp.ModelVersion != "" {
			outcome.answeredModel = resp.ModelVersion
		}
		messages = append(messages, ConversationMessage{
			Role:             roleModel,
			Text:             resp.Text,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
			RawModelContent:  resp.RawModelContent,
		})
		if len(resp.ToolCalls) == 0 {
			outcome.finalAnswer = resp.Text
			answered = true
			break
		}

		toolResponses := make([]ToolResponseItem, 0, len(resp.ToolCalls))
		for i := range resp.ToolCalls {
			step, respItem, mcpErr := executeAgentToolCall(ctx, client, turn, &resp.ToolCalls[i], toolsByName)
			outcome.totalPayload += step.PayloadBytes
			outcome.trajectory = append(outcome.trajectory, step)
			toolResponses = append(toolResponses, respItem)
			if mcpErr != nil {
				outcome.loopErr = fmt.Errorf("mcp server error: %w", mcpErr)
				break
			}
		}
		if outcome.loopErr != nil {
			break
		}
		messages = append(messages, ConversationMessage{
			Role:          roleTool,
			ToolResponses: toolResponses,
		})
	}

	if !answered && outcome.loopErr == nil {
		outcome.outOfTurns = fmt.Sprintf("no final answer within %d turns", maxTurns)
	}

	outcome.latencyMs = time.Since(caseStart).Milliseconds()
	return scoreCaseExecution(ctx, judgeProvider, evalCase, toolsByName, &outcome)
}

// executeAgentToolCall runs one tool call. The error is set only when the MCP server gave no valid answer; a tool's own
// error and a rejected argument are results that the agent gets to see.
func executeAgentToolCall(
	ctx context.Context,
	client *Client,
	turn int,
	tc *ToolCall,
	toolsByName map[string]ToolDef,
) (TrajectoryStep, ToolResponseItem, error) {
	// Malformed/non-JSON tool arguments from the model: record as an unexpected first-try
	// argument error and feed the error back to the model so self-correction can be measured.
	if tc.ArgParseError != "" {
		msg := "Error: " + tc.ArgParseError
		return TrajectoryStep{
			Turn:         turn,
			Tool:         tc.Name,
			IsError:      true,
			IsRPCError:   true,
			ErrorMessage: msg,
		}, ToolResponseItem{
			ID:      tc.ID,
			Name:    tc.Name,
			Content: map[string]any{keyError: msg},
		}, nil
	}

	// Safety interceptor: block EVERY tool that does not explicitly declare annotations.readOnlyHint=true.
	tDef, exists := toolsByName[tc.Name]
	if !exists || !tDef.IsReadOnly() {
		reason := "tool does not declare annotations.readOnlyHint=true"
		if !exists {
			reason = "tool is not in tools/list (cannot verify readOnlyHint)"
		}
		msg := fmt.Sprintf("Error: %s blocked by eval safety harness: %s", tc.Name, reason)
		return TrajectoryStep{
			Turn:         turn,
			Tool:         tc.Name,
			Args:         tc.Args,
			IsError:      true,
			ErrorMessage: msg,
		}, ToolResponseItem{
			ID:      tc.ID,
			Name:    tc.Name,
			Content: map[string]any{keyError: msg},
		}, nil
	}

	metrics, err := client.CallTool(ctx, tc.Name, tc.Args)
	if err != nil {
		errMsg := err.Error()
		var lat int64
		if metrics != nil {
			lat = metrics.LatencyMs
		}
		return TrajectoryStep{
			Turn:         turn,
			Tool:         tc.Name,
			Args:         tc.Args,
			LatencyMs:    lat,
			IsError:      true,
			ErrorMessage: errMsg,
		}, ToolResponseItem{
			ID:      tc.ID,
			Name:    tc.Name,
			Content: map[string]any{keyError: errMsg},
		}, err
	}

	step := TrajectoryStep{
		Turn:         turn,
		Tool:         tc.Name,
		Args:         tc.Args,
		LatencyMs:    metrics.LatencyMs,
		PayloadBytes: metrics.PayloadBytes,
		IsError:      metrics.IsError,
		IsRPCError:   metrics.IsRPCError,
	}
	if metrics.IsError {
		step.ErrorMessage = metrics.ErrorText
		return step, ToolResponseItem{
			ID:      tc.ID,
			Name:    tc.Name,
			Content: map[string]any{keyError: metrics.ErrorText},
		}, nil
	}
	step.Output = metrics.Output
	return step, ToolResponseItem{
		ID:      tc.ID,
		Name:    tc.Name,
		Content: map[string]any{"result": metrics.Output},
	}, nil
}

func scoreCaseExecution(
	ctx context.Context,
	judgeProvider Provider,
	evalCase *Case,
	toolsByName map[string]ToolDef,
	outcome *caseRunOutcome,
) (CaseResult, TokenUsage) {
	recall, precision, missing, forbidden := computeToolSelectionMetrics(evalCase, outcome.trajectory)
	unmatchedArgs := checkExpectedArgs(evalCase.ExpectedArgs, outcome.trajectory, toolsByName)
	totalErrors, unexpectedErrors := countToolErrors(outcome.trajectory, evalCase.AllowToolErrors)
	firstTryValid := unexpectedErrors == 0

	base := CaseResult{
		ID:                   evalCase.ID,
		Category:             evalCase.Category,
		Prompt:               evalCase.Prompt,
		AnsweredModel:        outcome.answeredModel,
		Recall:               recall,
		Precision:            precision,
		MissingTools:         missing,
		ForbiddenCalled:      forbidden,
		UnmatchedArgs:        unmatchedArgs,
		ToolCalls:            len(outcome.trajectory),
		ToolErrors:           totalErrors,
		UnexpectedToolErrors: unexpectedErrors,
		FirstTryArgValid:     firstTryValid,
		LatencyMs:            outcome.latencyMs,
		TotalPayloadBytes:    outcome.totalPayload,
		TokenUsage:           outcome.usage,
		Answer:               outcome.finalAnswer,
		Trajectory:           outcome.trajectory,
	}

	// Infrastructure / provider / judge errors (429, timeouts, malformed judge JSON, an MCP server that
	// doesn't answer) are reported as StatusError and excluded from aggregate scored metrics.
	if outcome.loopErr != nil {
		base.Status = StatusError
		base.Error = outcome.loopErr.Error()
		base.FailureReasons = []string{base.Error}
		return base, TokenUsage{}
	}

	failures := buildFailureReasons(missing, forbidden, unmatchedArgs, unexpectedErrors)
	if outcome.outOfTurns != "" {
		base.Status = StatusFail
		base.Judge = JudgeVerdict{Score: 1, Reasoning: "Not judged: " + outcome.outOfTurns + "."}
		base.FailureReasons = append([]string{outcome.outOfTurns}, failures...)
		return base, TokenUsage{}
	}

	judgeOut, judgeErr := JudgeAnswer(ctx, judgeProvider, evalCase, outcome.trajectory, outcome.finalAnswer)
	base.JudgeAnsweredModel = judgeOut.AnsweredModel
	if judgeErr != nil {
		base.Status = StatusError
		base.Error = "judge error: " + judgeErr.Error()
		base.FailureReasons = []string{base.Error}
		return base, judgeOut.Usage
	}

	base.Judge = judgeOut.Verdict
	if !judgeOut.Verdict.Grounded {
		failures = append(failures, "answer failed groundedness check")
	}
	base.FailureReasons = failures
	base.Status = classifyCaseStatus(missing, forbidden, unmatchedArgs, firstTryValid, len(outcome.trajectory), judgeOut.Verdict)
	return base, judgeOut.Usage
}

func countToolErrors(trajectory []TrajectoryStep, allowedTools []string) (int, int) {
	total := 0
	unexpected := 0
	for i := range trajectory {
		step := &trajectory[i]
		if !step.IsError {
			continue
		}
		total++
		if isAllowedDomainToolError(step, allowedTools) {
			continue
		}
		unexpected++
	}
	return total, unexpected
}

// isAllowedDomainToolError returns true when a tool is listed in allow_tool_errors AND the error
// is an application-level tool error rather than a JSON-RPC schema/argument error (-32602).
func isAllowedDomainToolError(step *TrajectoryStep, allowedTools []string) bool {
	if step.IsRPCError || !slices.Contains(allowedTools, step.Tool) {
		return false
	}
	lower := strings.ToLower(step.ErrorMessage)
	schemaFailures := []string{
		"missing required argument",
		"invalid argument",
		"unknown argument",
		"tool not found",
	}
	for _, pat := range schemaFailures {
		if strings.Contains(lower, pat) {
			return false
		}
	}
	return true
}

func buildFailureReasons(
	missing, forbidden, unmatchedArgs []string,
	unexpectedErrors int,
) []string {
	var reasons []string
	if len(missing) > 0 {
		reasons = append(reasons, fmt.Sprintf("missing must_call_tools: [%s]", strings.Join(missing, ", ")))
	}
	if len(forbidden) > 0 {
		reasons = append(reasons, fmt.Sprintf("called forbidden_tools: [%s]", strings.Join(forbidden, ", ")))
	}
	if len(unmatchedArgs) > 0 {
		reasons = append(reasons, fmt.Sprintf("unmatched expected_args: [%s]", strings.Join(unmatchedArgs, "; ")))
	}
	if unexpectedErrors > 0 {
		reasons = append(reasons, fmt.Sprintf("%d unexpected tool error(s)/retries during trajectory", unexpectedErrors))
	}
	return reasons
}

func classifyCaseStatus(
	missing, forbidden, unmatchedArgs []string,
	firstTryValid bool,
	callCount int,
	verdict JudgeVerdict,
) Status {
	if len(missing) > 0 ||
		len(forbidden) > 0 ||
		len(unmatchedArgs) > 0 ||
		!verdict.Grounded ||
		verdict.Score <= 2 {
		return StatusFail
	}
	if !firstTryValid || !verdict.Complete || verdict.Score == 3 || callCount > warnToolCallCount {
		return StatusWarn
	}
	return StatusPass
}

// computeToolSelectionMetrics calculates tool recall, precision, missing required tools,
// and invoked forbidden tools. Each entry in must_call_tools can specify alternatives with
// "tool_a|tool_b" when either tool satisfies a workflow hop. A failed call satisfies it only when allow_tool_errors
// expects the error.
func computeToolSelectionMetrics(evalCase *Case, trajectory []TrajectoryStep) (float64, float64, []string, []string) {
	calledSet := make(map[string]bool, len(trajectory))
	answeredSet := make(map[string]bool, len(trajectory))
	for i := range trajectory {
		step := &trajectory[i]
		calledSet[step.Tool] = true
		if !step.IsError || isAllowedDomainToolError(step, evalCase.AllowToolErrors) {
			answeredSet[step.Tool] = true
		}
	}

	var missing []string
	matchedRequired := 0
	relevantSet := make(map[string]bool)

	for _, spec := range evalCase.MustCallTools {
		satisfied := false
		for alt := range strings.SplitSeq(spec, "|") {
			alt = strings.TrimSpace(alt)
			relevantSet[alt] = true
			if answeredSet[alt] {
				satisfied = true
			}
		}
		if satisfied {
			matchedRequired++
		} else {
			missing = append(missing, spec)
		}
	}

	recall := 1.0
	if len(evalCase.MustCallTools) > 0 {
		recall = float64(matchedRequired) / float64(len(evalCase.MustCallTools))
	}

	precision := 1.0
	if len(calledSet) > 0 && len(relevantSet) > 0 {
		hits := 0
		for called := range calledSet {
			if relevantSet[called] {
				hits++
			}
		}
		precision = float64(hits) / float64(len(calledSet))
	}

	var forbidden []string
	for _, f := range evalCase.ForbiddenTools {
		if calledSet[f] {
			forbidden = append(forbidden, f)
		}
	}
	slices.Sort(forbidden)
	return recall, precision, missing, forbidden
}

func checkExpectedArgs(
	expected map[string]map[string]any,
	trajectory []TrajectoryStep,
	toolsByName map[string]ToolDef,
) []string {
	if len(expected) == 0 {
		return nil
	}
	var unmatched []string
	for _, toolSpec := range sortedExpectedKeys(expected) {
		wantArgs := expected[toolSpec]
		alts := strings.Split(toolSpec, "|")
		if !anyCallMatchesArgs(alts, wantArgs, trajectory, toolsByName) {
			for _, k := range sortedKeys(wantArgs) {
				unmatched = append(unmatched, fmt.Sprintf("%s.%s=%v", toolSpec, k, wantArgs[k]))
			}
		}
	}
	return unmatched
}

func sortedExpectedKeys(m map[string]map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func anyCallMatchesArgs(
	toolAlts []string,
	wantArgs map[string]any,
	trajectory []TrajectoryStep,
	toolsByName map[string]ToolDef,
) bool {
	for i := range trajectory {
		step := &trajectory[i]
		if step.IsError || !matchesToolAlt(step.Tool, toolAlts) {
			continue
		}
		tDef := toolsByName[step.Tool]
		if argsMatch(step.Args, wantArgs, &tDef) {
			return true
		}
	}
	return false
}

// argsMatch reports whether a call's arguments, or their schema defaults, hold every wanted value. The key any_of
// holds a list of alternatives, of which one must match.
func argsMatch(got, want map[string]any, tDef *ToolDef) bool {
	for k, wantVal := range want {
		if k == expectedArgsAnyOf {
			if !slices.ContainsFunc(asSlice(wantVal), func(alt any) bool {
				altArgs := asMap(alt)
				return altArgs != nil && argsMatch(got, altArgs, tDef)
			}) {
				return false
			}
			continue
		}
		actualVal := got[k]
		if actualVal == nil {
			actualVal, _ = tDef.ParamDefault(k)
		}
		if !argValueMatches(actualVal, wantVal) {
			return false
		}
	}
	return true
}

func matchesToolAlt(tool string, alts []string) bool {
	for _, alt := range alts {
		if strings.TrimSpace(alt) == tool {
			return true
		}
	}
	return false
}

func argValueMatches(got, want any) bool {
	if got == nil {
		// The caller already looked for a declared default. A flag that is left out without one is off.
		return isFalse(want)
	}
	switch w := want.(type) {
	case bool:
		g, ok := got.(bool)
		return ok && g == w
	case int:
		return numericEqual(got, float64(w))
	case float64:
		return numericEqual(got, w)
	case string:
		if gs, ok := got.(string); ok {
			return strings.EqualFold(strings.TrimSpace(gs), strings.TrimSpace(w)) ||
				strings.Contains(strings.ToLower(gs), strings.ToLower(strings.TrimSpace(w)))
		}
		if gSlice, ok := got.([]any); ok {
			for _, elem := range gSlice {
				if argValueMatches(elem, w) {
					return true
				}
			}
		}
		return false
	case []any:
		for _, elem := range w {
			if !argValueMatches(got, elem) {
				return false
			}
		}
		return true
	default:
		return fmt.Sprintf("%v", got) == fmt.Sprintf("%v", want)
	}
}

func isFalse(v any) bool {
	flag, ok := v.(bool)
	return ok && !flag
}

func numericEqual(got any, want float64) bool {
	switch g := got.(type) {
	case float64:
		return g == want
	case int:
		return float64(g) == want
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(g), 64)
		return err == nil && f == want
	default:
		return false
	}
}

func summarizeAgentReport(
	endpoint, agentName, judgeName string,
	start time.Time,
	cases []CaseResult,
	judgeUsage TokenUsage,
) *AgentReport {
	prov, model := splitProviderModel(agentName)
	jProv, jModel := splitProviderModel(judgeName)
	rep := &AgentReport{
		Endpoint:        endpoint,
		Provider:        prov,
		Model:           model,
		JudgeProvider:   jProv,
		JudgeModel:      jModel,
		StartedAt:       start.UTC(),
		DurationMs:      time.Since(start).Milliseconds(),
		CaseCount:       len(cases),
		JudgeTokenUsage: judgeUsage,
		Cases:           cases,
	}
	if len(cases) == 0 {
		return rep
	}

	answeredSet := make(map[string]bool)
	var sumRecall, sumPrecision, sumCalls, sumLatency, sumJudge float64
	firstTryOK := 0
	groundedOK := 0
	scored := 0

	for i := range cases {
		c := &cases[i]
		rep.TokenUsage.Add(c.TokenUsage)
		if c.AnsweredModel != "" {
			answeredSet[c.AnsweredModel] = true
		}
		if c.JudgeAnsweredModel != "" {
			answeredSet[c.JudgeAnsweredModel] = true
		}
		if c.Status == StatusError {
			rep.ErrorCount++
			continue
		}
		scored++
		switch c.Status {
		case StatusPass:
			rep.PassCount++
		case StatusWarn:
			rep.WarnCount++
		case StatusFail, StatusSkip:
			rep.FailCount++
		case StatusError:
		}
		sumRecall += c.Recall
		sumPrecision += c.Precision
		sumCalls += float64(c.ToolCalls)
		sumLatency += float64(c.LatencyMs)
		sumJudge += float64(c.Judge.Score)
		if c.FirstTryArgValid {
			firstTryOK++
		}
		if c.Judge.Grounded {
			groundedOK++
		}
	}

	if len(answeredSet) > 0 {
		rep.AnsweredModels = sortedBoolMapKeys(answeredSet)
	}
	rep.ScoredCount = scored
	if scored == 0 {
		return rep
	}
	n := float64(scored)
	rep.AvgRecall = sumRecall / n
	rep.AvgPrecision = sumPrecision / n
	rep.FirstTryValidRate = float64(firstTryOK) / n
	rep.AvgToolCalls = sumCalls / n
	rep.AvgLatencyMs = sumLatency / n
	rep.AvgJudgeScore = sumJudge / n
	rep.GroundedRate = float64(groundedOK) / n
	return rep
}

func splitProviderModel(tag string) (string, string) {
	prov, model, ok := strings.Cut(strings.TrimSpace(tag), ":")
	if !ok {
		return "custom", strings.TrimSpace(tag)
	}
	return prov, model
}

func sortedBoolMapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
