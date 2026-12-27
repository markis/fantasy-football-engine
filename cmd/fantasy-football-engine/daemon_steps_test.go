package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
	"ff-engine/internal/models"
	"ff-engine/internal/pipeline"
	"ff-engine/internal/scheduler"
	"ff-engine/internal/sleeper"
	ffsync "ff-engine/internal/sync"
)

var stepBatchLimit = regexp.MustCompile(`LIMIT\s+'?(\d+)`)

// newStepScheduler registers every step on the fake database. No step that is
// triggered in these tests may use a client that points at a real service.
func newStepScheduler(t *testing.T, database *daemonDB) *scheduler.Scheduler {
	t.Helper()
	return newStepSchedulerWithSleeper(t, database, "http://127.0.0.1:1")
}

func newStepSchedulerWithSleeper(t *testing.T, database *daemonDB, sleeperURL string) *scheduler.Scheduler {
	t.Helper()
	pool, err := db.New(t.Context(), database.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	sched, err := scheduler.New("UTC")
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	t.Cleanup(sched.Stop)

	const nowhere = "http://127.0.0.1:1"
	cfg := &config.Config{}
	embedClient := embed.New(nowhere, "test")
	llmClient := llm.New(llm.ProviderOpenAI, nowhere, "test", "", time.Second)
	sleeperClient := sleeper.New(sleeperURL)
	leaguemateSyncer := ffsync.NewLeaguemateSyncer(pool, sleeperClient)
	leaguemateSyncer.SetUserID("42")
	leaguemateAssessor := ffsync.NewLeaguemateAssessor(pool, llmClient)
	leaguemateAssessor.SetUserID("42")
	teamAssessor := ffsync.NewTeamAssessor(pool, sleeperClient)
	teamAssessor.SetOwner("42", map[string]models.LeagueFormat{"7": {Type: models.LeagueTypeDynasty}})
	embedder := pipeline.NewEmbedder(pool, embedClient, 1, 1)
	registerSteps(sched, cfg, pipeline.NewRSSFetcher(pool, nil), pipeline.NewBodyFetcher(pool), pipeline.NewChunker(pool),
		pipeline.NewEnricher(pool, llmClient, 1), embedder, pipeline.NewDedupChecker(pool),
		pipeline.NewClusterer(pool, embedder), pipeline.NewFactExtractor(pool, llmClient, embedClient),
		pipeline.NewStoryGenerator(pool, llmClient), pipeline.NewFPNewsFetcher(pool, cfg),
		ffsync.NewPlayerSyncer(pool, sleeperClient), ffsync.NewRankingsSyncer(pool), ffsync.NewFantasyCalcSyncer(pool),
		ffsync.NewFPInjuriesSyncer(pool, cfg), ffsync.NewFPRankingsSyncer(pool, cfg),
		leaguemateSyncer, ffsync.NewLeaguemateTradesSyncer(pool, sleeperClient),
		leaguemateAssessor, teamAssessor)
	return sched
}

// nextBatchLimits returns the row limits of the next n batch queries.
func nextBatchLimits(t *testing.T, database *daemonDB, n int) []int {
	t.Helper()
	limits := make([]int, 0, n)
	for len(limits) < n {
		sql := database.waitForStatement(t, "LIMIT")
		match := stepBatchLimit.FindStringSubmatch(sql)
		if match == nil {
			t.Fatalf("no row limit in %s", sql)
		}
		limit, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("limit %q: %v", match[1], err)
		}
		limits = append(limits, limit)
	}
	return limits
}

// TestRegisterSteps_BatchLimits checks each step's batch size without and with a
// limit in the job. For the combined steps this is also their order: dedup and
// enrich share one queue, so chunk, embed and dedup have to come before enrich.
func TestRegisterSteps_BatchLimits(t *testing.T) {
	database := newDaemonDB(t, nil)
	sched := newStepScheduler(t, database)
	for _, tc := range []struct {
		step                 string
		byDefault, withSeven []int
	}{
		{"pipeline.fetch_bodies", []int{20}, []int{7}},
		{"pipeline.chunk", []int{50}, []int{7}},
		{"pipeline.enrich", []int{50}, []int{7}},
		{"pipeline.embed_chunks", []int{100}, []int{7}},
		{"pipeline.dedup", []int{100}, []int{7}},
		{"pipeline.cluster", []int{200}, []int{7}},
		{"pipeline.facts", []int{50}, []int{7}},
		{"pipeline.stories", []int{10}, []int{7}},
		{"sync.assess_leaguemates", []int{12}, []int{7}},
		{"pipeline.chunk_embed", []int{50, 250}, []int{7, 35}},
		{"pipeline.enrich_embed_dedup_cluster", []int{50, 250, 50, 10, 200}, []int{50, 250, 50, 7, 200}},
	} {
		for limit, want := range map[int][]int{0: tc.byDefault, 7: tc.withSeven} {
			// Each run gets its own source, which these steps ignore: a run is skipped
			// while one of the same step and source goes on.
			job := &config.JobConfig{Name: tc.step, Source: strconv.Itoa(limit), Limit: limit}
			if err := sched.TriggerStep(t.Context(), tc.step, job); err != nil {
				t.Fatalf("trigger %s: %v", tc.step, err)
			}
			if got := nextBatchLimits(t, database, len(want)); !slices.Equal(got, want) {
				t.Errorf("%s with limit %d: batches of %v, want %v", tc.step, limit, got, want)
			}
		}
	}
}

func TestNameRanking(t *testing.T) {
	const step = "sync.rankings"
	dynastyDaddy := config.JobConfig{Step: step, Source: "Dynasty Daddy", Market: 14}
	keepTradeCut := config.JobConfig{Step: step, Source: "KeepTradeCut"}
	players := config.JobConfig{Step: "sync.players"}
	for _, tc := range []struct{ job, want config.JobConfig }{
		{config.JobConfig{Step: step}, dynastyDaddy},
		{config.JobConfig{Step: step, Source: "Dynasty Daddy"}, dynastyDaddy},
		{dynastyDaddy, dynastyDaddy},
		{keepTradeCut, keepTradeCut},
		{players, players},
	} {
		got := tc.job
		nameRanking(&got)
		if got != tc.want {
			t.Errorf("nameRanking(%+v) = %+v, want %+v", tc.job, got, tc.want)
		}
	}
}

// The combined step goes on after a failure, so that one broken stage does not
// hold up the others.
func TestRegisterSteps_CombinedStepContinuesAfterFailure(t *testing.T) {
	database := newDaemonDB(t, func(sql string) (daemonReply, bool) {
		return daemonReply{fails: true}, strings.Contains(sql, "LIMIT")
	})
	sched := newStepScheduler(t, database)
	if err := sched.TriggerStep(t.Context(), "pipeline.enrich_embed_dedup_cluster", &config.JobConfig{Name: "all"}); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if got, want := nextBatchLimits(t, database, 5), []int{50, 250, 50, 10, 200}; !slices.Equal(got, want) {
		t.Errorf("batches of %v, want %v", got, want)
	}
}

// backfillSleeper is a Sleeper API in week 5 with one completed trade in it.
type backfillSleeper struct {
	url string
	mu  sync.Mutex
	// weeks are the weeks whose transactions were requested.
	weeks []string
}

func newBackfillSleeper(t *testing.T, onTransactions func()) *backfillSleeper {
	t.Helper()
	fake := &backfillSleeper{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		week, isTransactions := strings.CutPrefix(r.URL.Path, "/league/L1/transactions/")
		switch {
		case r.URL.Path == "/state/nfl":
			_, _ = w.Write([]byte(`{"week":5,"season":"2026","season_type":"regular"}`))
		case isTransactions:
			fake.mu.Lock()
			fake.weeks = append(fake.weeks, week)
			fake.mu.Unlock()
			if onTransactions != nil {
				onTransactions()
			}
			if week == "5" {
				_, _ = w.Write([]byte(`[{"transaction_id":"T1","type":"trade","status":"complete","adds":{"4046":1},"drops":{"4046":2}},
					{"transaction_id":"T2","type":"waiver","status":"complete"}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	fake.url = server.URL
	return fake
}

func (s *backfillSleeper) requestedWeeks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.weeks)
}

// oneTrackedLeague answers the league query of the trades sync.
func oneTrackedLeague(sql string) (daemonReply, bool) {
	return daemonReply{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID},
		rows:  [][]string{{"L1", "in_season", "f"}},
	}, strings.Contains(sql, "SELECT league_id, status, is_owner_league FROM league")
}

func backfillConfig(t *testing.T, database *daemonDB, sleeperURL string) string {
	t.Helper()
	return writeDaemonConfig(t, `
database: {dsn: "`+database.dsn+`"}
sleeper: {baseUrl: "`+sleeperURL+`"}
`)
}

func TestRunTradesBackfill_ScansWeeks(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"every week so far by default", nil, []string{"5", "4", "3", "2", "1"}},
		{"only the weeks asked for", []string{"-weeks", "2"}, []string{"5", "4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := newDaemonDB(t, oneTrackedLeague)
			api := newBackfillSleeper(t, nil)
			args := append([]string{"-config", backfillConfig(t, database, api.url)}, tc.args...)
			var code int
			printed := captureBackfillOutput(t, func() { code = runTradesBackfill(args) })
			if code != 0 {
				t.Fatalf("exit code = %d, want 0", code)
			}
			if got := api.requestedWeeks(); !slices.Equal(got, tc.want) {
				t.Errorf("scanned weeks %v, want %v", got, tc.want)
			}
			if !strings.Contains(printed, "leagues scanned: 1, trades stored: 1\n") {
				t.Errorf("printed %q", printed)
			}
			if sql := database.waitForStatement(t, "INSERT INTO leaguemate_transaction"); !strings.Contains(sql, "'T1'") {
				t.Errorf("stored the wrong transaction: %s", sql)
			}
		})
	}
}

// Whoever runs a backfill has to know that trades are missing.
func TestRunTradesBackfill_ReportsMissedTrades(t *testing.T) {
	storeFails := func(sql string) (daemonReply, bool) {
		if strings.Contains(sql, "INSERT INTO leaguemate_transaction") && strings.Contains(sql, "'T1'") {
			return daemonReply{fails: true}, true
		}
		return oneTrackedLeague(sql)
	}
	for _, tc := range []struct {
		name     string
		database func(string) (daemonReply, bool)
		missing  string // the Sleeper path that answers 404
		want     string
	}{
		{"a week that cannot be read", oneTrackedLeague, "/league/L1/transactions/3", "1 league weeks could not be read"},
		{"a trade that cannot be stored", storeFails, "", ""},
		{"an unknown current week", oneTrackedLeague, "/state/nfl", "current week"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newBackfillSleeper(t, nil)
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.missing {
					http.NotFound(w, r)
					return
				}
				http.Redirect(w, r, api.url+r.URL.Path, http.StatusFound)
			}))
			defer front.Close()
			args := []string{"-config", backfillConfig(t, newDaemonDB(t, tc.database), front.URL)}
			var code int
			printed := captureBackfillOutput(t, func() { code = runTradesBackfill(args) })
			if code != 1 || !strings.Contains(printed, tc.want) {
				t.Errorf("exit code = %d, printed %q; want 1 and %q", code, printed, tc.want)
			}
		})
	}
}

// The jobs that read from Sleeper have no user waiting for them, so they go on
// trying when an MCP tool would have given up after three attempts.
func TestRegisterSteps_SleeperJobsArePatient(t *testing.T) {
	const attempts = 4
	reached := make(chan string, 100)
	steps := []string{"sync.players", "sync.leaguemates", "sync.leaguemates_trades", "sync.assess_teams"}
	for _, step := range steps {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == attempts {
				reached <- step
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)
		sched := newStepSchedulerWithSleeper(t, newDaemonDB(t, nil), server.URL)
		if err := sched.TriggerStep(t.Context(), step, &config.JobConfig{Name: step}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	for range steps {
		select {
		case step := <-reached:
			// Two requests with three attempts each would be there after 4 s.
			if elapsed := time.Since(start); elapsed < 6*time.Second {
				t.Errorf("%s gave up on its first request within %v", step, elapsed)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a job gave up on its first request")
		}
	}
}

// A backfill that a signal cut short must not look complete.
func TestRunTradesBackfill_InterruptedIsNotSuccess(t *testing.T) {
	allowSelfSIGTERM(t)
	release := make(chan struct{})
	var once sync.Once
	database := newDaemonDB(t, oneTrackedLeague)
	api := newBackfillSleeper(t, func() {
		once.Do(func() { sendSelfSIGTERM(t) })
		<-release
	})
	done := make(chan int, 1)
	var code int
	printed := captureBackfillOutput(t, func() {
		go func() { done <- runTradesBackfill([]string{"-config", backfillConfig(t, database, api.url)}) }()
		code = waitForExitCode(t, done)
	})
	close(release)
	if code != 1 || strings.Contains(printed, "trades stored") {
		t.Errorf("exit code = %d, printed %q; want 1 and no summary", code, printed)
	}
}
