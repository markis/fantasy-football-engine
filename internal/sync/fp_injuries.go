package sync

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/fantasypros"
	"ff-engine/internal/telemetry"
)

const fpInjuryUpdateSQL = `
	UPDATE player SET
		injury_status = NULLIF($1, ''),
		injury_body_part = NULLIF($2, ''),
		injury_notes = NULLIF($3, ''),
		practice_participation = NULLIF($4, ''),
		practice_description = NULLIF($5, ''),
		updated_at = now()
	WHERE id = $6
`

// FPInjuriesSyncer syncs FantasyPros injury data.
type FPInjuriesSyncer struct {
	pool   *db.Pool
	cfg    *config.Config
	client *http.Client
}

// NewFPInjuriesSyncer creates a new FP injuries syncer.
func NewFPInjuriesSyncer(pool *db.Pool, cfg *config.Config) *FPInjuriesSyncer {
	return &FPInjuriesSyncer{pool: pool, cfg: cfg, client: telemetry.NewHTTPClient(20 * time.Second)}
}

// fpInjuriesURL is a var (not a const) so tests can point it at a stub server.
var fpInjuriesURL = "https://api.fantasypros.com/public/v2/json/nfl/injuries"

// FPInjuriesResult is the result of an injury sync.
type FPInjuriesResult struct {
	InjuriesFetched int    `json:"injuriesFetched"`
	PlayersUpdated  int    `json:"playersUpdated"`
	Unmatched       int    `json:"unmatched"`
	Status          string `json:"status"`
}

// Sync fetches FantasyPros injury data and updates the player table.
func (s *FPInjuriesSyncer) Sync(ctx context.Context) (*FPInjuriesResult, error) {
	result := &FPInjuriesResult{Status: "ok"}

	items, err := s.fetchFPInjuriesData(ctx)
	if err != nil {
		return nil, err
	}
	result.InjuriesFetched = len(items)

	lookups, err := s.playerLookupMaps(ctx)
	if err != nil {
		return nil, err
	}

	var batch pgx.Batch
	var batchPIDs []any
	for _, it := range items {
		pid, ok := matchInjuryPlayer(it, lookups.byYahoo, lookups.byNameTeam)
		if !ok {
			result.Unmatched++
			continue
		}
		queuePlayerInjury(&batch, it, pid)
		batchPIDs = append(batchPIDs, pid)
		if batch.Len() >= dbBatchSize {
			result.PlayersUpdated += flushInjuryBatch(ctx, s.pool, &batch, batchPIDs)
			batch = pgx.Batch{}
			batchPIDs = batchPIDs[:0]
		}
	}
	if batch.Len() > 0 {
		result.PlayersUpdated += flushInjuryBatch(ctx, s.pool, &batch, batchPIDs)
	}

	if ctx.Err() != nil {
		return result, fmt.Errorf("store FP injuries: %w", ctx.Err())
	}
	slog.Info("FP injuries sync complete", "fetched", result.InjuriesFetched, "updated", result.PlayersUpdated)
	return result, checkStored("store FP injuries", result.InjuriesFetched-result.Unmatched, result.PlayersUpdated)
}

// fetchFPInjuriesData fetches and decodes the raw FantasyPros injuries
// payload.
func (s *FPInjuriesSyncer) fetchFPInjuriesData(ctx context.Context) ([]map[string]any, error) {
	var apiResp struct {
		Injuries []map[string]any `json:"injuries"`
	}
	if err := fantasypros.GetJSON(ctx, s.client, &fantasypros.Request{
		URL:          fpInjuriesURL,
		APIKeySecret: s.cfg.FantasyPros.APIKeySecret,
		MaxBytes:     maxSyncResponseBytes,
		HTTPErr:      errFPInjuriesHTTP,
		Name:         "FP injuries",
	}, &apiResp); err != nil {
		return nil, err
	}
	return apiResp.Injuries, nil
}

// injuryPlayerLookups holds the lookups built by playerLookupMaps.
type injuryPlayerLookups struct {
	byYahoo    map[string]uuid.UUID
	byNameTeam map[string]uuid.UUID
}

// playerLookupMaps builds the yahoo-id and (lower(name)|team) lookups used to
// match FantasyPros injury records against the local player table.
func (s *FPInjuriesSyncer) playerLookupMaps(ctx context.Context) (injuryPlayerLookups, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT id, sleeper_player_id, yahoo_id, lower(full_name), team FROM player WHERE active = true")
	if err != nil {
		return injuryPlayerLookups{}, fmt.Errorf("query active players: %w", err)
	}
	defer rows.Close()

	lookups := injuryPlayerLookups{
		byYahoo:    make(map[string]uuid.UUID),
		byNameTeam: make(map[string]uuid.UUID),
	}
	for rows.Next() {
		var id uuid.UUID
		var sleeperID, yahooID, fullName, team *string
		if err := rows.Scan(&id, &sleeperID, &yahooID, &fullName, &team); err != nil {
			continue
		}
		if yahooID != nil && *yahooID != "" {
			lookups.byYahoo[*yahooID] = id
		}
		if fullName != nil && team != nil {
			lookups.byNameTeam[*fullName+"|"+*team] = id
		}
	}
	if err := rows.Err(); err != nil {
		return injuryPlayerLookups{}, fmt.Errorf("iterate active players: %w", err)
	}
	return lookups, nil
}

// matchInjuryPlayer resolves an injury record to a player id, preferring a
// yahoo-id match and falling back to a (lower(name)|team) match.
func matchInjuryPlayer(it map[string]any, byYahoo, byNameTeam map[string]uuid.UUID) (uuid.UUID, bool) {
	if yid := formatID(it["yahoo_id"]); yid != "" {
		if v, ok := byYahoo[yid]; ok {
			return v, true
		}
	}
	name := mapStr(it, "name")
	team := sleeperTeam(mapStr(it, "team_id"))
	if name != "" && team != "" {
		nameKey := strings.ToLower(name) + "|" + team
		if v, ok := matchNameKey(byNameTeam, nameKey); ok {
			return v, true
		}
	}
	return uuid.UUID{}, false
}

type injuryFields struct {
	status       string
	injuryType   string
	comment      string
	practice     string
	practiceDesc string
}

// extractInjuryFields normalizes nullable FantasyPros injury fields so
// missing/nil values become "" (converted to SQL NULL via NULLIF) and never
// literal "<nil>".
func extractInjuryFields(it map[string]any) injuryFields {
	injuryType := mapStr(it, "injury_type")
	if injuryType == "" {
		injuryType = mapStr(it, "practice_report_injury_type")
	}
	return injuryFields{
		status:       mapStr(it, "status"),
		injuryType:   injuryType,
		comment:      mapStr(it, "comment"),
		practice:     latestPractice(it),
		practiceDesc: mapStr(it, "practice_report_injury_type"),
	}
}

// queuePlayerInjury queues a single injury record's status fields onto batch
// for the matched player row.
func queuePlayerInjury(batch *pgx.Batch, it map[string]any, pid any) {
	f := extractInjuryFields(it)
	batch.Queue(fpInjuryUpdateSQL, f.status, f.injuryType, f.comment, f.practice, f.practiceDesc, pid)
}

// flushInjuryBatch runs batch, which holds one update per entry of pids, and
// returns how many players were updated.
func flushInjuryBatch(ctx context.Context, conn batchConn, batch *pgx.Batch, pids []any) int {
	updated := 0
	for i, err := range execBatch(ctx, conn, batch) {
		if err != nil {
			slog.Warn("update injury", "player_id", pids[i], "err", err)
			continue
		}
		updated++
	}
	return updated
}

func latestPractice(item map[string]any) string {
	for _, k := range []string{"practice_3", "practice_2", "practice_1"} {
		if s := mapStr(item, k); s != "" {
			return s
		}
	}
	return ""
}
