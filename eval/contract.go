package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	categoryHealth     = "health"
	categoryRegression = "regression"
	categoryBudget     = "budget"

	freshnessMaxAgeDays = 45
	sleeperTypeDynasty  = 2
	finalPostseasonWeek = 4 // Sleeper counts postseason weeks from 1; the last is the Super Bowl

	checkIDUserLeagues       = "health.get_user_leagues"
	checkNameUserLeagues     = "Core health: get_user_leagues"
	checkIDSearchPlayers     = "health.search_players"
	checkNameSearchPlayers   = "Core health: search_players"
	checkIDSleeperScores     = "health.sleeper_scores"
	checkNameSleeperScores   = "Core health: sleeper_scores"
	checkIDRankingsKTC       = "regression.rankings_ktc_alias"
	checkNameRankingsKTC     = "Error ergonomics: get_rankings({'source':'ktc'})"
	checkIDDraftPickTrade    = "regression.evaluate_trade_draft_pick"
	checkNameDraftPickTrade  = "Draft pick edge case: evaluate_trade with '2027 1st'"
	checkIDWeeklyStats       = "regression.weekly_stats_prekickoff_and_teams"
	checkNameWeeklyStats     = "Pre-kickoff & player-only rows: sleeper_weekly_stats"
	checkIDTrendingEnriched  = "regression.trending_players_enriched"
	checkNameTrendingEnrich  = "Enrichment check: get_trending_players includes names/positions/teams"
	checkIDContentFreshness  = "regression.content_freshness"
	checkNameContentFresh    = "Freshness: search_facts, search_news, get_stories, get_study_material"
	checkIDLatencyAndPayload = "budget.latency_and_payload"
)

// ContractOptions configures Layer 1 deterministic checks.
type ContractOptions struct {
	UserID       string
	LeagueID     string
	Budgets      Budgets
	ReferenceNow time.Time
}

type contractRunner struct {
	client           *Client
	opts             ContractOptions
	explicitLeagueID string
	tools            []ToolDef
	disc             DiscoveredContext
	checks           []CheckResult
	metrics          []ToolMetricSummary
}

// RunContractSuite executes all Layer 1 schema, health, edge-case, freshness, and budget checks.
// A run that is canceled half-way returns no report.
func RunContractSuite(ctx context.Context, client *Client, opts *ContractOptions) (*ContractReport, error) {
	start := time.Now()
	resolved := ContractOptions{}
	if opts != nil {
		resolved = *opts
	}
	defaults := DefaultBudgets()
	if resolved.Budgets.MaxLatencyMs <= 0 {
		resolved.Budgets.WarnLatencyMs, resolved.Budgets.MaxLatencyMs = defaults.WarnLatencyMs, defaults.MaxLatencyMs
	}
	if resolved.Budgets.MaxPayloadBytes <= 0 {
		resolved.Budgets.WarnPayloadBytes, resolved.Budgets.MaxPayloadBytes = defaults.WarnPayloadBytes, defaults.MaxPayloadBytes
	}
	if resolved.ReferenceNow.IsZero() {
		resolved.ReferenceNow = time.Now().UTC()
	}

	r := &contractRunner{
		client:           client,
		opts:             resolved,
		explicitLeagueID: strings.TrimSpace(resolved.LeagueID),
	}

	initRes, err := client.Initialize(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp initialize failed: %w", err)
	}
	r.checks = append(r.checks, CheckResult{
		ID:        "health.initialize",
		Category:  categoryHealth,
		Name:      "MCP initialize handshake",
		Status:    StatusPass,
		LatencyMs: initRes.LatencyMs,
		Message: fmt.Sprintf("Connected to %s (serverInfo.version=%s, protocol=%s)",
			initRes.ServerName, initRes.ServerVersion, initRes.ProtocolVersion),
	})

	tools, listBytes, listLatency, err := client.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp tools/list failed: %w", err)
	}
	r.tools = tools
	r.recordMetric(methodToolsList, categorySchema, listLatency, listBytes, false, false, "")

	// 1. Schema & Description Audit.
	r.checks = append(r.checks, AuditToolSchemas(ctx, client, tools)...)

	// Discover default user ID from flags/env/config/schema before functional checks.
	r.disc.UserID = DiscoverUserID(resolved.UserID, tools)

	// 2. Functional, Edge-Case & Regression Checks.
	r.runCoreHealthChecks(ctx)
	r.discoverLeaguemateContext(ctx)
	r.runErrorErgonomicsCheck(ctx)
	r.runDraftPickTradeCheck(ctx)
	r.runWeeklyStatsCheck(ctx)
	r.runTrendingEnrichmentCheck(ctx)
	r.runFreshnessChecks(ctx)

	// 3. Latency & Payload Budgets.
	r.runPayloadBudgetProbes(ctx)
	r.checks = append(r.checks, r.evaluateBudgetsCheck())

	if ctxErr := ctx.Err(); ctxErr != nil {
		// The checks since then failed because the run was canceled, which says nothing about the server.
		return nil, fmt.Errorf("interrupted: %w", ctxErr)
	}

	report := &ContractReport{
		Endpoint:          client.Endpoint(),
		ServerInfoVersion: initRes.ServerVersion,
		StartedAt:         start.UTC(),
		DurationMs:        time.Since(start).Milliseconds(),
		ToolCount:         len(tools),
		Budgets:           resolved.Budgets,
		Discovered:        r.disc,
		Checks:            r.checks,
		ToolMetrics:       r.metrics,
	}
	for i := range report.Checks {
		switch report.Checks[i].Status {
		case StatusPass:
			report.PassCount++
		case StatusWarn:
			report.WarnCount++
		case StatusFail, StatusError:
			report.FailCount++
		case StatusSkip:
			report.SkipCount++
		}
	}
	return report, nil
}

// DiscoverUserID resolves the Sleeper owner user_id from explicit flag, env vars,
// evaluate_roster's schema default, or local config.yaml.
func DiscoverUserID(explicit string, tools []ToolDef) string {
	for _, candidate := range []string{
		explicit,
		os.Getenv("EVAL_USER_ID"),
		os.Getenv("SLEEPER_USER_ID"),
	} {
		if s := strings.TrimSpace(candidate); s != "" {
			return s
		}
	}
	for _, t := range tools {
		if t.Name != toolEvaluateRoster {
			continue
		}
		props := asMap(t.InputSchema[schemaKeyProperties])
		userProp := asMap(props[paramUserID])
		if def := strings.TrimSpace(asString(userProp[schemaKeyDefault])); def != "" {
			return def
		}
	}
	if data, err := os.ReadFile("config.yaml"); err == nil {
		var cfg struct {
			Sleeper struct {
				UserID string `yaml:"userId"`
			} `yaml:"sleeper"`
		}
		if yaml.Unmarshal(data, &cfg) == nil {
			uid := strings.TrimSpace(cfg.Sleeper.UserID)
			if uid != "" && !strings.HasPrefix(uid, "${") {
				return uid
			}
		}
	}
	return ""
}

// DiscoverContext connects to client and populates owner, dynasty league, superflex league, and leaguemate context.
func DiscoverContext(
	ctx context.Context,
	client *Client,
	explicitUserID, explicitLeagueID string,
) (DiscoveredContext, []ToolDef, string, error) {
	initRes, err := client.Initialize(ctx)
	if err != nil {
		return DiscoveredContext{}, nil, "", err
	}
	tools, _, _, err := client.ListTools(ctx)
	if err != nil {
		return DiscoveredContext{}, nil, initRes.ServerVersion, err
	}
	r := &contractRunner{
		client:           client,
		tools:            tools,
		opts:             ContractOptions{Budgets: DefaultBudgets()},
		explicitLeagueID: strings.TrimSpace(explicitLeagueID),
	}
	r.disc.UserID = DiscoverUserID(explicitUserID, tools)
	r.runCoreHealthChecks(ctx)
	r.discoverLeaguemateContext(ctx)
	for i := range r.metrics {
		if m := &r.metrics[i]; m.IsError {
			r.disc.failedCalls = append(r.disc.failedCalls, m.Tool+" failed: "+truncateStr(m.ErrorText, 200))
		}
	}
	return r.disc, tools, initRes.ServerVersion, nil
}

func (r *contractRunner) callAndRecord(ctx context.Context, tool, label string, args map[string]any) (*CallMetrics, error) {
	return r.callAndRecordOpt(ctx, tool, label, args, false)
}

func (r *contractRunner) callAndRecordExpectedErr(ctx context.Context, tool, label string, args map[string]any) (*CallMetrics, error) {
	return r.callAndRecordOpt(ctx, tool, label, args, true)
}

func (r *contractRunner) callAndRecordOpt(
	ctx context.Context,
	tool, label string,
	args map[string]any,
	expectedErr bool,
) (*CallMetrics, error) {
	m, err := r.client.CallTool(ctx, tool, args)
	if m != nil {
		isErr := m.IsError || err != nil
		errText := toolErrString(m, err)
		if !isErr {
			errText = ""
		}
		r.recordMetric(tool, label, m.LatencyMs, m.PayloadBytes, isErr, expectedErr, errText)
	} else if err != nil {
		r.recordMetric(tool, label, 0, 0, true, expectedErr, err.Error())
	}
	return m, err
}

func (r *contractRunner) probeTool(ctx context.Context, tool, label string, args map[string]any) {
	if _, err := r.callAndRecord(ctx, tool, label, args); err != nil {
		return
	}
}

// budgetStatus compares one call with the budgets. tools/list has no payload budget: its size grows with the number of
// tools, not with what one call returns.
func (r *contractRunner) budgetStatus(tool string, latencyMs int64, payloadBytes int) Status {
	if tool == methodToolsList {
		payloadBytes = 0
	}
	switch {
	case latencyMs > r.opts.Budgets.MaxLatencyMs || payloadBytes > r.opts.Budgets.MaxPayloadBytes:
		return StatusFail
	case latencyMs > r.opts.Budgets.WarnLatencyMs || payloadBytes > r.opts.Budgets.WarnPayloadBytes:
		return StatusWarn
	default:
		return StatusPass
	}
}

func (r *contractRunner) recordMetric(
	tool, label string,
	latencyMs int64,
	payloadBytes int,
	isErr, expectedErr bool,
	errText string,
) {
	status := r.budgetStatus(tool, latencyMs, payloadBytes)
	if isErr && !expectedErr {
		status = StatusFail
	}
	r.metrics = append(r.metrics, ToolMetricSummary{
		Tool:         tool,
		Label:        label,
		LatencyMs:    latencyMs,
		PayloadBytes: payloadBytes,
		IsError:      isErr,
		ExpectedErr:  expectedErr,
		ErrorText:    errText,
		BudgetStatus: status,
	})
}

func (r *contractRunner) runCoreHealthChecks(ctx context.Context) {
	r.checkNFLState(ctx)
	r.checkUserLeagues(ctx)
	r.checkSearchPlayers(ctx)
	r.checkSleeperScores(ctx)
}

func (r *contractRunner) checkNFLState(ctx context.Context) {
	m, err := r.callAndRecord(ctx, toolGetNFLState, "core_health", map[string]any{})
	if err != nil || m.IsError {
		r.checks = append(r.checks, failToolCheck(
			"health.get_nfl_state", categoryHealth, "Core health: get_nfl_state", toolGetNFLState, m, err))
		return
	}
	var state struct {
		Week       int    `json:"week"`
		Season     string `json:"season"`
		SeasonType string `json:"seasonType"`
	}
	if unmarshalErr := json.Unmarshal([]byte(m.Output), &state); unmarshalErr != nil || state.Season == "" {
		r.checks = append(r.checks, CheckResult{
			ID: "health.get_nfl_state", Category: categoryHealth, Name: "Core health: get_nfl_state",
			Status: StatusFail, Tool: toolGetNFLState, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "get_nfl_state returned invalid or empty season JSON",
		})
		return
	}
	r.disc.CurrentSeason = state.Season
	r.disc.CurrentSeasonType = state.SeasonType
	r.disc.CurrentWeek = state.Week
	r.checks = append(r.checks, CheckResult{
		ID: "health.get_nfl_state", Category: categoryHealth, Name: "Core health: get_nfl_state",
		Status: StatusPass, Tool: toolGetNFLState, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("NFL state OK: season=%s seasonType=%s week=%d", state.Season, state.SeasonType, state.Week),
	})
}

func (r *contractRunner) checkUserLeagues(ctx context.Context) {
	if r.disc.UserID == "" {
		if r.explicitLeagueID != "" {
			r.applyExplicitLeagueOverride(ctx, nil)
		}
		r.checks = append(r.checks, CheckResult{
			ID: checkIDUserLeagues, Category: categoryHealth, Name: checkNameUserLeagues,
			Status:  StatusSkip,
			Tool:    toolGetUserLeagues,
			Message: "Skipped: no Sleeper user_id found in flags, env, or evaluate_roster default",
		})
		return
	}
	m, err := r.callAndRecord(ctx, toolGetUserLeagues, "core_health", map[string]any{paramUserID: r.disc.UserID})
	if err != nil || m.IsError {
		if r.explicitLeagueID != "" {
			r.applyExplicitLeagueOverride(ctx, nil)
		}
		r.checks = append(r.checks, failToolCheck(
			checkIDUserLeagues, categoryHealth, checkNameUserLeagues, toolGetUserLeagues, m, err))
		return
	}
	var leagues []map[string]any
	if unmarshalErr := json.Unmarshal([]byte(m.Output), &leagues); unmarshalErr != nil {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDUserLeagues, Category: categoryHealth, Name: checkNameUserLeagues,
			Status: StatusFail, Tool: toolGetUserLeagues, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: fmt.Sprintf("invalid JSON array from get_user_leagues: %v", unmarshalErr),
		})
		return
	}
	r.selectActiveLeagues(ctx, leagues)
	if len(leagues) == 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDUserLeagues, Category: categoryHealth, Name: checkNameUserLeagues,
			Status: StatusWarn, Tool: toolGetUserLeagues, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "get_user_leagues returned 0 leagues for user_id=" + r.disc.UserID,
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID: checkIDUserLeagues, Category: categoryHealth, Name: checkNameUserLeagues,
		Status: StatusPass, Tool: toolGetUserLeagues, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("Fetched %d leagues for user %s (selected leagueId=%s, superflexId=%s)",
			len(leagues), r.disc.UserID, r.disc.LeagueID, r.disc.SuperflexLeagueID),
	})
}

type leagueCandidate struct {
	id        string
	name      string
	dynasty   bool
	superflex bool
}

// selectActiveLeagues picks a dynasty league (and Superflex dynasty league) where
// the configured user has a non-empty roster, avoiding eliminated guillotine leagues.
// When --league-id is provided, it overrides both LeagueID and SuperflexLeagueID.
func (r *contractRunner) selectActiveLeagues(ctx context.Context, leagues []map[string]any) {
	if r.explicitLeagueID != "" {
		r.applyExplicitLeagueOverride(ctx, leagues)
		return
	}

	candidates := parseLeagueCandidates(leagues)
	if len(candidates) == 0 {
		return
	}

	rosterNonEmpty := make(map[string]bool, len(candidates))
	hasPlayers := func(leagueID string) bool {
		if v, ok := rosterNonEmpty[leagueID]; ok {
			return v
		}
		nonEmpty := r.ownerHasRosterPlayers(ctx, leagueID)
		rosterNonEmpty[leagueID] = nonEmpty
		return nonEmpty
	}

	if best, ok := pickPreferredLeague(candidates, false, hasPlayers); ok {
		r.disc.LeagueID = best.id
		r.disc.LeagueName = best.name
	}
	if bestSF, ok := pickPreferredLeague(candidates, true, hasPlayers); ok {
		r.disc.SuperflexLeagueID = bestSF.id
		r.disc.SuperflexLeagueName = bestSF.name
	}
}

func pickPreferredLeague(
	candidates []leagueCandidate,
	requireSuperflex bool,
	hasPlayers func(string) bool,
) (leagueCandidate, bool) {
	for _, wantDynasty := range []bool{true, false} {
		for _, c := range candidates {
			if requireSuperflex && !c.superflex {
				continue
			}
			if c.dynasty == wantDynasty && hasPlayers(c.id) {
				return c, true
			}
		}
	}
	for _, c := range candidates {
		if !requireSuperflex || c.superflex {
			return c, true
		}
	}
	return leagueCandidate{}, false
}

func (r *contractRunner) applyExplicitLeagueOverride(ctx context.Context, leagues []map[string]any) {
	r.disc.LeagueID = r.explicitLeagueID
	r.disc.SuperflexLeagueID = r.explicitLeagueID
	for _, lg := range leagues {
		if mapStr(lg, paramLeagueID) == r.explicitLeagueID {
			name := mapStr(lg, "name")
			r.disc.LeagueName = name
			r.disc.SuperflexLeagueName = name
			return
		}
	}
	if m, err := r.callAndRecord(ctx, toolGetLeagueInfo, "discovery", map[string]any{
		paramLeagueID: r.explicitLeagueID,
	}); err == nil && !m.IsError {
		var lg map[string]any
		if json.Unmarshal([]byte(m.Output), &lg) == nil {
			name := mapStr(lg, "name")
			r.disc.LeagueName = name
			r.disc.SuperflexLeagueName = name
		}
	}
}

func parseLeagueCandidates(leagues []map[string]any) []leagueCandidate {
	out := make([]leagueCandidate, 0, len(leagues))
	for _, lg := range leagues {
		lid := mapStr(lg, paramLeagueID)
		if lid == "" {
			continue
		}
		out = append(out, leagueCandidate{
			id:        lid,
			name:      mapStr(lg, "name"),
			dynasty:   isDynastyLeague(lg),
			superflex: isSuperflexPositions(lg["roster_positions"]),
		})
	}
	return out
}

func isDynastyLeague(lg map[string]any) bool {
	settings := asMap(lg["settings"])
	if settings == nil {
		return false
	}
	leagueType, ok := asInt(settings[schemaKeyType])
	return ok && leagueType == sleeperTypeDynasty
}

func (r *contractRunner) ownerHasRosterPlayers(ctx context.Context, leagueID string) bool {
	m, err := r.callAndRecord(ctx, toolGetLeagueRosters, "discovery_rosters", map[string]any{
		paramLeagueID: leagueID,
	})
	if err != nil || m.IsError {
		return false
	}
	var rosters []map[string]any
	if json.Unmarshal([]byte(m.Output), &rosters) != nil {
		return false
	}
	for _, roster := range rosters {
		if !rosterBelongsToUser(roster, r.disc.UserID) {
			continue
		}
		players := asSlice(roster["players"])
		return len(players) > 0
	}
	return false
}

func rosterBelongsToUser(roster map[string]any, userID string) bool {
	if mapStr(roster, "owner_id") == userID {
		return true
	}
	for _, co := range asSlice(roster["co_owners"]) {
		if strings.TrimSpace(asString(co)) == userID {
			return true
		}
	}
	return false
}

func isSuperflexPositions(raw any) bool {
	arr := asSlice(raw)
	qbSlots := 0
	for _, item := range arr {
		pos := asString(item)
		if strings.EqualFold(pos, "QB") || strings.EqualFold(pos, "SUPER_FLEX") {
			qbSlots++
		}
	}
	return qbSlots >= 2
}

func (r *contractRunner) checkSearchPlayers(ctx context.Context) {
	m, err := r.callAndRecord(ctx, toolSearchPlayers, "core_health", map[string]any{
		paramQuery: "Josh Allen",
		paramLimit: 5,
	})
	if err != nil || m.IsError {
		r.checks = append(r.checks, failToolCheck(
			checkIDSearchPlayers, categoryHealth, checkNameSearchPlayers, toolSearchPlayers, m, err))
		return
	}
	var rows []map[string]any
	if unmarshalErr := json.Unmarshal([]byte(m.Output), &rows); unmarshalErr != nil || len(rows) == 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDSearchPlayers, Category: categoryHealth, Name: checkNameSearchPlayers,
			Status: StatusFail, Tool: toolSearchPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "search_players('Josh Allen') returned no player rows",
		})
		return
	}
	top := rows[0]
	pid := mapStr(top, paramPlayerID)
	name := mapStr(top, "full_name")
	pos := mapStr(top, "position")
	if pid == "" || !strings.EqualFold(name, "Josh Allen") || pos != "QB" {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDSearchPlayers, Category: categoryHealth, Name: checkNameSearchPlayers,
			Status: StatusFail, Tool: toolSearchPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: fmt.Sprintf("unexpected top match for 'Josh Allen': id=%q name=%q pos=%q", pid, name, pos),
		})
		return
	}
	r.disc.SamplePlayerID = pid
	r.disc.SamplePlayerName = name
	r.checks = append(r.checks, CheckResult{
		ID: checkIDSearchPlayers, Category: categoryHealth, Name: checkNameSearchPlayers,
		Status: StatusPass, Tool: toolSearchPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("Resolved %s (player_id=%s, pos=%s, team=%s)", name, pid, pos, mapStr(top, "team")),
	})
}

func (r *contractRunner) checkSleeperScores(ctx context.Context) {
	args := map[string]any{}
	if r.disc.CurrentWeek <= 0 {
		args["week"] = 1
		args[paramSeasonType] = seasonRegular
		if r.disc.CurrentSeason != "" {
			args["season"] = r.disc.CurrentSeason
		}
	}
	m, err := r.callAndRecord(ctx, toolSleeperScores, "core_health", args)
	if err != nil || m.IsError {
		r.checks = append(r.checks, failToolCheck(
			checkIDSleeperScores, categoryHealth, checkNameSleeperScores, toolSleeperScores, m, err))
		return
	}
	var games []map[string]any
	if unmarshalErr := json.Unmarshal([]byte(m.Output), &games); unmarshalErr != nil || len(games) == 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDSleeperScores, Category: categoryHealth, Name: checkNameSleeperScores,
			Status: StatusFail, Tool: toolSleeperScores, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "sleeper_scores returned 0 games",
		})
		return
	}
	for _, game := range games {
		if mapStr(game, "away_team") == "" || mapStr(game, "home_team") == "" {
			r.checks = append(r.checks, CheckResult{
				ID: checkIDSleeperScores, Category: categoryHealth, Name: checkNameSleeperScores,
				Status: StatusFail, Tool: toolSleeperScores, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
				Message: fmt.Sprintf("game %q lacks a team: away=%q home=%q",
					mapStr(game, "game_id"), mapStr(game, "away_team"), mapStr(game, "home_team")),
			})
			return
		}
	}
	first := games[0]
	r.checks = append(r.checks, CheckResult{
		ID: checkIDSleeperScores, Category: categoryHealth, Name: checkNameSleeperScores,
		Status: StatusPass, Tool: toolSleeperScores, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("Returned %d NFL games (sample: %s @ %s, status=%s)",
			len(games), mapStr(first, "away_team"), mapStr(first, "home_team"), mapStr(first, "status")),
	})
}

func (r *contractRunner) discoverLeaguemateContext(ctx context.Context) {
	if r.disc.UserID != "" {
		if m, err := r.callAndRecord(ctx, toolGetUserInfo, "discovery", map[string]any{
			"username_or_user_id": r.disc.UserID,
		}); err == nil && !m.IsError {
			var user map[string]any
			if json.Unmarshal([]byte(m.Output), &user) == nil {
				r.disc.Username = mapStr(user, "username")
			}
		}
	}
	if r.disc.LeagueID == "" {
		return
	}
	m, err := r.callAndRecord(ctx, toolGetLeagueUsers, "discovery", map[string]any{paramLeagueID: r.disc.LeagueID})
	if err != nil || m.IsError {
		return
	}
	var users []map[string]any
	if json.Unmarshal([]byte(m.Output), &users) != nil {
		return
	}
	for _, u := range users {
		uid := mapStr(u, paramUserID)
		uname := mapStr(u, "username")
		if uname == "" {
			uname = mapStr(u, "display_name")
		}
		if uid != "" && uid != r.disc.UserID && uname != "" {
			r.disc.LeaguemateUsername = uname
			break
		}
	}
}

func (r *contractRunner) runErrorErgonomicsCheck(ctx context.Context) {
	// Intentional negative input ("ktc" alias) — mark expectedErr so budget check doesn't double-flag an actionable error.
	m, err := r.callAndRecordExpectedErr(ctx, toolGetRankings, "error_ergonomics_ktc", map[string]any{
		"source":   "ktc",
		paramLimit: 5,
	})
	if err != nil {
		r.checks = append(r.checks, failToolCheck(
			checkIDRankingsKTC, categoryRegression, checkNameRankingsKTC, toolGetRankings, m, err))
		return
	}
	if !m.IsError {
		var rows []map[string]any
		if json.Unmarshal([]byte(m.Output), &rows) == nil && len(rows) > 0 {
			r.checks = append(r.checks, CheckResult{
				ID: checkIDRankingsKTC, Category: categoryRegression,
				Name: checkNameRankingsKTC, Status: StatusPass,
				Tool: toolGetRankings, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
				Message: fmt.Sprintf("Alias 'ktc' normalized cleanly and returned %d ranked players", len(rows)),
			})
			return
		}
	}
	validSources := []string{"FantasyCalc", "Dynasty Daddy", "KeepTradeCut", "FantasyPros ECR"}
	listedCount := 0
	for _, src := range validSources {
		if strings.Contains(m.ErrorText, src) {
			listedCount++
		}
	}
	if m.IsError && listedCount >= 3 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDRankingsKTC, Category: categoryRegression,
			Name: checkNameRankingsKTC, Status: StatusPass,
			Tool: toolGetRankings, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "Error response actionably lists valid ranking sources",
			Details: []string{m.ErrorText},
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID: checkIDRankingsKTC, Category: categoryRegression,
		Name: checkNameRankingsKTC, Status: StatusFail,
		Tool: toolGetRankings, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: "Calling get_rankings({'source':'ktc'}) neither normalizes alias nor lists valid sources in error",
		Details: []string{"raw error: " + m.ErrorText},
	})
}

func (r *contractRunner) runDraftPickTradeCheck(ctx context.Context) {
	m, err := r.callAndRecord(ctx, toolEvaluateTrade, "draft_pick_edge_case", map[string]any{
		"give":      []string{"Josh Allen"},
		"get":       []string{"Ja'Marr Chase", "2027 1st"},
		"superflex": true,
	})
	if err != nil || m.IsError {
		r.checks = append(r.checks, failToolCheck(
			checkIDDraftPickTrade, categoryRegression, checkNameDraftPickTrade, toolEvaluateTrade, m, err))
		return
	}

	var payload map[string]any
	if unmarshalErr := json.Unmarshal([]byte(m.Output), &payload); unmarshalErr != nil {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDDraftPickTrade, Category: categoryRegression,
			Name: checkNameDraftPickTrade, Status: StatusFail,
			Tool: toolEvaluateTrade, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: fmt.Sprintf("invalid JSON from evaluate_trade: %v", unmarshalErr),
		})
		return
	}

	pickFlaggedNotFound := hasUnfoundItem(payload["get"], "2027 1st")
	rec := strings.ToLower(mapStr(payload, "recommendation"))
	_, hasWarningField := payload["warnings"]
	if !hasWarningField {
		_, hasWarningField = payload["warning"]
	}

	misleadingVerdict := rec == "fair" || strings.Contains(rec, "overpaying") || strings.Contains(rec, "good deal")
	hasClearCaveat := strings.Contains(rec, "incomplete") || strings.Contains(rec, "no trade value") || hasWarningField

	details := make([]string, 0, 3)
	details = append(details,
		fmt.Sprintf("pick found=false: %v", pickFlaggedNotFound),
		fmt.Sprintf("recommendation: %q", mapStr(payload, "recommendation")),
		fmt.Sprintf("value_delta: %v (give_total=%v, get_total=%v)",
			payload["value_delta"], payload["give_total"], payload["get_total"]),
	)

	if !pickFlaggedNotFound || misleadingVerdict || !hasClearCaveat {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDDraftPickTrade, Category: categoryRegression,
			Name: checkNameDraftPickTrade, Status: StatusFail,
			Tool: toolEvaluateTrade, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "evaluate_trade with '2027 1st' failed to flag pick as unfound or emitted a misleading verdict",
			Details: details,
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID: checkIDDraftPickTrade, Category: categoryRegression,
		Name: checkNameDraftPickTrade, Status: StatusPass,
		Tool: toolEvaluateTrade, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("Draft pick flagged found=false and recommendation marked %q", mapStr(payload, "recommendation")),
		Details: details,
	})
}

func hasUnfoundItem(side any, targetName string) bool {
	for _, raw := range asSlice(side) {
		item := asMap(raw)
		if item == nil {
			continue
		}
		found, hasFound := item["found"].(bool)
		if hasFound && !found && strings.EqualFold(mapStr(item, "name"), targetName) {
			return true
		}
	}
	return false
}

func (r *contractRunner) runWeeklyStatsCheck(ctx context.Context) {
	// Before kickoff and between seasons the current week has no stats, and the server may say so in an error.
	mDefault, err := r.callAndRecordExpectedErr(ctx, toolSleeperWeeklyStats, "default_current_week", map[string]any{paramLimit: 15})
	hinted := err == nil && (hasPreKickoffHint(mDefault.Output) || hasPreKickoffHint(mDefault.ErrorText))
	if err != nil || (mDefault.IsError && !hinted) {
		r.checks = append(r.checks, failToolCheck(
			checkIDWeeklyStats, categoryRegression, checkNameWeeklyStats, toolSleeperWeeklyStats, mDefault, err))
		return
	}

	var issues []string
	teamRowsDefault, zeroPtsDefault, defaultCount := inspectWeeklyStatRows(mDefault.Output)
	if len(teamRowsDefault) > 0 {
		issues = append(issues, "default sleeper_weekly_stats returned TEAM_* / non-player rows in top 15: "+
			strings.Join(teamRowsDefault, ", "))
	}
	if (defaultCount == 0 || zeroPtsDefault) && !hinted {
		issues = append(issues, fmt.Sprintf(
			"default sleeper_weekly_stats returned %d rows (allZeroPts=%v) without falling back to week-1 or returning a pre-kickoff hint",
			defaultCount, zeroPtsDefault))
	}

	if extra := r.probeCompletedWeekStats(ctx, len(teamRowsDefault) > 0); extra != "" {
		issues = append(issues, extra)
	}
	if extra := r.probeUnplayedWeekStats(ctx); extra != "" {
		issues = append(issues, extra)
	}

	if len(issues) > 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDWeeklyStats, Category: categoryRegression,
			Name: checkNameWeeklyStats, Status: StatusFail,
			Tool: toolSleeperWeeklyStats, LatencyMs: mDefault.LatencyMs, PayloadBytes: mDefault.PayloadBytes,
			Message: fmt.Sprintf("%d issue(s) in sleeper_weekly_stats default/pre-kickoff behavior", len(issues)),
			Details: issues,
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID: checkIDWeeklyStats, Category: categoryRegression,
		Name: checkNameWeeklyStats, Status: StatusPass,
		Tool: toolSleeperWeeklyStats, LatencyMs: mDefault.LatencyMs, PayloadBytes: mDefault.PayloadBytes,
		Message: "sleeper_weekly_stats excludes TEAM_* aggregates by default and handles pre-kickoff weeks cleanly",
	})
}

// latestCompletedWeek1Season returns the current season once its week 1 is over, and the previous one until then.
func (r *contractRunner) latestCompletedWeek1Season() string {
	season := r.currentSeasonOrFallback()
	week1Over := r.disc.CurrentSeasonType == seasonPost ||
		(r.disc.CurrentSeasonType == seasonRegular && r.disc.CurrentWeek > 1)
	if year, err := strconv.Atoi(season); err == nil && !week1Over {
		return strconv.Itoa(year - 1)
	}
	return season
}

func (r *contractRunner) probeCompletedWeekStats(ctx context.Context, alreadyFlaggedTeams bool) string {
	season := r.latestCompletedWeek1Season()
	mWk1, err := r.callAndRecord(ctx, toolSleeperWeeklyStats, "completed_week1", map[string]any{
		"season":        season,
		paramSeasonType: seasonRegular,
		"week":          1,
		paramLimit:      15,
	})
	if err != nil || mWk1.IsError {
		return "week 1 sleeper_weekly_stats probe failed: " + toolErrString(mWk1, err)
	}
	teamRowsWk1, allZeroWk1, countWk1 := inspectWeeklyStatRows(mWk1.Output)
	if countWk1 == 0 || allZeroWk1 {
		return fmt.Sprintf("week 1 sleeper_weekly_stats returned %d rows (allZeroPts=%v)", countWk1, allZeroWk1)
	}
	if len(teamRowsWk1) > 0 && !alreadyFlaggedTeams {
		return "week 1 sleeper_weekly_stats put TEAM_* rows ahead of fantasy players: " + strings.Join(teamRowsWk1, ", ")
	}
	return ""
}

func (r *contractRunner) probeUnplayedWeekStats(ctx context.Context) string {
	season := r.currentSeasonOrFallback()
	unplayedWeek := 18
	unplayedSeasonType := seasonRegular
	if r.disc.CurrentSeasonType == seasonPost || (r.disc.CurrentSeasonType == seasonRegular && r.disc.CurrentWeek >= 18) {
		unplayedSeasonType = seasonPost
		unplayedWeek = finalPostseasonWeek
	}
	if r.disc.CurrentSeasonType == seasonPost && r.disc.CurrentWeek >= finalPostseasonWeek {
		return "" // no week of this season is certain to be unplayed
	}
	// If the server chooses to reject an unplayed week with an actionable pre-kickoff hint error,
	// allow expectedErr on the metric and inspect the error message explicitly below.
	mFuture, err := r.callAndRecordExpectedErr(ctx, toolSleeperWeeklyStats, "pre_kickoff_probe", map[string]any{
		"season":        season,
		paramSeasonType: unplayedSeasonType,
		"week":          unplayedWeek,
		paramLimit:      10,
	})
	if err != nil {
		return "pre-kickoff probe failed: " + err.Error()
	}
	if mFuture.IsError {
		if hasPreKickoffHint(mFuture.ErrorText) {
			return ""
		}
		return fmt.Sprintf("pre-kickoff probe (%s week %d) failed without actionable hint: %s",
			unplayedSeasonType, unplayedWeek, mFuture.ErrorText)
	}
	_, allZeroFuture, futureCount := inspectWeeklyStatRows(mFuture.Output)
	if (futureCount == 0 || allZeroFuture) && !hasPreKickoffHint(mFuture.Output) {
		return fmt.Sprintf("pre-kickoff probe (%s week %d) returned %d raw rows (allZeroPts=%v) with no hint or week-1 fallback",
			unplayedSeasonType, unplayedWeek, futureCount, allZeroFuture)
	}
	return ""
}

func hasPreKickoffHint(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "hint") ||
		strings.Contains(lower, "not started") ||
		strings.Contains(lower, "has not been played") ||
		strings.Contains(lower, "kickoff") ||
		strings.Contains(lower, "previous week") ||
		strings.Contains(lower, "no current week")
}

func (r *contractRunner) currentSeasonOrFallback() string {
	if r.disc.CurrentSeason != "" {
		return r.disc.CurrentSeason
	}
	return "2026"
}

func inspectWeeklyStatRows(rawJSON string) ([]string, bool, int) {
	var rows []map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &rows); err != nil {
		var obj map[string]any
		if json.Unmarshal([]byte(rawJSON), &obj) == nil {
			if inner := asSlice(obj["players"]); len(inner) > 0 {
				rows = toMapSlice(inner)
			} else if innerRows := asSlice(obj["rows"]); len(innerRows) > 0 {
				rows = toMapSlice(innerRows)
			}
		}
	}
	if len(rows) == 0 {
		return nil, true, 0
	}
	var teamRows []string
	nonZeroPts := false
	for idx, row := range rows {
		pid := mapStr(row, paramPlayerID)
		if strings.HasPrefix(pid, "TEAM_") {
			teamRows = append(teamRows, fmt.Sprintf("#%d:%s", idx+1, pid))
		}
		if stats := asMap(row["stats"]); stats != nil {
			if pts, ok := stats["pts_ppr"].(float64); ok && pts > 0 {
				nonZeroPts = true
			}
		}
	}
	return teamRows, !nonZeroPts, len(rows)
}

func toMapSlice(items []any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if m := asMap(it); m != nil {
			out = append(out, m)
		}
	}
	return out
}

// parseListOutput reads a list tool's output: a bare array, or the envelope with
// items that the paginated list tools (get_free_agents, get_rankings,
// get_trending_players) return.
func parseListOutput(raw string, dst *[]map[string]any) error {
	if err := json.Unmarshal([]byte(raw), dst); err == nil {
		return nil
	}
	var envelope struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return fmt.Errorf("decode list output: %w", err)
	}
	*dst = envelope.Items
	return nil
}

func (r *contractRunner) runTrendingEnrichmentCheck(ctx context.Context) {
	m, err := r.callAndRecord(ctx, toolGetTrendingPlayers, "enrichment", map[string]any{
		"trend_type": "add",
		paramLimit:   10,
	})
	if err != nil || m.IsError {
		r.checks = append(r.checks, failToolCheck(
			checkIDTrendingEnriched, categoryRegression, checkNameTrendingEnrich, toolGetTrendingPlayers, m, err))
		return
	}
	var rows []map[string]any
	if unmarshalErr := parseListOutput(m.Output, &rows); unmarshalErr != nil || len(rows) == 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDTrendingEnriched, Category: categoryRegression,
			Name: checkNameTrendingEnrich, Status: StatusFail,
			Tool: toolGetTrendingPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: "get_trending_players returned empty or invalid JSON",
		})
		return
	}

	enriched, rawSamples := countEnrichedTrendingRows(rows)
	if enriched == 0 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDTrendingEnriched, Category: categoryRegression,
			Name: checkNameTrendingEnrich, Status: StatusFail,
			Tool: toolGetTrendingPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: fmt.Sprintf("0 of %d trending items include player name/position/team (raw IDs only)", len(rows)),
			Details: rawSamples,
		})
		return
	}
	if enriched < len(rows)/2 {
		r.checks = append(r.checks, CheckResult{
			ID: checkIDTrendingEnriched, Category: categoryRegression,
			Name: checkNameTrendingEnrich, Status: StatusWarn,
			Tool: toolGetTrendingPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
			Message: fmt.Sprintf("Only %d of %d trending items include player metadata", enriched, len(rows)),
			Details: rawSamples,
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID: checkIDTrendingEnriched, Category: categoryRegression,
		Name: checkNameTrendingEnrich, Status: StatusPass,
		Tool: toolGetTrendingPlayers, LatencyMs: m.LatencyMs, PayloadBytes: m.PayloadBytes,
		Message: fmt.Sprintf("%d of %d trending items enriched with player name and position", enriched, len(rows)),
	})
}

func countEnrichedTrendingRows(rows []map[string]any) (int, []string) {
	enriched := 0
	var rawSamples []string
	for _, row := range rows {
		name := mapStr(row, "full_name")
		if name == "" {
			name = mapStr(row, "name")
		}
		pos := mapStr(row, "position")
		team := mapStr(row, "team")
		if name != "" && pos != "" {
			enriched++
		} else if len(rawSamples) < 3 {
			rawSamples = append(rawSamples, fmt.Sprintf("{player_id:%q, count:%v, name:%q, pos:%q, team:%q}",
				mapStr(row, paramPlayerID), row["count"], name, pos, team))
		}
	}
	return enriched, rawSamples
}

func (r *contractRunner) runFreshnessChecks(ctx context.Context) {
	now := r.opts.ReferenceNow
	var staleIssues []string
	var details []string

	r.checkTimestampToolFreshness(ctx, toolSearchFacts, map[string]any{
		paramQuery: "quarterback injury status starter update",
		paramLimit: 5,
	}, "occurred_at", "fact_text", now, &staleIssues, &details)

	r.checkTimestampToolFreshness(ctx, toolSearchNews, map[string]any{
		paramQuery: "fantasy football injury waiver wire",
		paramLimit: 5,
	}, "published_at", "title", now, &staleIssues, &details)

	r.checkStoryClustersFreshness(ctx, now, &staleIssues, &details)
	r.checkStudyMaterialFreshness(ctx, now, &staleIssues, &details)

	if len(staleIssues) > 0 {
		r.checks = append(r.checks, CheckResult{
			ID:       checkIDContentFreshness,
			Category: categoryRegression,
			Name:     checkNameContentFresh,
			Status:   StatusFail,
			Message:  fmt.Sprintf("%d freshness issue(s) across news/facts/story tools", len(staleIssues)),
			Details:  append(staleIssues, details...),
		})
		return
	}
	r.checks = append(r.checks, CheckResult{
		ID:       checkIDContentFreshness,
		Category: categoryRegression,
		Name:     checkNameContentFresh,
		Status:   StatusPass,
		Message:  fmt.Sprintf("All 4 news/facts/story tools returned recent items (<=%dd)", freshnessMaxAgeDays),
		Details:  details,
	})
}

func (r *contractRunner) checkTimestampToolFreshness(
	ctx context.Context,
	tool string,
	args map[string]any,
	tsKey, labelKey string,
	now time.Time,
	staleIssues, details *[]string,
) {
	m, err := r.callAndRecord(ctx, tool, "freshness", args)
	if err != nil || m.IsError {
		*staleIssues = append(*staleIssues, fmt.Sprintf("%s failed: %s", tool, toolErrString(m, err)))
		return
	}
	ageDays, topText, count := inspectTopTimestampAgeDays(m.Output, tsKey, labelKey, now)
	*details = append(*details, fmt.Sprintf("%s: count=%d rank1_age=%.1fd (%q)",
		tool, count, ageDays, truncateStr(topText, 70)))
	if count == 0 || ageDays > freshnessMaxAgeDays {
		*staleIssues = append(*staleIssues, fmt.Sprintf(
			"%s rank #1 is %.1f days old (>%dd threshold) or empty (count=%d)",
			tool, ageDays, freshnessMaxAgeDays, count))
	}
}

func (r *contractRunner) checkStoryClustersFreshness(ctx context.Context, now time.Time, staleIssues, details *[]string) {
	m, err := r.callAndRecord(ctx, toolGetStories, "freshness", map[string]any{
		paramHours: 72,
		paramLimit: 5,
	})
	if err != nil || m.IsError {
		*staleIssues = append(*staleIssues, "get_stories failed: "+toolErrString(m, err))
		return
	}
	var rows []map[string]any
	if json.Unmarshal([]byte(m.Output), &rows) != nil || len(rows) == 0 {
		*staleIssues = append(*staleIssues, "get_stories(hours=72) returned 0 story clusters or invalid JSON")
		return
	}
	firstAge := itemAgeDays(rows[0], "first_seen_at", now)
	lastAge := itemAgeDays(rows[0], "last_seen_at", now)
	topTitle := mapStr(rows[0], "title")
	*details = append(*details, fmt.Sprintf("get_stories: count=%d rank1_first_seen=%.1fd last_seen=%.1fd (%q)",
		len(rows), firstAge, lastAge, truncateStr(topTitle, 70)))
	if issue := findStaleStoryCluster(toolGetStories, rows, now); issue != "" {
		*staleIssues = append(*staleIssues, issue)
	}
}

func (r *contractRunner) checkStudyMaterialFreshness(ctx context.Context, now time.Time, staleIssues, details *[]string) {
	m, err := r.callAndRecord(ctx, toolGetStudyMaterial, "freshness", map[string]any{paramHours: 72})
	if err != nil || m.IsError {
		*staleIssues = append(*staleIssues, "get_study_material failed: "+toolErrString(m, err))
		return
	}
	var sm map[string]any
	if json.Unmarshal([]byte(m.Output), &sm) != nil {
		*staleIssues = append(*staleIssues, "get_study_material returned invalid JSON")
		return
	}
	stories := toMapSlice(asSlice(sm["stories"]))
	news := toMapSlice(asSlice(sm["recent_news"]))
	*details = append(*details, fmt.Sprintf("get_study_material(72h): stories=%d recent_news=%d bytes=%d",
		len(stories), len(news), m.PayloadBytes))

	if len(stories) == 0 && len(news) == 0 {
		*staleIssues = append(*staleIssues, "get_study_material(hours=72) returned 0 stories and 0 recent_news")
		return
	}
	if issue := findStaleStoryCluster(toolGetStudyMaterial, stories, now); issue != "" {
		*staleIssues = append(*staleIssues, issue)
	}
	if len(news) == 0 {
		*staleIssues = append(*staleIssues, "get_study_material(hours=72) returned 0 recent_news items")
		return
	}
	if issue := findStaleNewsItem(toolGetStudyMaterial+".recent_news", news, now); issue != "" {
		*staleIssues = append(*staleIssues, issue)
	}
}

func findStaleStoryCluster(source string, clusters []map[string]any, now time.Time) string {
	for idx, c := range clusters {
		firstAge := itemAgeDays(c, "first_seen_at", now)
		lastAge := itemAgeDays(c, "last_seen_at", now)
		if firstAge > freshnessMaxAgeDays || lastAge > freshnessMaxAgeDays {
			return fmt.Sprintf("%s story #%d cluster is stale (first_seen=%.1fd, last_seen=%.1fd, title=%q)",
				source, idx+1, firstAge, lastAge, truncateStr(mapStr(c, "title"), 60))
		}
	}
	return ""
}

func findStaleNewsItem(source string, items []map[string]any, now time.Time) string {
	for idx, item := range items {
		age := itemAgeDays(item, "published_at", now)
		if age > freshnessMaxAgeDays {
			return fmt.Sprintf("%s item #%d is %.1f days old (>%dd threshold, title=%q)",
				source, idx+1, age, freshnessMaxAgeDays, truncateStr(mapStr(item, "title"), 60))
		}
	}
	return ""
}

func itemAgeDays(item map[string]any, tsKey string, now time.Time) float64 {
	tsStr := mapStr(item, tsKey)
	if tsStr == "" {
		return 9999
	}
	parsed, err := time.Parse(time.RFC3339, tsStr)
	if err != nil {
		return 9999
	}
	return max(now.Sub(parsed).Hours()/24.0, 0)
}

func inspectTopTimestampAgeDays(rawJSON, tsKey, labelKey string, now time.Time) (float64, string, int) {
	var rows []map[string]any
	if json.Unmarshal([]byte(rawJSON), &rows) != nil || len(rows) == 0 {
		return 0, "", 0
	}
	top := rows[0]
	return itemAgeDays(top, tsKey, now), mapStr(top, labelKey), len(rows)
}

func (r *contractRunner) runPayloadBudgetProbes(ctx context.Context) {
	pid := r.disc.SamplePlayerID
	if pid == "" {
		pid = "4984"
	}
	r.probeTool(ctx, toolLeaguemateOverlap, "budget_probe", map[string]any{
		paramPlayerID:   pid,
		"include_owner": true,
	})
	r.probeTool(ctx, toolPlayerTradeValue, "budget_probe", map[string]any{
		paramPlayerID: pid,
		paramLimit:    12,
	})
	r.probeTool(ctx, toolGetStudyMaterial, "budget_probe_168h", map[string]any{
		paramHours: 168,
	})
	r.probeTool(ctx, toolGetRecentNews, "budget_probe", map[string]any{
		paramLimit: 10,
	})
	r.probeTool(ctx, toolGetRankings, "budget_probe", map[string]any{
		"superflex": true,
		paramLimit:  15,
	})
	if r.disc.LeagueID != "" {
		r.probeTool(ctx, toolGetLeagueRosters, "budget_probe", map[string]any{
			paramLeagueID: r.disc.LeagueID,
		})
		r.probeTool(ctx, toolGetFreeAgents, "budget_probe", map[string]any{
			paramLeagueID: r.disc.LeagueID,
			paramLimit:    15,
		})
		if r.disc.UserID != "" {
			r.probeTool(ctx, toolEvaluateRoster, "budget_probe", map[string]any{
				paramLeagueID: r.disc.LeagueID,
				paramUserID:   r.disc.UserID,
			})
		}
	}
	if r.disc.LeaguemateUsername != "" {
		r.probeTool(ctx, toolManagerProfile, "budget_probe", map[string]any{
			"username": r.disc.LeaguemateUsername,
		})
	}
}

func (r *contractRunner) evaluateBudgetsCheck() CheckResult {
	var probeErrs []string
	var fails []string
	var warns []string
	var maxLat int64
	var maxBytes int
	var slowestTool, largestTool string

	for i := range r.metrics {
		m := &r.metrics[i]
		if m.IsError && !m.ExpectedErr {
			probeErrs = append(probeErrs, fmt.Sprintf("%s (%s): probe error: %s",
				m.Tool, m.Label, truncateStr(m.ErrorText, 100)))
			continue
		}
		if m.LatencyMs > maxLat {
			maxLat = m.LatencyMs
			slowestTool = m.Tool
		}
		if m.Tool != methodToolsList && m.PayloadBytes > maxBytes {
			maxBytes = m.PayloadBytes
			largestTool = m.Tool
		}
		entry := fmt.Sprintf("%s (%s): %dms, %d bytes (%.1f KB)",
			m.Tool, m.Label, m.LatencyMs, m.PayloadBytes, float64(m.PayloadBytes)/1024.0)
		switch r.budgetStatus(m.Tool, m.LatencyMs, m.PayloadBytes) { //nolint:exhaustive // it returns only these and pass
		case StatusFail:
			fails = append(fails, entry)
		case StatusWarn:
			warns = append(warns, entry)
		}
	}

	slices.Sort(probeErrs)
	slices.Sort(fails)
	slices.Sort(warns)
	details := make([]string, 0, len(probeErrs)+len(fails)+len(warns)+1)
	details = append(details, fmt.Sprintf("peak latency=%dms (%s), peak payload=%d bytes (%s)",
		maxLat, slowestTool, maxBytes, largestTool))
	details = append(details, probeErrs...)
	details = append(details, fails...)
	details = append(details, warns...)

	checkName := fmt.Sprintf("Latency (<=%dms) & payload (<=%dKB) budgets",
		r.opts.Budgets.MaxLatencyMs, r.opts.Budgets.MaxPayloadBytes/1024)

	if len(fails) > 0 || len(probeErrs) > 0 {
		return CheckResult{
			ID:       checkIDLatencyAndPayload,
			Category: categoryBudget,
			Name:     checkName,
			Status:   StatusFail,
			Message: fmt.Sprintf("%d budget violation(s), %d failed probe(s), %d warning(s)",
				len(fails), len(probeErrs), len(warns)),
			Details: details,
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			ID:       checkIDLatencyAndPayload,
			Category: categoryBudget,
			Name:     checkName,
			Status:   StatusWarn,
			Message:  fmt.Sprintf("%d tool call(s) exceeded warning budget (all within hard cap)", len(warns)),
			Details:  details,
		}
	}
	return CheckResult{
		ID:       checkIDLatencyAndPayload,
		Category: categoryBudget,
		Name:     checkName,
		Status:   StatusPass,
		Message:  fmt.Sprintf("All %d probed calls succeeded within latency and payload budgets", len(r.metrics)),
		Details:  details,
	}
}

func failToolCheck(id, category, name, tool string, m *CallMetrics, err error) CheckResult {
	var lat int64
	var size int
	if m != nil {
		lat = m.LatencyMs
		size = m.PayloadBytes
	}
	return CheckResult{
		ID:           id,
		Category:     category,
		Name:         name,
		Status:       StatusFail,
		Tool:         tool,
		LatencyMs:    lat,
		PayloadBytes: size,
		Message:      fmt.Sprintf("%s failed: %s", tool, toolErrString(m, err)),
	}
}

func toolErrString(m *CallMetrics, err error) string {
	if err != nil {
		return err.Error()
	}
	if m != nil && m.ErrorText != "" {
		return m.ErrorText
	}
	return "unknown error"
}

// truncateStr caps s to at most maxRunes Unicode code points without splitting multi-byte UTF-8 runes.
func truncateStr(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}
