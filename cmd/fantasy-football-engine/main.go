package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/googleauth"
	"ff-engine/internal/health"
	"ff-engine/internal/httpserver"
	"ff-engine/internal/llm"
	"ff-engine/internal/mcp"
	"ff-engine/internal/pipeline"
	"ff-engine/internal/query"
	"ff-engine/internal/scheduler"
	"ff-engine/internal/sleeper"
	ffsync "ff-engine/internal/sync"
	"ff-engine/internal/telemetry"
	"ff-engine/internal/util"
)

// googleAuthTimeout limits a request to Google about a token.
const googleAuthTimeout = 5 * time.Second

// The release and the commit of this build. The image build sets them, see the
// Containerfile.
var version, commit string

// evergreenPatterns extracts the evergreen URL-substring blocklist from config.
func evergreenPatterns(es []config.EvergreenPattern) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		if e.Pattern != "" {
			out = append(out, e.Pattern)
		}
	}
	return out
}

func main() {
	// `health` subcommand: Docker HEALTHCHECK on distroless images, where no
	// shell/curl/wget is available. It HTTP-probes the running daemon's
	// /readyz endpoint and exits 0 (healthy) / 1 (unhealthy). It loads no
	// config and touches no DB — the daemon's own /readyz does the dependency
	// check, so this exercises the real serving path.
	if len(os.Args) > 1 && os.Args[1] == "health" {
		os.Exit(runHealthCheck(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "backfill-trades" {
		os.Exit(runTradesBackfill(os.Args[2:]))
	}

	os.Exit(run(os.Args[1:]))
}

// signalContext returns a context that the first SIGINT or SIGTERM cancels.
// That signal also restores the default handling, so a second one ends the
// process at once instead of being swallowed while a slow shutdown drains.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

// run loads config, wires all subsystems, and blocks until a shutdown signal
// is received or the MCP server fails. It returns the process exit code.
func run(args []string) int {
	fs := flag.NewFlagSet("fantasy-football-engine", flag.ContinueOnError)
	configPath := fs.String("config", "config.yaml", "Path to config file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	ctx, stop := signalContext()
	defer stop()

	// Load config
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return 1
	}

	// Init telemetry
	telemetryProvider, err := telemetry.Init(&telemetry.Config{
		ServiceName:  cfg.Telemetry.ServiceName,
		OTelEndpoint: cfg.Telemetry.OTelEndpoint,
		Protocol:     cfg.Telemetry.Protocol,
		MetricsAddr:  cfg.Telemetry.MetricsAddr,
		Env:          cfg.Telemetry.Env,
		SampleRate:   cfg.Telemetry.SampleRate,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "telemetry init: %v\n", err)
		return 1
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		telemetryProvider.Shutdown(shutdownCtx)
	}()

	slog.Info("starting fantasy-football-engine", "mcp_addr", cfg.Server.MCPAddr,
		"sleeper_user", cfg.Sleeper.UserID, "league_formats", len(cfg.Sleeper.LeagueFormats()))

	// Connect to database (cancellable on SIGINT/SIGTERM during startup retries)
	pool, err := db.New(ctx, cfg.Database.DSN)
	if err != nil {
		return startupFailed(ctx, "database connection", err)
	}
	defer pool.Close()

	// Run migrations (in-place upgrade: marks existing migrations as applied)
	if migrErr := pool.RunMigrations(ctx); migrErr != nil {
		return startupFailed(ctx, "migrations", migrErr)
	}

	// Readiness checker: pings the daemon's own Postgres pool. Exposed at
	// GET /readyz and consumed by Kubernetes HTTP probes and the `health`
	// subcommand (Docker HEALTHCHECK) alike.
	healthChecker := health.New(pool)

	// Initialize clients
	embedClient := embed.New(cfg.Embeddings.URL, cfg.Embeddings.Model)
	llmClient := llm.New(cfg.LLM.Provider, cfg.LLM.URL, cfg.LLM.Model, cfg.LLM.APIKey, cfg.LLMTimeout())
	sleeperClient := sleeper.New(cfg.Sleeper.BaseURL)
	sleeperGraphQL := sleeper.NewGraphQL(cfg.Sleeper.GraphqlURL, cfg.Sleeper.Token)
	sleeperLimiter := sleeper.NewRateLimiter(cfg.Sleeper.RateLimitPerMin)
	sleeperClient.SetRateLimiter(sleeperLimiter)
	sleeperGraphQL.SetRateLimiter(sleeperLimiter)

	// Initialize pipeline components
	rssFetcher := pipeline.NewRSSFetcher(pool, evergreenPatterns(cfg.Evergreen))
	bodyFetcher := pipeline.NewBodyFetcher(pool)
	chunker := pipeline.NewChunker(pool)
	enricher := pipeline.NewEnricher(pool, llmClient, cfg.LLM.MaxConcurrency)
	embedder := pipeline.NewEmbedder(pool, embedClient, cfg.Embeddings.BatchSize, cfg.Embeddings.MaxConcurrency)
	dedupChecker := pipeline.NewDedupChecker(pool)
	clusterer := pipeline.NewClusterer(pool, embedder)
	factExtractor := pipeline.NewFactExtractor(pool, llmClient, embedClient)
	storyGenerator := pipeline.NewStoryGenerator(pool, llmClient)
	fpNewsFetcher := pipeline.NewFPNewsFetcher(pool, cfg)

	// Initialize sync components
	playerSyncer := ffsync.NewPlayerSyncer(pool, sleeperClient)
	rankingsSyncer := ffsync.NewRankingsSyncer(pool)
	fcSyncer := ffsync.NewFantasyCalcSyncer(pool)
	fpInjuriesSyncer := ffsync.NewFPInjuriesSyncer(pool, cfg)
	fpRankingsSyncer := ffsync.NewFPRankingsSyncer(pool, cfg)
	leaguemateSyncer := ffsync.NewLeaguemateSyncer(pool, sleeperClient)
	leaguemateSyncer.SetUserID(cfg.Sleeper.UserID)
	tradesSyncer := ffsync.NewLeaguemateTradesSyncer(pool, sleeperClient)
	leaguemateAssessor := ffsync.NewLeaguemateAssessor(pool, llmClient)
	leaguemateAssessor.SetUserID(cfg.Sleeper.UserID)
	leaguemateAssessor.SetTimezone(cfg.Scheduler.Timezone)
	teamAssessor := ffsync.NewTeamAssessor(pool, sleeperClient)
	teamAssessor.SetOwner(cfg.Sleeper.UserID, cfg.Sleeper.LeagueFormats())

	// Initialize query service
	queryService := query.New(pool, embedClient, sleeperClient)
	queryService.SetSleeperGraphQL(sleeperGraphQL)
	queryService.SetLeagueFormats(cfg.Sleeper.LeagueFormats())

	// Initialize MCP server
	mcpConfig := &mcp.Config{
		Release:         version,
		Commit:          commit,
		DefaultUserID:   cfg.Sleeper.UserID,
		HasSleeperToken: cfg.Sleeper.Token != "",
		ReadOnly:        cfg.Server.MCPReadOnly,
		AuthToken:       cfg.Server.MCPAuthToken,
		AllowedOrigins:  cfg.Server.MCPAllowedOrigins,
		PublicURL:       cfg.Server.PublicURL,
	}
	if google := cfg.Server.GoogleAuth; google.Enabled() {
		mcpConfig.Google = googleauth.New(googleauth.Config{
			ClientID:      google.ClientID,
			AllowedDomain: google.AllowedDomain,
		}, telemetry.NewHTTPClient(googleAuthTimeout))
	}
	mcpServer := mcp.New(queryService, mcpConfig)
	server := httpserver.New(cfg.Server.MCPAddr, mcpServer, mcpServer.Discovery(), mcpServer.ToolCount(), healthChecker)

	// Initialize scheduler
	sched, err := scheduler.New(cfg.Scheduler.Timezone)
	if err != nil {
		slog.Error("scheduler init", "err", err)
		return 1
	}

	// Register step functions
	registerSteps(sched, cfg, rssFetcher, bodyFetcher, chunker, enricher, embedder, dedupChecker,
		clusterer, factExtractor, storyGenerator, fpNewsFetcher,
		playerSyncer, rankingsSyncer, fcSyncer, fpInjuriesSyncer, fpRankingsSyncer,
		leaguemateSyncer, tradesSyncer, leaguemateAssessor, teamAssessor)

	// Register cron jobs from config
	for i := range cfg.Scheduler.Jobs {
		nameRanking(&cfg.Scheduler.Jobs[i])
		if err := sched.AddJob(&cfg.Scheduler.Jobs[i]); err != nil {
			slog.Warn("add cron job", "name", cfg.Scheduler.Jobs[i].Name, "err", err)
		}
	}

	// Configure Prometheus metrics server (if configured)
	var metricsServer *http.Server
	if cfg.Telemetry.MetricsAddr != "" {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", telemetryProvider.PrometheusHandler())
		metricsServer = &http.Server{
			Addr:              cfg.Telemetry.MetricsAddr,
			Handler:           metricsMux,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      10 * time.Second,
			ReadHeaderTimeout: 2 * time.Second,
		}
	}

	slog.Info("fantasy-football-engine running", "mcp_addr", cfg.Server.MCPAddr, "jobs", len(cfg.Scheduler.Jobs))

	return serveAndWait(ctx, server, sched, metricsServer)
}

// nameRanking fills in the ranking that a sync.rankings job without a source or
// market works on. The scheduler can then tell whether two of these jobs do the
// same work; without them it would let such a job block the sync of every ranking.
func nameRanking(job *config.JobConfig) {
	if job.Step == "sync.rankings" {
		job.Market, job.Source = ffsync.NormalizeRankingsTarget(job.Market, job.Source)
	}
}

// startupFailed logs why startup ended at step and returns the exit code. A
// signal that arrives this early is a requested stop like any later one, so it
// is neither logged as an error nor turned into a failing exit code.
func startupFailed(ctx context.Context, step string, err error) int {
	if ctx.Err() != nil {
		slog.Info("shutdown signal received during startup", "cause", context.Cause(ctx), "step", step, "err", err)
		return 0
	}
	slog.Error(step, "err", err)
	return 1
}

// serveAndWait starts the scheduler, MCP server, and optional metrics server,
// blocks until ctx is canceled or the MCP server fails, and then drains all
// subsystems cleanly before returning the exit code.
func serveAndWait(
	ctx context.Context,
	mcpServer *httpserver.Server,
	sched *scheduler.Scheduler,
	metricsServer *http.Server,
) int {
	sched.Start()

	mcpErrCh := make(chan error, 1)
	go func() {
		if err := mcpServer.Start(); err != nil {
			mcpErrCh <- err
		}
		close(mcpErrCh)
	}()

	var metricsDone chan struct{}
	if metricsServer != nil {
		metricsDone = make(chan struct{})
		go func() {
			defer close(metricsDone)
			slog.Info("metrics server starting", "addr", metricsServer.Addr)
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("metrics server", "err", err)
			}
		}()
	}

	exitCode := 0
	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received", "cause", context.Cause(ctx))
	case err, ok := <-mcpErrCh:
		if ok && err != nil {
			slog.Error("MCP server failed", "err", err)
			exitCode = 1
		}
	}

	// Stop the scheduler while MCP drains, not after it: one slow request would
	// otherwise keep cron starting new jobs, and leave running ones uncanceled,
	// for the whole drain. The caller closes the database pool after this, so
	// wait for both.
	var schedStop sync.WaitGroup
	schedStop.Go(sched.Stop)

	mcpShutdownCtx, mcpCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	if err := mcpServer.Shutdown(mcpShutdownCtx); err != nil {
		slog.Warn("MCP server shutdown", "err", err)
	}
	mcpCancel()

	// Stop has canceled the in-flight jobs; wait for them to unwind.
	schedStop.Wait()

	if metricsServer != nil {
		metricsShutdownCtx, metricsCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := metricsServer.Shutdown(metricsShutdownCtx); err != nil {
			slog.Warn("metrics server shutdown", "err", err)
		}
		metricsCancel()
		<-metricsDone
	}

	// Wait for the MCP server goroutine to finish cleanly.
	for err := range mcpErrCh {
		if err != nil {
			slog.Warn("MCP server exited with error during shutdown", "err", err)
		}
	}

	slog.Info("fantasy-football-engine stopped")
	return exitCode
}

func registerSteps(
	sched *scheduler.Scheduler,
	cfg *config.Config,
	rssFetcher *pipeline.RSSFetcher,
	bodyFetcher *pipeline.BodyFetcher,
	chunker *pipeline.Chunker,
	enricher *pipeline.Enricher,
	embedder *pipeline.Embedder,
	dedupChecker *pipeline.DedupChecker,
	clusterer *pipeline.Clusterer,
	factExtractor *pipeline.FactExtractor,
	storyGenerator *pipeline.StoryGenerator,
	fpNewsFetcher *pipeline.FPNewsFetcher,
	playerSyncer *ffsync.PlayerSyncer,
	rankingsSyncer *ffsync.RankingsSyncer,
	fcSyncer *ffsync.FantasyCalcSyncer,
	fpInjuriesSyncer *ffsync.FPInjuriesSyncer,
	fpRankingsSyncer *ffsync.FPRankingsSyncer,
	leaguemateSyncer *ffsync.LeaguemateSyncer,
	tradesSyncer *ffsync.LeaguemateTradesSyncer,
	leaguemateAssessor *ffsync.LeaguemateAssessor,
	teamAssessor *ffsync.TeamAssessor,
) {
	// Pipeline: fetch RSS. Sources are independent, so fetch them
	// concurrently (bounded) instead of one at a time; each worker logs its
	// own failure and returns nil so one bad feed can't cancel the rest.
	sched.RegisterStep("pipeline.fetch", func(ctx context.Context, _ config.JobConfig) error {
		urls := make([]string, 0, len(cfg.Sources))
		for _, src := range cfg.Sources {
			urls = append(urls, src.URL)
		}
		return fetchFeeds(ctx, urls, func(ctx context.Context, url string) error {
			_, err := rssFetcher.Fetch(ctx, url, 45)
			return err
		})
	})

	// Pipeline: fetch bodies
	sched.RegisterStep("pipeline.fetch_bodies", func(ctx context.Context, job config.JobConfig) error {
		limit := 20
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := bodyFetcher.FetchBatch(ctx, limit)
		return err
	})

	// Pipeline: chunk
	sched.RegisterStep("pipeline.chunk", func(ctx context.Context, job config.JobConfig) error {
		limit := 50
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := chunker.ChunkBatch(ctx, limit)
		return err
	})

	// Pipeline: fetch FP news
	sched.RegisterStep("pipeline.fetch_fp_news", func(ctx context.Context, _ config.JobConfig) error {
		_, err := fpNewsFetcher.Fetch(ctx)
		return err
	})

	// Pipeline: enrich
	sched.RegisterStep("pipeline.enrich", func(ctx context.Context, job config.JobConfig) error {
		limit := 50
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := enricher.EnrichBatch(ctx, limit)
		return err
	})

	// Pipeline: embed chunks
	sched.RegisterStep("pipeline.embed_chunks", func(ctx context.Context, job config.JobConfig) error {
		limit := 100
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := embedder.EmbedChunkBatch(ctx, limit)
		return err
	})

	// Pipeline: dedup
	sched.RegisterStep("pipeline.dedup", func(ctx context.Context, job config.JobConfig) error {
		limit := 100
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := dedupChecker.CheckBatch(ctx, limit)
		return err
	})

	// Pipeline: cluster
	sched.RegisterStep("pipeline.cluster", func(ctx context.Context, job config.JobConfig) error {
		limit := 200
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := clusterer.AssignBatch(ctx, limit)
		return err
	})

	// Pipeline: facts
	sched.RegisterStep("pipeline.facts", func(ctx context.Context, job config.JobConfig) error {
		limit := 50
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := factExtractor.ExtractBatch(ctx, limit)
		return err
	})

	// Pipeline: stories
	sched.RegisterStep("pipeline.stories", func(ctx context.Context, job config.JobConfig) error {
		limit := 10
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, err := storyGenerator.GenerateBatch(ctx, limit)
		return err
	})

	// Sync: players
	sched.RegisterStep("sync.players", func(ctx context.Context, _ config.JobConfig) error {
		_, err := playerSyncer.Sync(telemetry.WithPatience(ctx))
		return err
	})

	// Sync: rankings (RankingsSyncer.Sync defaults an unset
	// pair (0, "") to Dynasty Daddy market 14 rather than KTC market 0).
	sched.RegisterStep("sync.rankings", func(ctx context.Context, job config.JobConfig) error {
		_, err := rankingsSyncer.Sync(ctx, job.Market, job.Source)
		return err
	})

	// Sync: FantasyCalc
	sched.RegisterStep("sync.fantasycalc", func(ctx context.Context, _ config.JobConfig) error {
		_, err := fcSyncer.SyncAll(ctx)
		return err
	})

	// Sync: FP injuries
	sched.RegisterStep("sync.fp_injuries", func(ctx context.Context, _ config.JobConfig) error {
		_, err := fpInjuriesSyncer.Sync(ctx)
		return err
	})

	// Sync: FP rankings
	sched.RegisterStep("sync.fp_rankings", func(ctx context.Context, _ config.JobConfig) error {
		_, err := fpRankingsSyncer.Sync(ctx)
		return err
	})

	// Sync: leaguemates
	sched.RegisterStep("sync.leaguemates", func(ctx context.Context, _ config.JobConfig) error {
		_, err := leaguemateSyncer.Sync(telemetry.WithPatience(ctx), 15, "")
		return err
	})

	// Sync: leaguemate trades
	sched.RegisterStep("sync.leaguemates_trades", func(ctx context.Context, _ config.JobConfig) error {
		_, err := tradesSyncer.Sync(telemetry.WithPatience(ctx), 3)
		return err
	})

	// Sync: assess leaguemates
	sched.RegisterStep("sync.assess_leaguemates", func(ctx context.Context, job config.JobConfig) error {
		batch := 12
		if job.Limit > 0 {
			batch = job.Limit
		}
		_, err := leaguemateAssessor.Assess(ctx, batch)
		return err
	})

	// Sync: assess teams
	sched.RegisterStep("sync.assess_teams", func(ctx context.Context, _ config.JobConfig) error {
		_, err := teamAssessor.Assess(telemetry.WithPatience(ctx))
		return err
	})

	// Combined step: chunk+embed + dedup + enrich + cluster (cron #5).
	// Order matters: dedup and enrich both claim work from the same
	// `quality_score IS NULL` queue, so dedup must run first — otherwise
	// enrich (which sets quality_score on every item it classifies) empties
	// that queue before dedup ever sees it. chunk+embed runs before dedup so
	// semantic dedup has chunk embeddings to compare; cluster runs last since
	// it takes only items that enrich found relevant and that dedup did not mark
	// as duplicates (quality_score >= 0).
	sched.RegisterStep("pipeline.enrich_embed_dedup_cluster", func(ctx context.Context, job config.JobConfig) error {
		limit := 10
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, errChunk := chunker.ChunkBatch(ctx, 50)
		_, errEmbed := embedder.EmbedChunkBatch(ctx, 250)
		_, errDedup := dedupChecker.CheckBatch(ctx, 50)
		_, errEnrich := enricher.EnrichBatch(ctx, limit)
		_, errCluster := clusterer.AssignBatch(ctx, 200)
		return errors.Join(errChunk, errEmbed, errDedup, errEnrich, errCluster)
	})

	// Combined step: chunk + embed chunks.
	sched.RegisterStep("pipeline.chunk_embed", func(ctx context.Context, job config.JobConfig) error {
		limit := 50
		if job.Limit > 0 {
			limit = job.Limit
		}
		_, errChunk := chunker.ChunkBatch(ctx, limit)
		_, errEmbed := embedder.EmbedChunkBatch(ctx, limit*5)
		return errors.Join(errChunk, errEmbed)
	})
}

// runHealthCheck implements the `health` subcommand for Docker HEALTHCHECK on
// distroless images (no curl/wget). It HTTP-GETs the running daemon's
// /readyz endpoint and returns 0 on HTTP 200, 1 otherwise. Only the port is
// needed — the daemon's /readyz performs the actual dependency probe against
// its own Postgres pool, so this exercises the real serving path rather than
// opening a fresh DB connection.
func runHealthCheck(args []string) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:3100", "daemon address to probe")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	ctx, stop := signalContext()
	defer stop()

	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+*addr+"/readyz", http.NoBody)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

// backfillWeeksFallback is how many weeks the trades backfill scans when the
// NFL state gives no current week (before the first preseason week, or when the
// state could not be read): the whole regular season.
const backfillWeeksFallback = 18

// runTradesBackfill implements the `backfill-trades` subcommand: one run of
// the leaguemate-trades sync over a span of weeks. The scheduled job only
// scans the three most recent weeks, so this is how trades from earlier weeks
// are caught up. With no -weeks it scans every week of the season so far. Only
// Sleeper's current season is scanned: once Sleeper moves on to the next one,
// the finished season is out of reach. Scanning a week again is safe: a trade
// is stored once per transaction id. It returns the process exit code.
func runTradesBackfill(args []string) int {
	fs := flag.NewFlagSet("backfill-trades", flag.ContinueOnError)
	configPath := fs.String("config", "config.yaml", "Path to config file")
	weeks := fs.Int("weeks", 0, "Most recent weeks to scan, up to the current one; 0 scans every week so far")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return 1
	}

	ctx, stop := signalContext()
	defer stop()

	// Like the daemon: connect, make sure the schema is current, then sync.
	pool, err := db.New(ctx, cfg.Database.DSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "database connection: %v\n", err)
		return 1
	}
	defer pool.Close()
	if migrErr := pool.RunMigrations(ctx); migrErr != nil {
		fmt.Fprintf(os.Stderr, "migrations: %v\n", migrErr)
		return 1
	}

	sleeperClient := sleeper.New(cfg.Sleeper.BaseURL)
	sleeperClient.SetRateLimiter(sleeper.NewRateLimiter(cfg.Sleeper.RateLimitPerMin))
	ctx = telemetry.WithPatience(ctx)
	// Without the current week, CurrentWeek returns a guess that can miss weeks.
	if _, stateErr := sleeperClient.GetNFLState(ctx); stateErr != nil {
		fmt.Fprintf(os.Stderr, "get the current week: %v\n", stateErr)
		return 1
	}
	currentWeek := sleeperClient.CurrentWeek(ctx)
	scan := *weeks
	if scan <= 0 {
		scan = backfillWeeks(currentWeek)
	}
	fmt.Fprintf(os.Stdout, "scanning season %s: the most recent %d weeks (current week %d)\n",
		sleeperClient.CurrentSeason(ctx), scan, currentWeek)

	result, err := ffsync.NewLeaguemateTradesSyncer(pool, sleeperClient).Sync(ctx, scan)
	if ctx.Err() != nil {
		fmt.Fprintf(os.Stderr, "trades sync interrupted: %v\n", context.Cause(ctx))
		return 1
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "trades sync: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "leagues scanned: %d, trades stored: %d\n", result.LeaguesScanned, result.TradesStored)
	if result.WeeksFailed > 0 || result.TradesFailed > 0 {
		fmt.Fprintf(os.Stderr, "incomplete, run it again: %d league weeks could not be read, %d trades could not be stored\n",
			result.WeeksFailed, result.TradesFailed)
		return 1
	}
	return 0
}

// backfillWeeks returns how many recent weeks cover the whole season so far.
func backfillWeeks(currentWeek int) int {
	if currentWeek > 0 {
		return currentWeek
	}
	return backfillWeeksFallback
}

// fetchFeeds runs fetch for every feed, a few at a time. A feed that fails is
// logged; fetchFeeds returns an error if every feed fails or ctx ends.
func fetchFeeds(ctx context.Context, urls []string, fetch func(ctx context.Context, url string) error) error {
	var mu sync.Mutex
	var outcomes util.BatchErrors
	var g errgroup.Group
	g.SetLimit(8)
	for _, url := range urls {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			err := fetch(ctx, url)
			if err != nil {
				slog.Warn("fetch RSS", "url", url, "err", err)
			}
			mu.Lock()
			defer mu.Unlock()
			outcomes.Record(err)
			return nil
		})
	}
	_ = g.Wait() //nolint:errcheck // the functions return no error; outcomes holds the failures
	return outcomes.Err(ctx, "fetch feeds")
}
