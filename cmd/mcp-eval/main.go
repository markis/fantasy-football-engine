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

var errInvalidMode = errors.New("invalid --mode (want contract, agent, or all)")

type cliConfig struct {
	mode            string
	endpoint        string
	authToken       string
	engineVersion   string
	casesPath       string
	caseFilter      string
	category        string
	model           string
	judgeModel      string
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
	agentProvider eval.Provider
	judgeProvider eval.Provider
	cases         []eval.Case
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, code, ok := parseFlags(args, stderr)
	if !ok {
		return code
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	report, execErr := executeEval(ctx, &cfg)
	if report == nil {
		_, _ = fmt.Fprintf(stderr, "mcp-eval failed: %v\n", execErr)
		return 1
	}

	// Even when --mode=all fails mid-way after completing Layer 1, emit and save
	// the completed Layer 1 report so its results are not lost.
	if err := eval.WriteScorecard(stdout, report); err != nil {
		_, _ = fmt.Fprintf(stderr, "write scorecard: %v\n", err)
		return 1
	}

	var diff *eval.ComparisonDiff
	if cfg.comparePath != "" {
		prev, loadErr := eval.LoadReport(cfg.comparePath)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "load --compare report: %v\n", loadErr)
			return 1
		}
		diff = eval.CompareReports(prev, report)
		if writeErr := eval.WriteComparison(stdout, diff); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "write comparison: %v\n", writeErr)
			return 1
		}
	}

	if !cfg.noSave {
		savedPath, saveErr := eval.SaveReport(cfg.outDir, cfg.outPath, report)
		if saveErr != nil {
			_, _ = fmt.Fprintf(stderr, "save report: %v\n", saveErr)
			return 1
		}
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

func parseFlags(args []string, stderr io.Writer) (cliConfig, int, bool) {
	var cfg cliConfig
	fs := flag.NewFlagSet("mcp-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultModel := envOr("EVAL_MODEL", eval.DefaultGeminiModel)
	defaultJudge := envOr("EVAL_JUDGE_MODEL", "")

	fs.StringVar(&cfg.mode, "mode", modeContract, "Evaluation mode: contract, agent, or all")
	fs.StringVar(&cfg.endpoint, "endpoint", "", "MCP Streamable HTTP endpoint (defaults to MCP_ENDPOINT, local dev, or remote)")
	fs.StringVar(&cfg.authToken, "auth-token", "", "Optional Bearer token for MCP endpoint (or MCP_AUTH_TOKEN)")
	fs.StringVar(&cfg.engineVersion, "engine-version", "", "Engine version under test (or MCP_ENGINE_VERSION, e.g. v1.5.1)")
	fs.StringVar(&cfg.casesPath, "cases", "eval/cases.yaml", "Path to Layer 2 YAML evaluation cases")
	fs.StringVar(&cfg.caseFilter, "case", "", "Optional substring filter on case ID")
	fs.StringVar(&cfg.category, "category", "", "Optional category filter (single_tool, multi_hop, edge_case)")
	fs.StringVar(&cfg.model, "model", defaultModel, "Gemini model for Layer 2 agent loop")
	fs.StringVar(&cfg.judgeModel, "judge-model", defaultJudge, "Gemini model for LLM-as-a-Judge (defaults to --model)")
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
	// Preflight Layer 2 configuration (API key, cases.yaml, non-empty filter) BEFORE running Layer 1
	// so --mode=all fails fast on missing GEMINI_API_KEY or bad --case filter instead of wasting work.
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
		Endpoint:      endpoint,
		EngineVersion: eval.ResolveEngineVersion(cfg.engineVersion, ""),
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
		if err != nil {
			if report.Contract != nil {
				report.Mode = modeContract
				return report, fmt.Errorf("run agent suite: %w", err)
			}
			return nil, fmt.Errorf("run agent suite: %w", err)
		}
		report.Agent = agentRep
	}

	return report, nil
}

func prepareAgentLayer(cfg *cliConfig) (*preparedAgentLayer, error) {
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	agentProvider, err := eval.NewGeminiProvider(apiKey, cfg.model, cfg.geminiURL, 90*time.Second)
	if err != nil {
		return nil, fmt.Errorf("init agent provider: %w", err)
	}
	judgeModel := cfg.judgeModel
	if strings.TrimSpace(judgeModel) == "" {
		judgeModel = cfg.model
	}
	judgeProvider, err := eval.NewGeminiProvider(apiKey, judgeModel, cfg.geminiURL, 90*time.Second)
	if err != nil {
		return nil, fmt.Errorf("init judge provider: %w", err)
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
		agentProvider: agentProvider,
		judgeProvider: judgeProvider,
		cases:         filtered,
	}, nil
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

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
