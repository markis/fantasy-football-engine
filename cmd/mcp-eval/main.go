package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ff-engine/eval"
)

const (
	modeContract = "contract"
	modeAgent    = "agent"
	modeAll      = "all"
)

var (
	errInvalidMode     = errors.New("invalid --mode (want contract, agent, or all)")
	errInvalidProvider = errors.New("invalid provider (want gemini or agentgateway)")
)

type cliConfig struct {
	mode            string
	endpoint        string
	authToken       string
	engineVersion   string
	casesPath       string
	caseFilter      string
	category        string
	provider        string
	model           string
	judgeProvider   string
	judgeModel      string
	gatewayURL      string
	gatewayURLFlag  bool // --gateway-url was given, rather than AGENT_GATEWAY_URL
	gatewayAPIKey   string
	gatewayHeaders  string
	geminiURL       string
	userID          string
	leagueID        string
	maxLatencyMs    int64
	maxPayloadBytes int
	maxTurns        int
	outDir          string
	outPath         string
	comparePath     string
	strict          bool
	noSave          bool
}

type preparedAgentLayer struct {
	providerName      string
	modelName         string
	judgeProviderName string
	judgeModelName    string
	agentProvider     eval.Provider
	judgeProvider     eval.Provider
	cases             []eval.Case
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, code, ok := parseFlags(args, stderr)
	if !ok {
		return code
	}

	// Open the baseline first: a bad --compare path must not cost a finished run.
	var baseline *eval.Report
	if cfg.comparePath != "" {
		var loadErr error
		if baseline, loadErr = eval.LoadReport(cfg.comparePath); loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "load --compare report: %v\n", loadErr)
			return 1
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	report, execErr := executeEval(ctx, &cfg)
	if report == nil {
		_, _ = fmt.Fprintf(stderr, "mcp-eval failed: %v\n", execErr)
		return 1
	}

	// Even when a run fails mid-way, emit and save the part that finished so its results are not lost:
	// Layer 1 before a failed Layer 2, or the cases before an interrupt. Save before printing, because
	// a closed stdout pipe ends the process.
	savedPath, saveErr := saveReport(&cfg, report, execErr != nil)
	diff, printErr := printResults(stdout, report, baseline)
	if printErr != nil {
		_, _ = fmt.Fprintln(stderr, printErr)
		return 1
	}
	if saveErr != nil {
		_, _ = fmt.Fprintf(stderr, "save report: %v\n", saveErr)
		return 1
	}
	if savedPath != "" {
		_, _ = fmt.Fprintf(stdout, "\nSaved JSON report: %s\n", savedPath)
	}

	if execErr != nil {
		_, _ = fmt.Fprintf(stderr, "mcp-eval failed: %v\n", execErr)
		return 1
	}
	if cfg.strict && hasFailures(report, diff) {
		return 1
	}
	return 0
}

// saveReport writes the report unless --no-save is set. An incomplete one goes to --out-dir, because --out may name a
// baseline that it must not replace.
func saveReport(cfg *cliConfig, report *eval.Report, incomplete bool) (string, error) {
	if cfg.noSave {
		return "", nil
	}
	outPath := cfg.outPath
	if incomplete {
		outPath = ""
	}
	savedPath, err := eval.SaveReport(cfg.outDir, outPath, report)
	if err != nil {
		return "", fmt.Errorf("write json: %w", err)
	}
	return savedPath, nil
}

// printResults writes the scorecard and, with a baseline, the comparison that it returns.
func printResults(stdout io.Writer, report, baseline *eval.Report) (*eval.ComparisonDiff, error) {
	if err := eval.WriteScorecard(stdout, report); err != nil {
		return nil, fmt.Errorf("write scorecard: %w", err)
	}
	var diff *eval.ComparisonDiff
	if baseline != nil {
		diff = eval.CompareReports(baseline, report)
		if err := eval.WriteComparison(stdout, diff); err != nil {
			return nil, fmt.Errorf("write comparison: %w", err)
		}
	}
	return diff, nil
}

func parseFlags(args []string, stderr io.Writer) (cliConfig, int, bool) {
	var cfg cliConfig
	fs := flag.NewFlagSet("mcp-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&cfg.mode, "mode", modeContract, "Evaluation mode: contract, agent, or all")
	fs.StringVar(&cfg.endpoint, "endpoint", "", "MCP Streamable HTTP endpoint (defaults to MCP_ENDPOINT, local dev, or remote)")
	fs.StringVar(&cfg.authToken, "auth-token", "", "Optional Bearer token for MCP endpoint (or MCP_AUTH_TOKEN)")
	fs.StringVar(&cfg.engineVersion, "engine-version", "", "Engine version under test (or MCP_ENGINE_VERSION, e.g. v1.5.1)")
	fs.StringVar(&cfg.casesPath, "cases", "eval/cases.yaml", "Path to Layer 2 YAML evaluation cases")
	fs.StringVar(&cfg.caseFilter, "case", "", "Optional substring filter on case ID")
	fs.StringVar(&cfg.category, "category", "", "Optional category filter (single_tool, multi_hop, edge_case)")
	fs.StringVar(&cfg.provider, "provider", "",
		"LLM provider: gemini or agentgateway (auto-selects agentgateway with --gateway-url, "+
			"or when AGENT_GATEWAY_URL is set without GEMINI_API_KEY)")
	fs.StringVar(&cfg.model, "model", "", "Model name for Layer 2 agent loop (or AGENT_GATEWAY_MODEL / EVAL_MODEL)")
	fs.StringVar(&cfg.judgeProvider, "judge-provider", "", "LLM provider for LLM-as-a-Judge (defaults to --provider)")
	fs.StringVar(&cfg.judgeModel, "judge-model", "", "Model name for LLM-as-a-Judge (defaults to --model or EVAL_JUDGE_MODEL)")
	fs.StringVar(&cfg.gatewayURL, "gateway-url", "", "Agent Gateway base or /chat/completions URL (or AGENT_GATEWAY_URL)")
	fs.StringVar(&cfg.gatewayAPIKey, "gateway-api-key", "", "Optional Bearer API key for Agent Gateway (or AGENT_GATEWAY_API_KEY)")
	fs.StringVar(&cfg.gatewayHeaders, "gateway-headers", "",
		"Optional custom headers for Agent Gateway as Key=Val,... or JSON (or AGENT_GATEWAY_HEADERS)")
	fs.StringVar(&cfg.geminiURL, "gemini-url", eval.DefaultGeminiBaseURL, "Gemini API base URL")
	fs.StringVar(&cfg.userID, "user-id", "", "Optional Sleeper user_id override")
	fs.StringVar(&cfg.leagueID, "league-id", "", "Optional Sleeper league_id override")
	fs.Int64Var(&cfg.maxLatencyMs, "max-latency-ms", eval.DefaultMaxLatencyMs, "Hard per-call latency budget in ms")
	fs.IntVar(&cfg.maxPayloadBytes, "max-payload-bytes", eval.DefaultMaxPayloadBytes, "Hard per-call payload budget in bytes")
	fs.IntVar(&cfg.maxTurns, "max-turns", 10, "Maximum tool-calling turns per Layer 2 case")
	fs.StringVar(&cfg.outDir, "out-dir", "eval/results", "Directory for timestamped JSON reports")
	fs.StringVar(&cfg.outPath, "out", "", "Explicit output JSON file path (overrides --out-dir)")
	fs.StringVar(&cfg.comparePath, "compare", "", "Path to a previous JSON report to diff regressions/improvements")
	fs.BoolVar(&cfg.strict, "strict", false, "Exit non-zero when any check/case fails or --compare detects regressions")
	fs.BoolVar(&cfg.noSave, "no-save", false, "Do not write JSON report to disk")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cfg, 0, false
		}
		return cfg, 2, false
	}

	if fs.NArg() > 0 {
		// Parsing stops there, so any flag after it would be ignored.
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q: mcp-eval takes only flags, such as --mode=contract\n", fs.Arg(0))
		return cfg, 2, false
	}

	// Not flag defaults: the usage text would print these, and they can hold secrets.
	cfg.gatewayURLFlag = strings.TrimSpace(cfg.gatewayURL) != ""
	cfg.gatewayURL = firstNonEmpty(cfg.gatewayURL, os.Getenv("AGENT_GATEWAY_URL"))
	cfg.gatewayAPIKey = firstNonEmpty(cfg.gatewayAPIKey, os.Getenv("AGENT_GATEWAY_API_KEY"))
	cfg.gatewayHeaders = firstNonEmpty(cfg.gatewayHeaders, os.Getenv("AGENT_GATEWAY_HEADERS"))

	cfg.mode = strings.ToLower(strings.TrimSpace(cfg.mode))
	switch cfg.mode {
	case modeContract, modeAgent, modeAll:
	default:
		_, _ = fmt.Fprintf(stderr, "%v: %q\n", errInvalidMode, cfg.mode)
		return cfg, 2, false
	}
	return cfg, 0, true
}

func executeEval(ctx context.Context, cfg *cliConfig) (*eval.Report, error) {
	// Preflight Layer 2 configuration (provider, URL/key, cases.yaml, non-empty filter) BEFORE running Layer 1
	// so --mode=all fails fast on missing config instead of wasting work.
	var prep *preparedAgentLayer
	if cfg.mode == modeAgent || cfg.mode == modeAll {
		var prepErr error
		prep, prepErr = prepareAgentLayer(cfg)
		if prepErr != nil {
			return nil, prepErr
		}
	}

	endpoint := eval.ResolveEndpoint(ctx, cfg.endpoint)
	token := eval.ResolveAuthToken(cfg.authToken)
	client := eval.NewClient(endpoint, token, 60*time.Second)

	report := &eval.Report{
		Mode:          cfg.mode,
		Timestamp:     time.Now().UTC(),
		Endpoint:      client.Endpoint(),
		EngineVersion: eval.ResolveEngineVersion(cfg.engineVersion, ""),
	}
	if prep != nil {
		report.Provider = prep.providerName
		report.Model = prep.modelName
		report.JudgeProvider = prep.judgeProviderName
		report.JudgeModel = prep.judgeModelName
	}

	if cfg.mode == modeContract || cfg.mode == modeAll {
		budgets := eval.DefaultBudgets()
		budgets.MaxLatencyMs = cfg.maxLatencyMs
		budgets.WarnLatencyMs = max(cfg.maxLatencyMs/2, 1)
		budgets.MaxPayloadBytes = cfg.maxPayloadBytes
		budgets.WarnPayloadBytes = max((cfg.maxPayloadBytes*3)/4, 1)

		contractRep, err := eval.RunContractSuite(ctx, client, &eval.ContractOptions{
			UserID:   cfg.userID,
			LeagueID: cfg.leagueID,
			Budgets:  budgets,
		})
		if err != nil {
			return nil, fmt.Errorf("run contract suite: %w", err)
		}
		report.Contract = contractRep
		report.ServerInfoVersion = contractRep.ServerInfoVersion
		report.EngineVersion = eval.ResolveEngineVersion(cfg.engineVersion, contractRep.ServerInfoVersion)
	}

	if prep != nil {
		agentRep, err := eval.RunAgentSuite(ctx, client, prep.agentProvider, prep.judgeProvider, prep.cases, eval.AgentOptions{
			UserID:     cfg.userID,
			LeagueID:   cfg.leagueID,
			CaseFilter: cfg.caseFilter,
			Category:   cfg.category,
			MaxTurns:   cfg.maxTurns,
		})
		// An interrupted suite still returns the cases that finished.
		if agentRep != nil && agentRep.CaseCount > 0 {
			report.Agent = agentRep
		}
		if err != nil {
			err = fmt.Errorf("run agent suite: %w", err)
			switch {
			case report.Agent != nil:
				return report, err
			case report.Contract != nil:
				report.Mode = modeContract
				return report, err
			default:
				return nil, err
			}
		}
	}

	return report, nil
}

func prepareAgentLayer(cfg *cliConfig) (*preparedAgentLayer, error) {
	provName, err := resolveAgentProviderName(cfg)
	if err != nil {
		return nil, err
	}
	modelName := resolveAgentModelName(provName, cfg.model)
	agentProvider, err := buildLLMProvider(provName, modelName, cfg)
	if err != nil {
		return nil, fmt.Errorf("init agent provider (%s): %w", provName, err)
	}

	judgeProvName, err := resolveJudgeProviderName(cfg, provName)
	if err != nil {
		return nil, err
	}
	judgeModelName := resolveJudgeModelName(judgeProvName, provName, modelName, cfg.judgeModel)
	judgeProvider, err := buildLLMProvider(judgeProvName, judgeModelName, cfg)
	if err != nil {
		return nil, fmt.Errorf("init judge provider (%s): %w", judgeProvName, err)
	}

	cases, err := eval.LoadCases(cfg.casesPath)
	if err != nil {
		return nil, fmt.Errorf("load cases: %w", err)
	}
	filtered, err := eval.FilterCases(cases, cfg.caseFilter, cfg.category)
	if err != nil {
		return nil, fmt.Errorf("filter cases: %w", err)
	}

	return &preparedAgentLayer{
		providerName:      provName,
		modelName:         modelName,
		judgeProviderName: judgeProvName,
		judgeModelName:    judgeModelName,
		agentProvider:     agentProvider,
		judgeProvider:     judgeProvider,
		cases:             filtered,
	}, nil
}

func resolveAgentProviderName(cfg *cliConfig) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(firstNonEmpty(cfg.provider, os.Getenv("EVAL_PROVIDER"))))
	if raw == "" {
		// --gateway-url names the provider, unless only the judge is meant to use the gateway. AGENT_GATEWAY_URL can
		// simply be left over in the environment, so there GEMINI_API_KEY comes first.
		judge := strings.ToLower(firstNonEmpty(cfg.judgeProvider, os.Getenv("EVAL_JUDGE_PROVIDER")))
		explicit := cfg.gatewayURLFlag && judge != eval.ProviderNameAgentGateway
		if explicit || (cfg.gatewayURL != "" && strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "") {
			return eval.ProviderNameAgentGateway, nil
		}
		return eval.ProviderNameGemini, nil
	}
	if raw != eval.ProviderNameGemini && raw != eval.ProviderNameAgentGateway {
		return "", fmt.Errorf("%w: %q", errInvalidProvider, raw)
	}
	return raw, nil
}

func resolveJudgeProviderName(cfg *cliConfig, agentProv string) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(firstNonEmpty(cfg.judgeProvider, os.Getenv("EVAL_JUDGE_PROVIDER"))))
	if raw == "" {
		return agentProv, nil
	}
	if raw != eval.ProviderNameGemini && raw != eval.ProviderNameAgentGateway {
		return "", fmt.Errorf("judge %w: %q", errInvalidProvider, raw)
	}
	return raw, nil
}

func resolveAgentModelName(provName, explicitModel string) string {
	if provName == eval.ProviderNameAgentGateway {
		return firstNonEmpty(explicitModel, os.Getenv("AGENT_GATEWAY_MODEL"), os.Getenv("EVAL_MODEL"))
	}
	return firstNonEmpty(explicitModel, os.Getenv("EVAL_MODEL"), eval.DefaultGeminiModel)
}

func resolveJudgeModelName(judgeProv, agentProv, agentModel, explicitJudgeModel string) string {
	if m := firstNonEmpty(explicitJudgeModel, os.Getenv("EVAL_JUDGE_MODEL")); m != "" {
		return m
	}
	if judgeProv == agentProv {
		return agentModel
	}
	if judgeProv == eval.ProviderNameGemini {
		return eval.DefaultGeminiModel
	}
	return firstNonEmpty(os.Getenv("AGENT_GATEWAY_MODEL"), os.Getenv("EVAL_MODEL"))
}

func buildLLMProvider(provName, modelName string, cfg *cliConfig) (eval.Provider, error) {
	switch provName {
	case eval.ProviderNameGemini:
		apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
		p, err := eval.NewGeminiProvider(apiKey, modelName, cfg.geminiURL, 90*time.Second)
		if err != nil {
			return nil, fmt.Errorf("gemini provider: %w", err)
		}
		return p, nil
	case eval.ProviderNameAgentGateway:
		headers, err := eval.ParseGatewayHeaders(cfg.gatewayHeaders)
		if err != nil {
			return nil, fmt.Errorf("parse gateway headers: %w", err)
		}
		p, err := eval.NewAgentGatewayProvider(eval.AgentGatewayConfig{
			BaseURL: cfg.gatewayURL,
			APIKey:  cfg.gatewayAPIKey,
			Model:   modelName,
			Headers: headers,
			Timeout: 90 * time.Second,
		})
		if err != nil {
			return nil, fmt.Errorf("agentgateway provider: %w", err)
		}
		return p, nil
	default:
		return nil, fmt.Errorf("%w: %q", errInvalidProvider, provName)
	}
}

func hasFailures(rep *eval.Report, diff *eval.ComparisonDiff) bool {
	if rep.Contract != nil && rep.Contract.FailCount > 0 {
		return true
	}
	if rep.Agent != nil && (rep.Agent.FailCount > 0 || rep.Agent.ErrorCount > 0) {
		return true
	}
	if diff != nil && (len(diff.Regressions) > 0 || len(diff.MissingFromCurr) > 0) {
		return true
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
