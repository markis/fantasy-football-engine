package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"ff-engine/internal/db"
	"ff-engine/internal/models"
	"ff-engine/internal/telemetry"
)

var (
	errFantasyCalcHTTP = errors.New("FantasyCalc HTTP error")
	errFPInjuriesHTTP  = errors.New("FP injuries HTTP error")
	errFPRankingsHTTP  = errors.New("FP rankings HTTP error")
	errRankingsHTTP    = errors.New("rankings HTTP error")
)

// FantasyCalcSyncer syncs FantasyCalc dynasty values per league format.
type FantasyCalcSyncer struct {
	pool   *db.Pool
	client *http.Client
}

// NewFantasyCalcSyncer creates a new FantasyCalc syncer.
func NewFantasyCalcSyncer(pool *db.Pool) *FantasyCalcSyncer {
	return &FantasyCalcSyncer{pool: pool, client: telemetry.NewHTTPClient(120 * time.Second)}
}

// fcBase is a var (not a const) so tests can point it at a stub server.
var fcBase = "https://api.fantasycalc.com/values/current"

// FantasyCalcResult is the result of syncing one format combo.
type FantasyCalcResult struct {
	Market       int    `json:"market"`
	Label        string `json:"label"`
	Fetched      int    `json:"fetched"`
	Matched      int    `json:"matched"`
	Skipped      int    `json:"skipped"`
	RemovedStale int    `json:"removedStale"`
}

// SyncAll syncs all format combos.
func (s *FantasyCalcSyncer) SyncAll(ctx context.Context) ([]FantasyCalcResult, error) {
	// Build sleeper_id -> player.id once — every combo below matches against
	// the same player table, so there's no need to re-scan it per combo.
	sid2pid, err := s.playerIDsBySleeperID(ctx)
	if err != nil {
		return nil, err
	}

	var results []FantasyCalcResult
	for _, combo := range models.FormatCombos {
		r, err := s.syncCombo(ctx, combo, sid2pid)
		if err != nil {
			slog.Warn("FantasyCalc sync combo", "market", combo.Market, "err", err)
			continue
		}
		results = append(results, *r)
	}
	return results, nil
}

func (s *FantasyCalcSyncer) playerIDsBySleeperID(ctx context.Context) (map[string]uuid.UUID, error) {
	return sid2pidMap(ctx, s.pool)
}

func (s *FantasyCalcSyncer) syncCombo(
	ctx context.Context, combo models.FormatCombo, sid2pid map[string]uuid.UUID,
) (*FantasyCalcResult, error) {
	source := fantasyCalcSource
	result := &FantasyCalcResult{Market: combo.Market, Label: combo.Label}

	data, err := s.fetchFantasyCalcData(ctx, combo)
	if err != nil {
		return nil, err
	}
	result.Fetched = len(data)

	cols := []string{
		colPosition, colTeam, "overall_rank", "position_rank",
		"trade_value", "last_month_value", "redraft_value", "percent_owned",
	}

	var freshIDs []uuid.UUID
	for _, rec := range data {
		pid, matched := s.processFantasyCalcRecord(ctx, rec, combo, sid2pid, source, cols, result)
		if matched {
			freshIDs = append(freshIDs, pid)
		}
	}

	if removed, err := deleteStaleRankings(ctx, s.pool, source, combo.Market, freshIDs); err == nil {
		result.RemovedStale = removed
	}

	slog.Info("FantasyCalc sync complete", "market", combo.Market, "matched", result.Matched)
	return result, nil
}

// fetchFantasyCalcData fetches and decodes the raw FantasyCalc values payload
// for a single format combo.
func (s *FantasyCalcSyncer) fetchFantasyCalcData(ctx context.Context, combo models.FormatCombo) ([]map[string]any, error) {
	q := url.Values{}
	q.Set("isDynasty", "true")
	q.Set("numQbs", strconv.Itoa(combo.NumQbs))
	q.Set("numTeams", strconv.Itoa(combo.Teams))
	q.Set("ppr", strconv.FormatFloat(combo.PPR, 'f', -1, 64))
	q.Set("tep", combo.TEP)
	q.Set("includeAdp", "false")
	q.Set("includeRosterPercent", "true")
	fullURL := fcBase + "?" + q.Encode()
	slog.Info("fetching FantasyCalc", "market", combo.Market, "label", combo.Label)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build FantasyCalc request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch FantasyCalc: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (%d)", errFantasyCalcHTTP, resp.StatusCode)
	}

	var data []map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSyncResponseBytes)).Decode(&data); err != nil {
		return nil, fmt.Errorf("decode FantasyCalc: %w", err)
	}
	return data, nil
}

// processFantasyCalcRecord matches and upserts a single FantasyCalc record,
// returning the matched player id and whether it should count as fresh.
func (s *FantasyCalcSyncer) processFantasyCalcRecord(
	ctx context.Context, rec map[string]any, combo models.FormatCombo,
	sid2pid map[string]uuid.UUID, source string, cols []string, result *FantasyCalcResult,
) (uuid.UUID, bool) {
	p, ok := rec["player"].(map[string]any)
	sid := ""
	if ok && p != nil {
		sid = formatID(p["sleeperId"])
	}
	if sid == "" {
		result.Skipped++
		return uuid.UUID{}, false
	}
	pid, ok := sid2pid[sid]
	if !ok {
		result.Skipped++
		return uuid.UUID{}, false
	}

	value := toInt(rec["value"])
	trend30 := toInt(rec["trend30Day"])
	var lastMonth *int
	if value != nil {
		lm := *value
		if trend30 != nil {
			lm -= *trend30
		}
		lastMonth = &lm
	}

	params := []any{
		pid, source, combo.Market,
		getStrFromMap(p, "position"), getStrFromMap(p, "maybeTeam"),
		toInt(rec["overallRank"]), toInt(rec["positionRank"]),
		value, lastMonth, toInt(rec["redraftValue"]), rosterPercent(rec),
	}

	up := buildUpsertParts(cols, 4)

	sql := fmt.Sprintf(`
		INSERT INTO player_ranking (player_id, source, market, %s, snapshot_date)
		VALUES ($1, $2, $3, %s, CURRENT_DATE)
		ON CONFLICT (player_id, source, market) DO UPDATE SET
			%s, snapshot_date = CURRENT_DATE, updated_at = now()
	`, up.colNames, up.placeholders, up.updates)

	if _, err := s.pool.Exec(ctx, sql, params...); err != nil {
		slog.Warn("FC ranking upsert", "player", pid, "err", err)
	} else {
		result.Matched++
	}

	// History snapshot
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO player_ranking_history (player_id, source, market, snapshot_date, trade_value, overall_rank, position_rank, redraft_value)
		VALUES ($1, $2, $3, CURRENT_DATE, $4, $5, $6, $7)
		ON CONFLICT (player_id, source, market, snapshot_date) DO UPDATE SET
			trade_value = EXCLUDED.trade_value, overall_rank = EXCLUDED.overall_rank,
			position_rank = EXCLUDED.position_rank, redraft_value = EXCLUDED.redraft_value, created_at = now()
	`, pid, source, combo.Market, value, toInt(rec["overallRank"]), toInt(rec["positionRank"]), toInt(rec["redraftValue"])); err != nil {
		slog.Warn("insert ranking history", "err", err)
	}

	return pid, true
}

// rosterPercent formats FantasyCalc's maybeRosterPercent for the percent_owned
// TEXT column, or returns nil when it is absent. FantasyCalc sends it as a 0-1
// fraction on the record itself, next to "player" rather than inside it.
func rosterPercent(rec map[string]any) *string {
	fraction, ok := rec["maybeRosterPercent"].(float64)
	if !ok {
		return nil
	}
	pct := fmt.Sprintf("%.2f", fraction*100)
	return &pct
}
