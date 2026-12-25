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
	latencyMs     int64
	totalPayload  int
	loopErr       error
}

// FilterCases returns the subset of cases matching idFilter and categoryFilter,
// or ErrNoMatchingCases when the filter matches nothing.
func FilterCases(cases []Case, idFilter, categoryFilter string) ([]Case, error) {
	idFilter = strings.TrimSpace(idFilter)
	categoryFilter = strings.TrimSpace(categoryFilter)
	if idFilter == "" && categoryFilter == "" {
		if len(cases) == 0 {
			return nil, fmt.Errorf("%w: case suite is empty", ErrNoMatchingCases)
		}
		return cases, nil
	}
	out := make([]Case, 0, len(cases))
	for i := range cases {
		c := &cases[i]
		if idFilter != "" && !strings.Contains(c.ID, idFilter) {
			continue
		}
		if categoryFilter != "" && !strings.EqualFold(c.Category, categoryFilter) {
			continue
		}
		out = append(out, *c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: case=%q category=%q matched 0 of %d cases",
			ErrNoMatchingCases, idFilter, categoryFilter, len(cases))
	}
	return out, nil
}

// RunAgentSuite executes all matching Layer 2 cases against client using agentProvider and judgeProvider.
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

	toolsByName := make(map[string]ToolDef, len(tools))
	for _, t := range tools {
		toolsByName[t.Name] = t
	}

	results := make([]CaseResult, 0, len(filtered))
	for i := range filtered {
		expanded := expandCasePlaceholders(&filtered[i], &disc)
		res := runSingleCase(ctx, client, agentProvider, judgeProvider, tools, toolsByName, &expanded, opts.MaxTurns)
		results = append(results, res)
	}

	return summarizeAgentReport(client.Endpoint(), agentProvider.Name(), judgeProvider.Name(), start, results), nil
}

func expandCasePlaceholders(c *Case, disc *DiscoveredContext) Case {
	sfLeagueID := disc.SuperflexLeagueID
	sfLeagueName := disc.SuperflexLeagueName
	if sfLeagueID == "" {
		sfLeagueID = disc.LeagueID
		sfLeagueName = disc.LeagueName
	}
	leaguemate := disc.LeaguemateUsername
	if leaguemate == "" {
		leaguemate = disc.Username
	}
	replacer := strings.NewReplacer(
		"${USER_ID}", disc.UserID,
		"${USERNAME}", disc.Username,
		"${LEAGUE_ID}", disc.LeagueID,
		"${LEAGUE_NAME}", disc.LeagueName,
		"${SUPERFLEX_LEAGUE_ID}", sfLeagueID,
		"${SUPERFLEX_LEAGUE_NAME}", sfLeagueName,
		"${LEAGUEMATE_USERNAME}", leaguemate,
		"${SAMPLE_PLAYER_ID}", disc.SamplePlayerID,
		"${CURRENT_SEASON}", disc.CurrentSeason,
		"${CURRENT_WEEK}", strconv.Itoa(disc.CurrentWeek),
	)
	out := *c
	out.Prompt = replacer.Replace(c.Prompt)
	out.Context = replacer.Replace(c.Context)
	out.Rubric = replacer.Replace(c.Rubric)
	if len(c.ExpectedArgs) > 0 {
		out.ExpectedArgs = make(map[string]map[string]any, len(c.ExpectedArgs))
		for toolName, argsMap := range c.ExpectedArgs {
			cloned := maps.Clone(argsMap)
			for k, v := range cloned {
				if s, ok := v.(string); ok {
					cloned[k] = replacer.Replace(s)
				}
			}
			out.ExpectedArgs[toolName] = cloned
		}
	}
	return out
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
) CaseResult {
	caseStart := time.Now()
	userText := evalCase.Prompt
	if strings.TrimSpace(evalCase.Context) != "" {
		userText = evalCase.Prompt + "\n\nContext: " + evalCase.Context
	}

	messages := []ConversationMessage{
		{Role: roleUser, Text: userText},
	}
	var outcome caseRunOutcome

	for turn := 1; turn <= maxTurns; turn++ {
		resp, err := agentProvider.GenerateTurn(ctx, &TurnRequest{
			SystemPrompt: agentNeutralSystemPrompt,
			Messages:     messages,
			Tools:        tools,
			Temperature:  0.0,
		})
		if err != nil {
			outcome.loopErr = err
			break
		}
		if resp.ModelVersion != "" {
			outcome.answeredModel = resp.ModelVersion
		}
		messages = append(messages, ConversationMessage{
			Role:            roleModel,
			Text:            resp.Text,
			ToolCalls:       resp.ToolCalls,
			RawModelContent: resp.RawModelContent,
		})
		if len(resp.ToolCalls) == 0 {
			outcome.finalAnswer = resp.Text
			break
		}

		toolResponses := make([]ToolResponseItem, 0, len(resp.ToolCalls))
		for _, tc := range resp.ToolCalls {
			step, respItem := executeAgentToolCall(ctx, client, turn, tc, toolsByName)
			outcome.totalPayload += step.PayloadBytes
			outcome.trajectory = append(outcome.trajectory, step)
			toolResponses = append(toolResponses, respItem)
		}
		messages = append(messages, ConversationMessage{
			Role:          roleTool,
			ToolResponses: toolResponses,
		})
	}

	outcome.latencyMs = time.Since(caseStart).Milliseconds()
	return scoreCaseExecution(ctx, judgeProvider, evalCase, toolsByName, &outcome)
}

func executeAgentToolCall(
	ctx context.Context,
	client *Client,
	turn int,
	tc ToolCall,
	toolsByName map[string]ToolDef,
) (TrajectoryStep, ToolResponseItem) {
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
		}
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
		}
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
		}
	}
	step.Output = metrics.Output
	return step, ToolResponseItem{
		ID:      tc.ID,
		Name:    tc.Name,
		Content: map[string]any{"result": metrics.Output},
	}
}

func scoreCaseExecution(
	ctx context.Context,
	judgeProvider Provider,
	evalCase *Case,
	toolsByName map[string]ToolDef,
	outcome *caseRunOutcome,
) CaseResult {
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
		Answer:               outcome.finalAnswer,
		Trajectory:           outcome.trajectory,
	}

	// Infrastructure / provider / judge errors (429, timeouts, malformed judge JSON) are reported
	// as StatusError and excluded from aggregate scored metrics.
	if outcome.loopErr != nil {
		base.Status = StatusError
		base.Error = "agent provider error: " + outcome.loopErr.Error()
		base.FailureReasons = []string{base.Error}
		return base
	}

	verdict, judgeModelVer, judgeErr := JudgeAnswer(ctx, judgeProvider, evalCase, outcome.trajectory, outcome.finalAnswer)
	base.JudgeAnsweredModel = judgeModelVer
	if judgeErr != nil {
		base.Status = StatusError
		base.Error = "judge error: " + judgeErr.Error()
		base.FailureReasons = []string{base.Error}
		return base
	}

	base.Judge = verdict
	base.FailureReasons = buildFailureReasons(missing, forbidden, unmatchedArgs, unexpectedErrors, verdict)
	base.Status = classifyCaseStatus(missing, forbidden, unmatchedArgs, firstTryValid, len(outcome.trajectory), verdict)
	return base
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
	verdict JudgeVerdict,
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
	if !verdict.Grounded {
		reasons = append(reasons, "answer failed groundedness check")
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
// "tool_a|tool_b" when either tool satisfies a workflow hop.
func computeToolSelectionMetrics(evalCase *Case, trajectory []TrajectoryStep) (float64, float64, []string, []string) {
	calledSet := make(map[string]bool, len(trajectory))
	for i := range trajectory {
		calledSet[trajectory[i].Tool] = true
	}

	var missing []string
	matchedRequired := 0
	relevantSet := make(map[string]bool)

	for _, spec := range evalCase.MustCallTools {
		satisfied := false
		for alt := range strings.SplitSeq(spec, "|") {
			alt = strings.TrimSpace(alt)
			relevantSet[alt] = true
			if calledSet[alt] {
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
		tDef, hasTool := toolsByName[step.Tool]
		allMatch := true
		for k, wantVal := range wantArgs {
			actualVal, exists := step.Args[k]
			if (!exists || actualVal == nil) && hasTool {
				if defVal, hasDef := tDef.ParamDefault(k); hasDef {
					actualVal = defVal
				}
			}
			if !argValueMatches(actualVal, wantVal) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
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
		return false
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

func summarizeAgentReport(endpoint, model, judgeModel string, start time.Time, cases []CaseResult) *AgentReport {
	rep := &AgentReport{
		Endpoint:   endpoint,
		Model:      model,
		JudgeModel: judgeModel,
		StartedAt:  start.UTC(),
		DurationMs: time.Since(start).Milliseconds(),
		CaseCount:  len(cases),
		Cases:      cases,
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

func sortedBoolMapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
