package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/db"
	"ff-engine/internal/telemetry"
)

const (
	defaultRankingsSource = "Dynasty Daddy"
	defaultRankingsMarket = 14
)

type rankingColType int

const (
	colTypeInt rankingColType = iota
	colTypeText
	colTypeValue // an integer, see positive
)

type rankingCol struct {
	name string
	typ  rankingColType
}

// rankingDataCols lists every Dynasty Daddy column synced into player_ranking
// alongside its Postgres column type so raw JSON values are coerced to
// explicit Go types (*int / *string) before pgx binds them.
var rankingDataCols = []rankingCol{
	{"name_id", colTypeText},
	{colPosition, colTypeText},
	{colTeam, colTypeText},
	{"overall_rank", colTypeInt},
	{"position_rank", colTypeInt},
	{"sf_overall_rank", colTypeInt},
	{"sf_position_rank", colTypeInt},
	{"trade_value", colTypeValue},
	{"sf_trade_value", colTypeValue},
	{"all_time_high", colTypeInt},
	{"all_time_low", colTypeInt},
	{"all_time_high_sf", colTypeInt},
	{"all_time_low_sf", colTypeInt},
	{"all_time_best_rank", colTypeInt},
	{"all_time_worst_rank", colTypeInt},
	{"all_time_best_rank_sf", colTypeInt},
	{"all_time_worst_rank_sf", colTypeInt},
	{"three_month_high", colTypeInt},
	{"three_month_low", colTypeInt},
	{"three_month_high_sf", colTypeInt},
	{"three_month_low_sf", colTypeInt},
	{"three_month_best_rank", colTypeInt},
	{"three_month_worst_rank", colTypeInt},
	{"three_month_best_rank_sf", colTypeInt},
	{"three_month_worst_rank_sf", colTypeInt},
	{"last_month_value", colTypeInt},
	{"last_month_value_sf", colTypeInt},
	{"last_month_rank", colTypeInt},
	{"last_month_rank_sf", colTypeInt},
	{"avg_adp", colTypeText},
	{"fantasypro_adp", colTypeInt},
	{"bb10_adp", colTypeInt},
	{"rtsports_adp", colTypeInt},
	{"underdog_adp", colTypeInt},
	{"drafters_adp", colTypeInt},
	{"dynasty_daddy_adp", colTypeInt},
	{"avg_ros", colTypeText},
	{"espn_ros", colTypeInt},
	{"fantasyguys_ros", colTypeInt},
	{"fantasypros_ros", colTypeInt},
	{"fanduel_ros", colTypeInt},
	{"percent_owned", colTypeText},
	{"percent_started", colTypeText},
}

var ddRankingUpsertSQL = buildDDRankingUpsertSQL()

func buildDDRankingUpsertSQL() string {
	colNames := make([]string, len(rankingDataCols))
	for i, c := range rankingDataCols {
		colNames[i] = c.name
	}
	up := buildUpsertParts(colNames, 4)
	return fmt.Sprintf(`
		INSERT INTO player_ranking (player_id, source, market, %s, data_date, snapshot_date)
		VALUES ($1, $2, $3, %s, $%d, CURRENT_DATE)
		ON CONFLICT (player_id, source, market) DO UPDATE SET
			%s, data_date = EXCLUDED.data_date, snapshot_date = CURRENT_DATE, updated_at = now()
	`, up.colNames, up.placeholders, len(rankingDataCols)+4, up.updates)
}

// RankingsSyncer syncs dynasty rankings from Dynasty Daddy.
type RankingsSyncer struct {
	pool   *db.Pool
	client *http.Client
}

// NewRankingsSyncer creates a new rankings syncer.
func NewRankingsSyncer(pool *db.Pool) *RankingsSyncer {
	return &RankingsSyncer{pool: pool, client: telemetry.NewHTTPClient(120 * time.Second)}
}

// ddURL is a var (not a const) so tests can point it at a stub server.
var ddURL = "https://dynasty-daddy.com/api/v1/player/all/today"

// RankingsSyncResult is the result of a rankings sync.
type RankingsSyncResult struct {
	Fetched        int    `json:"fetched"`
	Matched        int    `json:"matched"`
	Picks          int    `json:"picks"`
	SkippedPicks   int    `json:"skippedPicks"`
	SkippedNoMatch int    `json:"skippedNoMatch"`
	RemovedStale   int    `json:"removedStale"`
	Market         int    `json:"market"`
	Source         string `json:"source"`
	Status         string `json:"status"`
}

// NormalizeRankingsTarget ensures an unset source/market pair (a job
// that names neither) defaults to Dynasty Daddy
// market 14 instead of writing KeepTradeCut market 0 under "Dynasty Daddy".
func NormalizeRankingsTarget(market int, source string) (int, string) {
	if source == "" {
		source = defaultRankingsSource
	}
	if source == defaultRankingsSource && market == 0 {
		market = defaultRankingsMarket
	}
	return market, source
}

// Sync fetches Dynasty Daddy rankings and upserts into player_ranking.
func (s *RankingsSyncer) Sync(ctx context.Context, market int, source string) (*RankingsSyncResult, error) {
	market, source = NormalizeRankingsTarget(market, source)
	result := &RankingsSyncResult{Market: market, Source: source, Status: "ok"}

	data, err := s.fetchRankingsData(ctx, market)
	if err != nil {
		return nil, err
	}
	result.Fetched = len(data)
	slog.Info("rankings fetched", "count", len(data), "source", source, "market", market)

	sid2pid, err := sid2pidMap(ctx, s.pool)
	if err != nil {
		return nil, err
	}

	// A matched player is fresh even if its upsert fails: the source still ranks
	// the player, so deleteStaleRankings must keep the stored row.
	var freshIDs []uuid.UUID
	var batch pgx.Batch
	picks := pickValues{}
	for _, p := range data {
		if picks.add(getRankingStr(p, "full_name"), pickValue{oneQB: toInt(p["trade_value"]), superflex: toInt(p["sf_trade_value"])}) {
			continue
		}
		pid, matched := queueRankingRecord(&batch, p, market, source, sid2pid, result)
		if !matched {
			continue
		}
		freshIDs = append(freshIDs, pid)
		if batch.Len() >= dbBatchSize {
			result.Matched += sendBatchExec(ctx, s.pool, &batch, "ranking upsert")
			batch = pgx.Batch{}
		}
	}
	if batch.Len() > 0 {
		result.Matched += sendBatchExec(ctx, s.pool, &batch, "ranking upsert")
	}

	result.RemovedStale, err = deleteStaleRankings(ctx, s.pool, source, market, freshIDs)
	if err != nil {
		return result, err
	}

	result.Picks = len(picks)
	if err := picks.store(ctx, s.pool, source, market); err != nil {
		return result, err
	}

	slog.Info("rankings sync complete", "matched", result.Matched, "picks", result.Picks, "removed", result.RemovedStale)
	return result, checkStored("store rankings", len(freshIDs), result.Matched)
}

// fetchRankingsData fetches and decodes the raw Dynasty Daddy rankings
// payload for the given market.
func (s *RankingsSyncer) fetchRankingsData(ctx context.Context, market int) ([]map[string]any, error) {
	url := fmt.Sprintf("%s?market=%d", ddURL, market)
	slog.Info("fetching rankings", "url", url)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build rankings request: %w", err)
	}
	resp, err := telemetry.DoWithRetry(s.client, req)
	if err != nil {
		return nil, fmt.Errorf("fetch rankings: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (%d)", errRankingsHTTP, resp.StatusCode)
	}

	var data []map[string]any
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxSyncResponseBytes)).Decode(&data); decodeErr != nil {
		return nil, fmt.Errorf("decode rankings: %w", decodeErr)
	}
	return data, nil
}

// buildRankingParams builds the pgx bind slice for a player_ranking upsert,
// coercing every JSON value to an explicit Go type matching its Postgres column.
func buildRankingParams(pid uuid.UUID, source string, market int, p map[string]any) []any {
	params := make([]any, 0, len(rankingDataCols)+4)
	params = append(params, pid, source, market)
	for _, col := range rankingDataCols {
		switch col.typ {
		case colTypeText:
			params = append(params, coerceTextPtr(p[col.name]))
		case colTypeInt:
			params = append(params, toInt(p[col.name]))
		case colTypeValue:
			params = append(params, positive(toInt(p[col.name])))
		}
	}
	params = append(params, coerceTimestamp(p["date"]))
	return params
}

// queueRankingRecord matches a single Dynasty Daddy record and queues its
// upsert into batch, returning the matched player id and whether it matched.
func queueRankingRecord(
	batch *pgx.Batch, p map[string]any, market int, source string,
	sid2pid map[string]uuid.UUID, result *RankingsSyncResult,
) (uuid.UUID, bool) {
	sid := getRankingStr(p, "sleeper_id")
	nid := getRankingStr(p, "name_id")
	if sid == "" || strings.HasSuffix(nid, "pi") {
		result.SkippedPicks++
		return uuid.UUID{}, false
	}
	pid, ok := sid2pid[sid]
	if !ok {
		result.SkippedNoMatch++
		return uuid.UUID{}, false
	}

	batch.Queue(ddRankingUpsertSQL, buildRankingParams(pid, source, market, p)...)
	return pid, true
}

func getRankingStr(m map[string]any, key string) string {
	return mapStr(m, key)
}
