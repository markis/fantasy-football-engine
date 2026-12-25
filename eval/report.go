package eval

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const reportSchemaVersion = "1.0"

// StatusChange captures a status transition between two evaluation runs.
type StatusChange struct {
	ID         string `json:"id"`
	Layer      string `json:"layer"`
	PrevStatus Status `json:"prevStatus"`
	CurrStatus Status `json:"currStatus"`
	Note       string `json:"note,omitempty"`
}

// MetricDelta captures a numeric metric delta between two evaluation runs.
type MetricDelta struct {
	Name   string  `json:"name"`
	Before float64 `json:"before"`
	After  float64 `json:"after"`
	Delta  float64 `json:"delta"`
}

// ComparisonDiff summarizes regressions, improvements, and missing/added items between two runs.
type ComparisonDiff struct {
	PrevTimestamp     time.Time      `json:"prevTimestamp"`
	CurrTimestamp     time.Time      `json:"currTimestamp"`
	PrevEndpoint      string         `json:"prevEndpoint"`
	CurrEndpoint      string         `json:"currEndpoint"`
	PrevEngineVersion string         `json:"prevEngineVersion,omitempty"`
	CurrEngineVersion string         `json:"currEngineVersion,omitempty"`
	PrevProvider      string         `json:"prevProvider,omitempty"`
	CurrProvider      string         `json:"currProvider,omitempty"`
	PrevModel         string         `json:"prevModel,omitempty"`
	CurrModel         string         `json:"currModel,omitempty"`
	PrevJudgeProvider string         `json:"prevJudgeProvider,omitempty"`
	CurrJudgeProvider string         `json:"currJudgeProvider,omitempty"`
	PrevJudgeModel    string         `json:"prevJudgeModel,omitempty"`
	CurrJudgeModel    string         `json:"currJudgeModel,omitempty"`
	Regressions       []StatusChange `json:"regressions"`
	Improvements      []StatusChange `json:"improvements"`
	OtherChanges      []StatusChange `json:"otherChanges,omitempty"` // between FAIL and ERROR, neither better nor worse
	MissingFromCurr   []string       `json:"missingFromCurr,omitempty"`
	AddedInCurr       []string       `json:"addedInCurr,omitempty"`
	MetricDeltas      []MetricDelta  `json:"metricDeltas"`
}

// SaveReport writes report as indented JSON to explicitPath or a timestamped file inside outDir.
func SaveReport(outDir, explicitPath string, report *Report) (string, error) {
	if report.Version == "" {
		report.Version = reportSchemaVersion
	}
	if report.Timestamp.IsZero() {
		report.Timestamp = time.Now().UTC()
	}
	target := strings.TrimSpace(explicitPath)
	if target == "" {
		if strings.TrimSpace(outDir) == "" {
			outDir = filepath.Join("eval", "results")
		}
		filename := fmt.Sprintf("eval-%s-%s.json",
			report.Mode, report.Timestamp.UTC().Format("20060102-150405"))
		target = filepath.Join(outDir, filename)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return "", fmt.Errorf("create results directory: %w", err)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal eval report: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(target, encoded, 0o600); err != nil {
		return "", fmt.Errorf("write eval report %s: %w", target, err)
	}
	return target, nil
}

// LoadReport reads a previously saved Report JSON artifact from path.
func LoadReport(path string) (*Report, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read report %s: %w", path, err)
	}
	var rep Report
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, fmt.Errorf("decode report %s: %w", path, err)
	}
	return &rep, nil
}

// WriteScorecard renders a concise terminal scorecard for Layer 1 and/or Layer 2.
func WriteScorecard(w io.Writer, report *Report) error {
	engineVer := report.EngineVersion
	if engineVer == "" {
		engineVer = ResolveEngineVersion("", report.ServerInfoVersion)
	}
	if _, err := fmt.Fprintf(w,
		"\n=== Fantasy Football Engine MCP Evaluation (%s) ===\nEndpoint: %s | Engine Version: %s\n",
		strings.ToUpper(report.Mode), report.Endpoint, engineVer); err != nil {
		return fmt.Errorf("write header: %w", err)
	}
	if report.Contract != nil {
		if err := writeContractScorecard(w, report.Contract); err != nil {
			return err
		}
	}
	if report.Agent != nil {
		if err := writeAgentScorecard(w, report.Agent); err != nil {
			return err
		}
	}
	return nil
}

func writeContractScorecard(w io.Writer, c *ContractReport) error {
	if _, err := fmt.Fprintf(w,
		"\n--- Layer 1: Deterministic Contract, Edge-Case & Budget Suite ---\n"+
			"Tools Exposed: %d | Duration: %dms | Checks: %d PASS, %d WARN, %d FAIL, %d SKIP\n\n",
		c.ToolCount, c.DurationMs, c.PassCount, c.WarnCount, c.FailCount, c.SkipCount,
	); err != nil {
		return fmt.Errorf("write contract summary: %w", err)
	}

	for i := range c.Checks {
		chk := &c.Checks[i]
		if _, err := fmt.Fprintf(w, "  [%-5s] %-42s  %s\n",
			strings.ToUpper(string(chk.Status)), chk.ID, chk.Message); err != nil {
			return fmt.Errorf("write check row: %w", err)
		}
		if chk.Status == StatusFail || chk.Status == StatusWarn || chk.Status == StatusError {
			limit := min(len(chk.Details), 8)
			for j := range limit {
				if _, detailErr := fmt.Fprintf(w, "           - %s\n", chk.Details[j]); detailErr != nil {
					return fmt.Errorf("write check detail: %w", detailErr)
				}
			}
			if len(chk.Details) > limit {
				if _, moreErr := fmt.Fprintf(w, "           - ... (+%d more in JSON report)\n", len(chk.Details)-limit); moreErr != nil {
					return fmt.Errorf("write check truncation note: %w", moreErr)
				}
			}
		}
	}

	return writeTopPayloadTable(w, c.ToolMetrics)
}

func writeTopPayloadTable(w io.Writer, metrics []ToolMetricSummary) error {
	if len(metrics) == 0 {
		return nil
	}
	sorted := slices.Clone(metrics)
	slices.SortFunc(sorted, func(a, b ToolMetricSummary) int {
		if b.PayloadBytes != a.PayloadBytes {
			return b.PayloadBytes - a.PayloadBytes
		}
		return int(b.LatencyMs - a.LatencyMs)
	})
	limit := min(len(sorted), 6)
	if _, err := fmt.Fprintln(w, "\n  Top Probed Calls by Payload / Latency:"); err != nil {
		return fmt.Errorf("write payload table header: %w", err)
	}
	for i := range limit {
		m := &sorted[i]
		if _, err := fmt.Fprintf(w, "    [%-5s] %-28s %-20s %6dms  %7d B (%5.1f KB)\n",
			strings.ToUpper(string(m.BudgetStatus)),
			m.Tool, "("+m.Label+")", m.LatencyMs, m.PayloadBytes, float64(m.PayloadBytes)/1024.0); err != nil {
			return fmt.Errorf("write payload row: %w", err)
		}
	}
	return nil
}

func writeAgentScorecard(w io.Writer, a *AgentReport) error {
	answeredInfo := ""
	if len(a.AnsweredModels) > 0 {
		answeredInfo = fmt.Sprintf(" (answered: %s)", strings.Join(a.AnsweredModels, ", "))
	}
	candLabel := formatProviderModel(a.Provider, a.Model)
	judgeLabel := formatProviderModel(a.JudgeProvider, a.JudgeModel)
	tokenLine := ""
	if a.TokenUsage.TotalTokens > 0 || a.JudgeTokenUsage.TotalTokens > 0 {
		tokenLine = fmt.Sprintf("Tokens: agent=%d (prompt=%d, completion=%d) | judge=%d\n",
			a.TokenUsage.TotalTokens, a.TokenUsage.PromptTokens, a.TokenUsage.CompletionTokens,
			a.JudgeTokenUsage.TotalTokens)
	}
	if _, err := fmt.Fprintf(w,
		"\n--- Layer 2: Agent Trajectory & Groundedness Suite ---\n"+
			"Provider/Model: %s%s | Judge: %s | Duration: %.1fs\n"+
			"%s"+
			"Cases: %d total (%d PASS, %d WARN, %d FAIL, %d ERROR; %d scored)\n"+
			"Metrics: Recall=%.1f%% | Precision=%.1f%% | First-Try Arg Valid=%.1f%% | "+
			"Avg Calls=%.2f | Avg Latency=%.0fms | Judge=%.2f/5 | Grounded=%.1f%%\n\n",
		candLabel, answeredInfo, judgeLabel, float64(a.DurationMs)/1000.0,
		tokenLine,
		a.CaseCount, a.PassCount, a.WarnCount, a.FailCount, a.ErrorCount, a.ScoredCount,
		a.AvgRecall*100, a.AvgPrecision*100, a.FirstTryValidRate*100,
		a.AvgToolCalls, a.AvgLatencyMs, a.AvgJudgeScore, a.GroundedRate*100,
	); err != nil {
		return fmt.Errorf("write agent summary: %w", err)
	}

	for i := range a.Cases {
		if err := writeAgentCaseRow(w, &a.Cases[i]); err != nil {
			return err
		}
	}
	return nil
}

func formatProviderModel(provider, model string) string {
	if provider == "" {
		return model
	}
	if model == "" || strings.HasPrefix(model, provider+":") {
		return model
	}
	return provider + "/" + model
}

func writeAgentCaseRow(w io.Writer, c *CaseResult) error {
	judgeCol := fmt.Sprintf("%d/5", c.Judge.Score)
	if c.Status == StatusError {
		judgeCol = "n/a"
	}
	tokSuffix := ""
	if c.TokenUsage.TotalTokens > 0 {
		tokSuffix = fmt.Sprintf(" tok=%d", c.TokenUsage.TotalTokens)
	}
	if _, err := fmt.Fprintf(w,
		"  [%-5s] %-36s [%-11s] calls=%2d errs=%d(%d) recall=%.0f%% judge=%s (%dms%s)\n",
		strings.ToUpper(string(c.Status)), c.ID, c.Category,
		c.ToolCalls, c.UnexpectedToolErrors, c.ToolErrors, c.Recall*100, judgeCol, c.LatencyMs, tokSuffix); err != nil {
		return fmt.Errorf("write case row: %w", err)
	}
	if c.Status != StatusPass {
		for _, reason := range c.FailureReasons {
			if _, err := fmt.Fprintf(w, "           - %s\n", reason); err != nil {
				return fmt.Errorf("write failure reason: %w", err)
			}
		}
		if c.Judge.Reasoning != "" {
			if _, err := fmt.Fprintf(w, "           - judge: %s\n", truncateStr(c.Judge.Reasoning, 140)); err != nil {
				return fmt.Errorf("write judge note: %w", err)
			}
		}
	}
	return nil
}

// CompareReports computes status transitions, missing/added items, and metric deltas from prev to curr.
func CompareReports(prev, curr *Report) *ComparisonDiff {
	diff := &ComparisonDiff{
		PrevTimestamp:     prev.Timestamp,
		CurrTimestamp:     curr.Timestamp,
		PrevEndpoint:      prev.Endpoint,
		CurrEndpoint:      curr.Endpoint,
		PrevEngineVersion: prev.EngineVersion,
		CurrEngineVersion: curr.EngineVersion,
	}
	compareContractSection(prev.Contract, curr.Contract, diff)
	compareAgentSection(prev.Agent, curr.Agent, diff)
	slices.Sort(diff.MissingFromCurr)
	slices.Sort(diff.AddedInCurr)
	return diff
}

func compareContractSection(prev, curr *ContractReport, diff *ComparisonDiff) {
	if prev != nil && curr == nil {
		for i := range prev.Checks {
			diff.MissingFromCurr = append(diff.MissingFromCurr, "contract:"+prev.Checks[i].ID)
		}
		return
	}
	if prev == nil || curr == nil {
		return
	}

	prevByID := make(map[string]CheckResult, len(prev.Checks))
	for i := range prev.Checks {
		prevByID[prev.Checks[i].ID] = prev.Checks[i]
	}
	currSeen := make(map[string]bool, len(curr.Checks))
	for i := range curr.Checks {
		c := &curr.Checks[i]
		currSeen[c.ID] = true
		old, ok := prevByID[c.ID]
		if !ok {
			diff.AddedInCurr = append(diff.AddedInCurr, "contract:"+c.ID)
			continue
		}
		recordStatusTransition("contract", c.ID, old.Status, c.Status, c.Message, diff)
	}
	for id := range prevByID {
		if !currSeen[id] {
			diff.MissingFromCurr = append(diff.MissingFromCurr, "contract:"+id)
		}
	}
	diff.MetricDeltas = append(diff.MetricDeltas,
		newDelta("contract.pass_count", float64(prev.PassCount), float64(curr.PassCount)),
		newDelta("contract.fail_count", float64(prev.FailCount), float64(curr.FailCount)),
	)
}

func compareAgentSection(prev, curr *AgentReport, diff *ComparisonDiff) {
	if prev != nil {
		diff.PrevProvider = prev.Provider
		diff.PrevModel = prev.Model
		diff.PrevJudgeProvider = prev.JudgeProvider
		diff.PrevJudgeModel = prev.JudgeModel
	}
	if curr != nil {
		diff.CurrProvider = curr.Provider
		diff.CurrModel = curr.Model
		diff.CurrJudgeProvider = curr.JudgeProvider
		diff.CurrJudgeModel = curr.JudgeModel
	}
	if prev != nil && curr == nil {
		for i := range prev.Cases {
			diff.MissingFromCurr = append(diff.MissingFromCurr, "agent:"+prev.Cases[i].ID)
		}
		return
	}
	if prev == nil || curr == nil {
		return
	}

	prev = selectBaselineCases(prev, curr.CaseFilter, curr.CategoryFilter)

	prevByID := make(map[string]Status, len(prev.Cases))
	prevScores := make(map[string]int, len(prev.Cases))
	for i := range prev.Cases {
		prevByID[prev.Cases[i].ID] = prev.Cases[i].Status
		prevScores[prev.Cases[i].ID] = prev.Cases[i].Judge.Score
	}
	currSeen := make(map[string]bool, len(curr.Cases))
	for i := range curr.Cases {
		c := &curr.Cases[i]
		currSeen[c.ID] = true
		oldStatus, ok := prevByID[c.ID]
		if !ok {
			diff.AddedInCurr = append(diff.AddedInCurr, "agent:"+c.ID)
			continue
		}
		note := fmt.Sprintf("judge %d/5 -> %d/5", prevScores[c.ID], c.Judge.Score)
		recordStatusTransition("agent", c.ID, oldStatus, c.Status, note, diff)
	}
	for id := range prevByID {
		if !currSeen[id] {
			diff.MissingFromCurr = append(diff.MissingFromCurr, "agent:"+id)
		}
	}
	diff.MetricDeltas = append(diff.MetricDeltas,
		newDelta("agent.avg_recall", prev.AvgRecall, curr.AvgRecall),
		newDelta("agent.avg_precision", prev.AvgPrecision, curr.AvgPrecision),
		newDelta("agent.first_try_valid_rate", prev.FirstTryValidRate, curr.FirstTryValidRate),
		newDelta("agent.avg_judge_score", prev.AvgJudgeScore, curr.AvgJudgeScore),
		newDelta("agent.grounded_rate", prev.GroundedRate, curr.GroundedRate),
		newDelta("agent.avg_latency_ms", prev.AvgLatencyMs, curr.AvgLatencyMs),
	)
	if prev.TokenUsage.TotalTokens > 0 || curr.TokenUsage.TotalTokens > 0 {
		diff.MetricDeltas = append(diff.MetricDeltas,
			newDelta("agent.total_tokens", float64(prev.TokenUsage.TotalTokens), float64(curr.TokenUsage.TotalTokens)),
		)
	}
}

// selectBaselineCases reduces a baseline to the cases that the new run's filters select, and its averages with them.
// The others were left out on purpose, so they are not missing.
func selectBaselineCases(prev *AgentReport, caseFilter, categoryFilter string) *AgentReport {
	if caseFilter == "" && categoryFilter == "" {
		return prev
	}
	var selected []CaseResult
	for i := range prev.Cases {
		if c := &prev.Cases[i]; matchesCaseFilter(c.ID, c.Category, caseFilter, categoryFilter) {
			selected = append(selected, *c)
		}
	}
	return summarizeAgentReport(prev.Endpoint, prev.Provider, prev.JudgeProvider, prev.StartedAt, selected, TokenUsage{})
}

func recordStatusTransition(layer, id string, oldStatus, currStatus Status, note string, diff *ComparisonDiff) {
	if oldStatus == currStatus {
		return
	}
	change := StatusChange{
		ID:         id,
		Layer:      layer,
		PrevStatus: oldStatus,
		CurrStatus: currStatus,
		Note:       note,
	}
	switch oldRank, currRank := statusRank(oldStatus), statusRank(currStatus); {
	case currRank < oldRank:
		diff.Regressions = append(diff.Regressions, change)
	case currRank > oldRank:
		diff.Improvements = append(diff.Improvements, change)
	default:
		diff.OtherChanges = append(diff.OtherChanges, change)
	}
}

func newDelta(name string, before, after float64) MetricDelta {
	return MetricDelta{
		Name:   name,
		Before: before,
		After:  after,
		Delta:  after - before,
	}
}

func statusRank(s Status) int {
	switch s {
	case StatusPass:
		return 3
	case StatusWarn:
		return 2
	case StatusSkip:
		return 1
	case StatusFail, StatusError:
		return 0
	default:
		return 0
	}
}

// WriteComparison renders a human-readable regression/improvement/missing diff to w.
func WriteComparison(w io.Writer, diff *ComparisonDiff) error {
	verLine := buildComparisonSubtitle(diff)
	if _, err := fmt.Fprintf(w, "\n=== Comparison vs Baseline (%s -> %s) ===\n"+
		"%sRegressions: %d | Improvements: %d | Missing: %d | Added: %d\n",
		diff.PrevTimestamp.Format(time.RFC3339),
		diff.CurrTimestamp.Format(time.RFC3339),
		verLine,
		len(diff.Regressions), len(diff.Improvements), len(diff.MissingFromCurr), len(diff.AddedInCurr),
	); err != nil {
		return fmt.Errorf("write comparison header: %w", err)
	}
	for _, reg := range diff.Regressions {
		if _, err := fmt.Fprintf(w, "  [REGRESSION]  (%s) %-36s %s -> %s  (%s)\n",
			reg.Layer, reg.ID, reg.PrevStatus, reg.CurrStatus, reg.Note); err != nil {
			return fmt.Errorf("write regression row: %w", err)
		}
	}
	for _, imp := range diff.Improvements {
		if _, err := fmt.Fprintf(w, "  [IMPROVEMENT] (%s) %-36s %s -> %s  (%s)\n",
			imp.Layer, imp.ID, imp.PrevStatus, imp.CurrStatus, imp.Note); err != nil {
			return fmt.Errorf("write improvement row: %w", err)
		}
	}
	for _, c := range diff.OtherChanges {
		if _, err := fmt.Fprintf(w, "  [CHANGED]     (%s) %-36s %s -> %s  (%s)\n",
			c.Layer, c.ID, c.PrevStatus, c.CurrStatus, c.Note); err != nil {
			return fmt.Errorf("write changed row: %w", err)
		}
	}
	for _, m := range diff.MissingFromCurr {
		if _, err := fmt.Fprintf(w, "  [MISSING]     %s (present in baseline, absent from new run)\n", m); err != nil {
			return fmt.Errorf("write missing row: %w", err)
		}
	}
	for _, a := range diff.AddedInCurr {
		if _, err := fmt.Fprintf(w, "  [ADDED]       %s\n", a); err != nil {
			return fmt.Errorf("write added row: %w", err)
		}
	}
	return writeMetricDeltas(w, diff.MetricDeltas)
}

func buildComparisonSubtitle(diff *ComparisonDiff) string {
	var parts []string
	if diff.PrevEngineVersion != "" || diff.CurrEngineVersion != "" {
		parts = append(parts, fmt.Sprintf("Engine: %s -> %s", diff.PrevEngineVersion, diff.CurrEngineVersion))
	}
	prevCand := formatProviderModel(diff.PrevProvider, diff.PrevModel)
	currCand := formatProviderModel(diff.CurrProvider, diff.CurrModel)
	if prevCand != "" || currCand != "" {
		parts = append(parts, fmt.Sprintf("Candidate: %s -> %s", prevCand, currCand))
	}
	currJudge := formatProviderModel(diff.CurrJudgeProvider, diff.CurrJudgeModel)
	prevJudge := formatProviderModel(diff.PrevJudgeProvider, diff.PrevJudgeModel)
	switch {
	case currJudge == "":
	case prevJudge != "" && prevJudge != currJudge:
		parts = append(parts, fmt.Sprintf("Judge: %s -> %s", prevJudge, currJudge))
	default:
		parts = append(parts, "Judge: "+currJudge)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " | ") + "\n"
}

func writeMetricDeltas(w io.Writer, deltas []MetricDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(w, "  Metric Deltas:"); err != nil {
		return fmt.Errorf("write deltas header: %w", err)
	}
	for _, d := range deltas {
		if _, err := fmt.Fprintf(w, "    %-28s %8.2f -> %8.2f (%+.2f)\n",
			d.Name, d.Before, d.After, d.Delta); err != nil {
			return fmt.Errorf("write delta row: %w", err)
		}
	}
	return nil
}
