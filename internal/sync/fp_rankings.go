package sync

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/fantasypros"
	"ff-engine/internal/telemetry"
)

// FPRankingsSyncer syncs FantasyPros ECR dynasty consensus ranks.
type FPRankingsSyncer struct {
	pool   *db.Pool
	cfg    *config.Config
	client *http.Client
}

// NewFPRankingsSyncer creates a new FP rankings syncer.
func NewFPRankingsSyncer(pool *db.Pool, cfg *config.Config) *FPRankingsSyncer {
	return &FPRankingsSyncer{pool: pool, cfg: cfg, client: telemetry.NewHTTPClient(30 * time.Second)}
}

const (
	fpRankingsSource   = "FantasyPros ECR"
	fpRankingsMarket   = 1
	fpRankingUpsertSQL = `
		INSERT INTO player_ranking (player_id, source, market, position, team,
		                            overall_rank, position_rank, snapshot_date)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, CURRENT_DATE)
		ON CONFLICT (player_id, source, market) DO UPDATE SET
			position = EXCLUDED.position, team = EXCLUDED.team,
			overall_rank = EXCLUDED.overall_rank, position_rank = EXCLUDED.position_rank,
			snapshot_date = CURRENT_DATE, updated_at = now()
	`
)

// fpRankingsURLFmt is a var (not a const) so tests can point it at a stub server.
// When it contains a "%s" verb, the dynamic season year is formatted into it.
var fpRankingsURLFmt = "https://api.fantasypros.com/public/v2/json/nfl/%s/rankings"

// fpRankingsSeason returns the season whose dynasty ranks FantasyPros keeps
// current at the given time. It still updates the finished season in January
// and opens the next one around the start of February; until then the new
// season has no players.
func fpRankingsSeason(now time.Time) int {
	if now.Month() == time.January {
		return now.Year() - 1
	}
	return now.Year()
}

// buildFPRankingsURL resolves the FantasyPros rankings URL for the given time.
func buildFPRankingsURL(tmpl string, now time.Time) string {
	if strings.Contains(tmpl, "%s") {
		return fmt.Sprintf(tmpl, strconv.Itoa(fpRankingsSeason(now)))
	}
	return tmpl
}

// FPRankingsResult is the result of an FP rankings sync.
type FPRankingsResult struct {
	Source         string `json:"source"`
	PlayersWithDyn int    `json:"playersWithDyn"`
	Matched        int    `json:"matched"`
	Unmatched      int    `json:"unmatched"`
	Status         string `json:"status"`
}

// Sync fetches FantasyPros ECR dynasty ranks and upserts into player_ranking.
func (s *FPRankingsSyncer) Sync(ctx context.Context) (*FPRankingsResult, error) {
	result := &FPRankingsResult{Source: fpRankingsSource, Status: "ok"}

	players, err := s.fetchFPRankingsData(ctx)
	if err != nil {
		return nil, err
	}

	byNameTeam, err := s.playerIDsByNameTeam(ctx)
	if err != nil {
		return nil, err
	}

	// A matched player is fresh even if its upsert fails: the source still ranks
	// the player, so deleteStaleRankings must keep the stored row.
	var playersWithDyn, matched, unmatched int
	var freshIDs []uuid.UUID
	var batch pgx.Batch
	for _, p := range players {
		out := queueFPRankingRecord(&batch, p, byNameTeam)
		if out.hasDyn {
			playersWithDyn++
		}
		if out.unmatched {
			unmatched++
		}
		if out.matched {
			freshIDs = append(freshIDs, out.pid)
		}
		if batch.Len() >= dbBatchSize {
			matched += sendBatchExec(ctx, s.pool, &batch, "FP ranking upsert")
			batch = pgx.Batch{}
		}
	}
	matched += sendBatchExec(ctx, s.pool, &batch, "FP ranking upsert")

	// Delete stale rows for this source/market, but only once we know we
	// have fresh data to replace them — never wipe on an empty/failed sync.
	_, staleErr := deleteStaleRankings(ctx, s.pool, fpRankingsSource, fpRankingsMarket, freshIDs)

	result.PlayersWithDyn = playersWithDyn
	result.Matched = matched
	result.Unmatched = unmatched
	slog.Info("FP rankings sync complete", "matched", matched, "unmatched", unmatched)
	if staleErr != nil {
		return result, staleErr
	}
	return result, checkStored("store FP rankings", len(freshIDs), matched)
}

// fetchFPRankingsData fetches and decodes the raw FantasyPros ECR players
// payload.
func (s *FPRankingsSyncer) fetchFPRankingsData(ctx context.Context) ([]map[string]any, error) {
	var apiResp struct {
		Players []map[string]any `json:"players"`
	}
	targetURL := buildFPRankingsURL(fpRankingsURLFmt, time.Now())
	if err := fantasypros.GetJSON(ctx, s.client, &fantasypros.Request{
		URL:          targetURL,
		APIKeySecret: s.cfg.FantasyPros.APIKeySecret,
		MaxBytes:     maxSyncResponseBytes,
		HTTPErr:      errFPRankingsHTTP,
		Name:         "FP rankings",
	}, &apiResp); err != nil {
		return nil, err
	}
	return apiResp.Players, nil
}

// playerIDsByNameTeam builds a (lower(name)|team) -> player.id lookup used to
// match FantasyPros records against the local player table.
func (s *FPRankingsSyncer) playerIDsByNameTeam(ctx context.Context) (map[string]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT id, lower(full_name), team FROM player WHERE active = true")
	if err != nil {
		return nil, fmt.Errorf("query active players: %w", err)
	}
	defer rows.Close()

	byNameTeam := make(map[string]uuid.UUID)
	for rows.Next() {
		var id uuid.UUID
		var fullName, team *string
		if err := rows.Scan(&id, &fullName, &team); err != nil {
			continue
		}
		if fullName != nil && team != nil {
			byNameTeam[*fullName+"|"+*team] = id
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active players: %w", err)
	}
	return byNameTeam, nil
}

// fpRankOutcome captures the per-record result of queueFPRankingRecord. Records
// lacking a dynasty ECR rank have hasDyn=false and are not counted in
// PlayersWithDyn or Unmatched.
type fpRankOutcome struct {
	pid       uuid.UUID
	hasDyn    bool
	matched   bool
	unmatched bool
}

type parsedFPRanking struct {
	pos     string
	team    string
	nameKey string
	overall int
	posRank *int
}

// parseFPRankingRecord extracts the dynasty ECR rank and normalized player
// lookup key from a FantasyPros record. Returns (_, false) if the record does
// not carry a dynasty overall rank.
func parseFPRankingRecord(p map[string]any) (parsedFPRanking, bool) {
	rankMap, ok := p["rank"].(map[string]any)
	if !ok {
		return parsedFPRanking{}, false
	}
	ecrMap, ok := getNested(rankMap, "ECR")
	if !ok {
		return parsedFPRanking{}, false
	}
	dynMap, ok := getNested(ecrMap, "DYN")
	if !ok {
		return parsedFPRanking{}, false
	}
	overall := toInt(dynMap["ALL"])
	if overall == nil {
		return parsedFPRanking{}, false
	}
	pos := mapStr(p, "position_id")
	posRank := toInt(dynMap[pos])
	if posRank == nil {
		posRank = overall
	}
	name := mapStr(p, "player_name")
	team := sleeperTeam(mapStr(p, "team_id"))
	return parsedFPRanking{
		pos:     pos,
		team:    team,
		nameKey: strings.ToLower(name) + "|" + team,
		overall: *overall,
		posRank: posRank,
	}, true
}

// sleeperTeam converts a FantasyPros team code to the one Sleeper uses, which
// is what the player table holds. Jacksonville is the only team that differs.
func sleeperTeam(fpTeam string) string {
	if fpTeam == "JAC" {
		return "JAX"
	}
	return fpTeam
}

// nameSuffix matches a generational suffix in a (lower(name)|team) key.
var nameSuffix = regexp.MustCompile(` (jr\.?|sr\.?|ii|iii|iv|v)\|`)

// matchNameKey looks up a FantasyPros player's (lower(name)|team) key in the
// player table's keys. FantasyPros gives some players a suffix that Sleeper
// leaves out ("Patrick Mahomes II"), so a key that is not found is tried again
// without it.
func matchNameKey(byNameTeam map[string]uuid.UUID, nameKey string) (uuid.UUID, bool) {
	if pid, ok := byNameTeam[nameKey]; ok {
		return pid, true
	}
	pid, ok := byNameTeam[nameSuffix.ReplaceAllString(nameKey, "|")]
	return pid, ok
}

// queueFPRankingRecord matches a single FantasyPros ECR record and queues its
// upsert onto batch.
func queueFPRankingRecord(batch *pgx.Batch, p map[string]any, byNameTeam map[string]uuid.UUID) fpRankOutcome {
	rec, ok := parseFPRankingRecord(p)
	if !ok {
		return fpRankOutcome{}
	}

	pid, ok := matchNameKey(byNameTeam, rec.nameKey)
	if !ok {
		return fpRankOutcome{hasDyn: true, unmatched: true}
	}

	batch.Queue(fpRankingUpsertSQL, pid, fpRankingsSource, fpRankingsMarket, rec.pos, rec.team, rec.overall, rec.posRank)
	return fpRankOutcome{pid: pid, hasDyn: true, matched: true}
}

func getNested(m map[string]any, key string) (map[string]any, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	result, ok := v.(map[string]any)
	return result, ok
}
