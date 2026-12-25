package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Status values and default budgets reported by Layer 1 and Layer 2 evaluations.
const (
	StatusPass  Status = "pass"
	StatusWarn  Status = "warn"
	StatusFail  Status = "fail"
	StatusSkip  Status = "skip"
	StatusError Status = "error"

	DefaultRemoteEndpoint   = "https://ff-engine.markis.network/mcp"
	DefaultWarnLatencyMs    = 1500
	DefaultMaxLatencyMs     = 3000
	DefaultWarnPayloadBytes = 12 * 1024
	DefaultMaxPayloadBytes  = 16 * 1024
	expectedServiceName     = "fantasy-football-engine"
	placeholderMCPVersion   = "1.0.0"
	readOnlyHintKey         = "readOnlyHint"

	// Shared JSON Schema and MCP tool/parameter constants.
	schemaKeyType       = "type"
	schemaKeyProperties = "properties"
	schemaKeyDesc       = "description"
	schemaKeyRequired   = "required"
	schemaKeyEnum       = "enum"
	schemaKeyItems      = "items"
	schemaKeyDefault    = "default"
	schemaTypeObject    = "object"

	paramLimit      = "limit"
	paramQuery      = "query"
	paramLeagueID   = "league_id"
	paramUserID     = "user_id"
	paramPlayerID   = "player_id"
	paramSeasonType = "season_type"
	paramHours      = "hours"
	seasonRegular   = "regular"
	seasonPost      = "post"
	keyError        = "error"
	keyName         = "name"

	toolGetNFLState        = "get_nfl_state"
	toolGetUserLeagues     = "get_user_leagues"
	toolGetUserInfo        = "get_user_info"
	toolGetLeagueInfo      = "get_league_info"
	toolGetLeagueUsers     = "get_league_users"
	toolGetLeagueRosters   = "get_league_rosters"
	toolSearchPlayers      = "search_players"
	toolGetRankings        = "get_rankings"
	toolGetTrendingPlayers = "get_trending_players"
	toolGetFreeAgents      = "get_free_agents"
	toolEvaluateRoster     = "evaluate_roster"
	toolEvaluateTrade      = "evaluate_trade"
	toolSleeperScores      = "sleeper_scores"
	toolSleeperWeeklyStats = "sleeper_weekly_stats"
	toolSleeperMyLeagues   = "sleeper_my_leagues"
	toolSleeperLeagueTxns  = "sleeper_league_transactions"
	toolSleeperCreateTxn   = "sleeper_create_transaction"
	toolSearchFacts        = "search_facts"
	toolSearchNews         = "search_news"
	toolGetStories         = "get_stories"
	toolGetRecentNews      = "get_recent_news"
	toolGetStudyMaterial   = "get_study_material"
	toolLeaguemateOverlap  = "leaguemate_overlap"
	toolPlayerTradeValue   = "player_trade_value"
	toolManagerProfile     = "manager_profile"
)

var (
	// ErrInvalidCaseSuite indicates a malformed or empty cases YAML file.
	ErrInvalidCaseSuite = errors.New("invalid eval case suite")
	// ErrInvalidCase indicates an eval case missing required fields.
	ErrInvalidCase = errors.New("invalid eval case")
	// ErrNoMatchingCases indicates --case or --category matched zero cases.
	ErrNoMatchingCases = errors.New("no eval cases matched filter")
)

// Status represents the outcome of a single check or evaluation case.
type Status string

// ToolDef mirrors a single tool entry returned by MCP tools/list.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

// IsReadOnly reports whether the tool explicitly declares annotations.readOnlyHint=true.
// Matching internal/mcp, any tool that omits readOnlyHint or sets it false is treated as state-changing.
func (t *ToolDef) IsReadOnly() bool {
	if t == nil || t.Annotations == nil {
		return false
	}
	ro, ok := t.Annotations[readOnlyHintKey].(bool)
	return ok && ro
}

// ParamDefault looks up the declared JSON Schema default for paramName, if present.
func (t *ToolDef) ParamDefault(paramName string) (any, bool) {
	if t == nil {
		return nil, false
	}
	props := asMap(t.InputSchema[schemaKeyProperties])
	prop := asMap(props[paramName])
	if prop == nil {
		return nil, false
	}
	def, ok := prop[schemaKeyDefault]
	return def, ok
}

// CallMetrics captures the timing, payload size, and parsed output of an MCP tools/call invocation.
type CallMetrics struct {
	Tool         string         `json:"tool"`
	Args         map[string]any `json:"args,omitempty"`
	LatencyMs    int64          `json:"latencyMs"`
	PayloadBytes int            `json:"payloadBytes"`
	IsError      bool           `json:"isError"`
	IsRPCError   bool           `json:"isRpcError,omitempty"`
	Output       string         `json:"output,omitempty"`
	ErrorText    string         `json:"errorText,omitempty"`
}

// Budgets configures latency and payload size thresholds for Layer 1 checks.
type Budgets struct {
	WarnLatencyMs    int64 `json:"warnLatencyMs"`
	MaxLatencyMs     int64 `json:"maxLatencyMs"`
	WarnPayloadBytes int   `json:"warnPayloadBytes"`
	MaxPayloadBytes  int   `json:"maxPayloadBytes"`
}

// DefaultBudgets returns the default Layer 1 latency and payload thresholds.
func DefaultBudgets() Budgets {
	return Budgets{
		WarnLatencyMs:    DefaultWarnLatencyMs,
		MaxLatencyMs:     DefaultMaxLatencyMs,
		WarnPayloadBytes: DefaultWarnPayloadBytes,
		MaxPayloadBytes:  DefaultMaxPayloadBytes,
	}
}

// CheckResult records the outcome of one deterministic Layer 1 check.
type CheckResult struct {
	ID           string   `json:"id"`
	Category     string   `json:"category"`
	Name         string   `json:"name"`
	Status       Status   `json:"status"`
	Tool         string   `json:"tool,omitempty"`
	LatencyMs    int64    `json:"latencyMs,omitempty"`
	PayloadBytes int      `json:"payloadBytes,omitempty"`
	Message      string   `json:"message"`
	Details      []string `json:"details,omitempty"`
}

// ToolMetricSummary records observed latency and payload size for a specific tool call.
type ToolMetricSummary struct {
	Tool         string `json:"tool"`
	Label        string `json:"label,omitempty"`
	LatencyMs    int64  `json:"latencyMs"`
	PayloadBytes int    `json:"payloadBytes"`
	IsError      bool   `json:"isError"`
	ExpectedErr  bool   `json:"expectedErr,omitempty"`
	ErrorText    string `json:"errorText,omitempty"`
	BudgetStatus Status `json:"budgetStatus"`
}

// DiscoveredContext holds owner and league identifiers discovered from config or live tools.
type DiscoveredContext struct {
	UserID              string `json:"userId,omitempty"`
	Username            string `json:"username,omitempty"`
	LeagueID            string `json:"leagueId,omitempty"`
	LeagueName          string `json:"leagueName,omitempty"`
	SuperflexLeagueID   string `json:"superflexLeagueId,omitempty"`
	SuperflexLeagueName string `json:"superflexLeagueName,omitempty"`
	LeaguemateUsername  string `json:"leaguemateUsername,omitempty"`
	SamplePlayerID      string `json:"samplePlayerId,omitempty"`
	SamplePlayerName    string `json:"samplePlayerName,omitempty"`
	CurrentSeason       string `json:"currentSeason,omitempty"`
	CurrentSeasonType   string `json:"currentSeasonType,omitempty"`
	CurrentWeek         int    `json:"currentWeek,omitempty"`

	// failedCalls lists the calls of DiscoverContext that failed. What they should have found is empty above.
	failedCalls []string
}

// ContractReport summarizes a full Layer 1 run.
type ContractReport struct {
	Endpoint          string              `json:"endpoint"`
	ServerInfoVersion string              `json:"serverInfoVersion,omitempty"`
	StartedAt         time.Time           `json:"startedAt"`
	DurationMs        int64               `json:"durationMs"`
	ToolCount         int                 `json:"toolCount"`
	Budgets           Budgets             `json:"budgets"`
	Discovered        DiscoveredContext   `json:"discovered"`
	PassCount         int                 `json:"passCount"`
	WarnCount         int                 `json:"warnCount"`
	FailCount         int                 `json:"failCount"`
	SkipCount         int                 `json:"skipCount"`
	Checks            []CheckResult       `json:"checks"`
	ToolMetrics       []ToolMetricSummary `json:"toolMetrics"`
}

// Case defines a single Layer 2 realistic fantasy football question and grading spec.
type Case struct {
	ID              string                    `json:"id"`
	Category        string                    `json:"category"`
	Prompt          string                    `json:"prompt"`
	Context         string                    `json:"context,omitempty"`
	MustCallTools   []string                  `json:"mustCallTools,omitempty"`
	ForbiddenTools  []string                  `json:"forbiddenTools,omitempty"`
	AllowToolErrors []string                  `json:"allowToolErrors,omitempty"`
	ExpectedArgs    map[string]map[string]any `json:"expectedArgs,omitempty"`
	Rubric          string                    `json:"rubric"`
}

// caseKeys lists the YAML keys of a Case.
var caseKeys = []string{
	"id", "category", "prompt", "context", "rubric",
	"must_call_tools", "mustCallTools", "forbidden_tools", "forbiddenTools",
	"allow_tool_errors", "allowToolErrors", "expected_args", "expectedArgs",
}

// UnmarshalYAML decodes an eval case supporting snake_case keys from cases.yaml. An unknown key is an error, because a
// mistyped one would silently turn its check off.
func (c *Case) UnmarshalYAML(value *yaml.Node) error {
	var raw map[string]any
	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("decode case yaml: %w", err)
	}
	for _, key := range sortedKeys(raw) {
		if !slices.Contains(caseKeys, key) {
			return fmt.Errorf("%w %q: unknown key %q", ErrInvalidCase, mapStr(raw, "id"), key)
		}
	}
	c.ID = mapStr(raw, "id")
	c.Category = mapStr(raw, "category")
	c.Prompt = mapStr(raw, "prompt")
	c.Context = mapStr(raw, "context")
	c.Rubric = mapStr(raw, "rubric")
	c.MustCallTools = mapStrSlice(raw, "must_call_tools", "mustCallTools")
	c.ForbiddenTools = mapStrSlice(raw, "forbidden_tools", "forbiddenTools")
	c.AllowToolErrors = mapStrSlice(raw, "allow_tool_errors", "allowToolErrors")
	c.ExpectedArgs = mapNestedArgs(raw, "expected_args", "expectedArgs")
	return nil
}

// TrajectoryStep records one tool invocation inside the Layer 2 agent loop.
type TrajectoryStep struct {
	Turn         int            `json:"turn"`
	Tool         string         `json:"tool"`
	Args         map[string]any `json:"args,omitempty"`
	LatencyMs    int64          `json:"latencyMs"`
	PayloadBytes int            `json:"payloadBytes"`
	IsError      bool           `json:"isError"`
	IsRPCError   bool           `json:"isRpcError,omitempty"`
	Output       string         `json:"output,omitempty"`
	ErrorMessage string         `json:"errorMessage,omitempty"`
}

// TokenUsage records LLM prompt, completion, and total token counts across turns.
type TokenUsage struct {
	PromptTokens     int `json:"promptTokens"`
	CompletionTokens int `json:"completionTokens"`
	TotalTokens      int `json:"totalTokens"`
}

// Add accumulates other's token counts into u.
func (u *TokenUsage) Add(other TokenUsage) {
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.TotalTokens += other.TotalTokens
}

// JudgeVerdict holds the structured LLM-as-a-Judge evaluation of an agent's final answer.
type JudgeVerdict struct {
	Score     int    `json:"score"`
	Grounded  bool   `json:"grounded"`
	Complete  bool   `json:"complete"`
	Reasoning string `json:"reasoning"`
}

// CaseResult captures the full trajectory, metrics, and grading of one Layer 2 case.
type CaseResult struct {
	ID                   string           `json:"id"`
	Category             string           `json:"category"`
	Prompt               string           `json:"prompt"`
	Status               Status           `json:"status"`
	Error                string           `json:"error,omitempty"`
	AnsweredModel        string           `json:"answeredModel,omitempty"`
	JudgeAnsweredModel   string           `json:"judgeAnsweredModel,omitempty"`
	Recall               float64          `json:"recall"`
	Precision            float64          `json:"precision"`
	MissingTools         []string         `json:"missingTools,omitempty"`
	ForbiddenCalled      []string         `json:"forbiddenCalled,omitempty"`
	UnmatchedArgs        []string         `json:"unmatchedArgs,omitempty"`
	ToolCalls            int              `json:"toolCalls"`
	ToolErrors           int              `json:"toolErrors"`
	UnexpectedToolErrors int              `json:"unexpectedToolErrors"`
	FirstTryArgValid     bool             `json:"firstTryArgValid"`
	LatencyMs            int64            `json:"latencyMs"`
	TotalPayloadBytes    int              `json:"totalPayloadBytes"`
	TokenUsage           TokenUsage       `json:"tokenUsage,omitzero"`
	Answer               string           `json:"answer"`
	Judge                JudgeVerdict     `json:"judge"`
	Trajectory           []TrajectoryStep `json:"trajectory,omitempty"`
	FailureReasons       []string         `json:"failureReasons,omitempty"`
}

// AgentReport summarizes a full Layer 2 trajectory and answer-quality run.
// Cases with StatusError (failures outside the agent: a provider, judge or MCP server
// that gave no usable answer, or a case that discovery found no league for) are
// counted in ErrorCount and excluded from scored averages.
type AgentReport struct {
	Endpoint          string       `json:"endpoint"`
	Provider          string       `json:"provider"`
	Model             string       `json:"model"`
	JudgeProvider     string       `json:"judgeProvider"`
	JudgeModel        string       `json:"judgeModel"`
	AnsweredModels    []string     `json:"answeredModels,omitempty"`
	CaseFilter        string       `json:"caseFilter,omitempty"`
	CategoryFilter    string       `json:"categoryFilter,omitempty"`
	StartedAt         time.Time    `json:"startedAt"`
	DurationMs        int64        `json:"durationMs"`
	CaseCount         int          `json:"caseCount"`
	ScoredCount       int          `json:"scoredCount"`
	PassCount         int          `json:"passCount"`
	WarnCount         int          `json:"warnCount"`
	FailCount         int          `json:"failCount"`
	ErrorCount        int          `json:"errorCount"`
	AvgRecall         float64      `json:"avgRecall"`
	AvgPrecision      float64      `json:"avgPrecision"`
	FirstTryValidRate float64      `json:"firstTryValidRate"`
	AvgToolCalls      float64      `json:"avgToolCalls"`
	AvgLatencyMs      float64      `json:"avgLatencyMs"`
	AvgJudgeScore     float64      `json:"avgJudgeScore"`
	GroundedRate      float64      `json:"groundedRate"`
	TokenUsage        TokenUsage   `json:"tokenUsage"`
	JudgeTokenUsage   TokenUsage   `json:"judgeTokenUsage,omitzero"`
	Cases             []CaseResult `json:"cases"`
}

// Report is the top-level persisted evaluation artifact written to eval/results/.
type Report struct {
	Version           string          `json:"version"`
	Mode              string          `json:"mode"`
	Timestamp         time.Time       `json:"timestamp"`
	Endpoint          string          `json:"endpoint"`
	EngineVersion     string          `json:"engineVersion"`
	ServerInfoVersion string          `json:"serverInfoVersion,omitempty"`
	Provider          string          `json:"provider,omitempty"`
	Model             string          `json:"model,omitempty"`
	JudgeProvider     string          `json:"judgeProvider,omitempty"`
	JudgeModel        string          `json:"judgeModel,omitempty"`
	Contract          *ContractReport `json:"contract,omitempty"`
	Agent             *AgentReport    `json:"agent,omitempty"`
}

// ResolveEngineVersion returns the engine version under test from explicit flag,
// MCP_ENGINE_VERSION env var, or serverInfoVersion when it is not the static "1.0.0" placeholder.
func ResolveEngineVersion(explicit, serverInfoVersion string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("MCP_ENGINE_VERSION")); v != "" {
		return v
	}
	siv := strings.TrimSpace(serverInfoVersion)
	if siv != "" && siv != placeholderMCPVersion {
		return siv
	}
	if siv != "" {
		return "unknown (serverInfo=" + siv + ")"
	}
	return "unknown"
}

// LoadCases reads and validates the YAML case definitions from path.
func LoadCases(path string) ([]Case, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read cases file %s: %w", path, err)
	}
	return ParseCases(data)
}

// ParseCases parses and validates YAML case definitions from raw bytes.
func ParseCases(data []byte) ([]Case, error) {
	var doc struct {
		Cases []Case `yaml:"cases"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("unmarshal cases yaml: %w", err)
	}
	if len(doc.Cases) == 0 {
		var list []Case
		if err := yaml.Unmarshal(data, &list); err == nil && len(list) > 0 {
			doc.Cases = list
		}
	}
	if len(doc.Cases) == 0 {
		return nil, fmt.Errorf("%w: no cases found", ErrInvalidCaseSuite)
	}
	seen := make(map[string]bool, len(doc.Cases))
	for i := range doc.Cases {
		c := &doc.Cases[i]
		if c.ID == "" || c.Category == "" || c.Prompt == "" || c.Rubric == "" {
			return nil, fmt.Errorf("%w at index %d (id=%q): id, category, prompt, and rubric are required",
				ErrInvalidCase, i, c.ID)
		}
		if seen[c.ID] {
			return nil, fmt.Errorf("%w: duplicate case id %q", ErrInvalidCase, c.ID)
		}
		seen[c.ID] = true
	}
	return doc.Cases, nil
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		return parsed, err == nil
	default:
		return 0, false
	}
}

func mapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return fmt.Sprintf("%v", v)
}

func mapStrSlice(m map[string]any, keys ...string) []string {
	for _, key := range keys {
		items := asSlice(m[key])
		if len(items) == 0 {
			continue
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s := strings.TrimSpace(asString(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func mapNestedArgs(m map[string]any, keys ...string) map[string]map[string]any {
	for _, key := range keys {
		outer := asMap(m[key])
		if len(outer) == 0 {
			continue
		}
		out := make(map[string]map[string]any, len(outer))
		for toolName, toolArgs := range outer {
			if inner := asMap(toolArgs); inner != nil {
				out[toolName] = inner
			}
		}
		return out
	}
	return nil
}
