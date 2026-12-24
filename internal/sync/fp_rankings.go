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

	"ff-engine/internal/config"
	"ff-engine/internal/db"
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
	fpRankingsSource = "FantasyPros ECR"
	fpRankingsMarket = 1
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

	var playersWithDyn, matched, unmatched int
	var freshIDs []uuid.UUID
	for _, p := range players {
		out := s.processFPRankingRecord(ctx, p, byNameTeam)
		if out.hasDyn {
			playersWithDyn++
		}
		if out.matched {
			matched++
		}
		if out.unmatched {
			unmatched++
		}
		if out.fresh {
			freshIDs = append(freshIDs, out.pid)
		}
	}

	// Delete stale rows for this source/market, but only once we know we
	// have fresh data to replace them — never wipe on an empty/failed sync.
	if _, err := deleteStaleRankings(ctx, s.pool, fpRankingsSource, fpRankingsMarket, freshIDs); err != nil {
		slog.Warn("failed to delete stale rankings", "err", err)
	}

	result.PlayersWithDyn = playersWithDyn
	result.Matched = matched
	result.Unmatched = unmatched
	slog.Info("FP rankings sync complete", "matched", matched, "unmatched", unmatched)
	return result, nil
}

// fetchFPRankingsData fetches and decodes the raw FantasyPros ECR players
// payload.
func (s *FPRankingsSyncer) fetchFPRankingsData(ctx context.Context) ([]map[string]any, error) {
	var apiResp struct {
		Players []map[string]any `json:"players"`
	}
	targetURL := buildFPRankingsURL(fpRankingsURLFmt, time.Now())
	if err := fetchFPJSON(ctx, s.client, s.cfg, targetURL, errFPRankingsHTTP,
		"FP rankings request", "decode FP rankings", &apiResp); err != nil {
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

// fpRankOutcome captures the per-record result of processFPRankingRecord.
// Records lacking a dynasty ECR rank have hasDyn=false and are not counted in
// PlayersWithDyn or Unmatched. Failed upserts have hasDyn=true, matched=false,
// but stay fresh: the source still ranks the player, so deleteStaleRankings
// must keep the stored row.
type fpRankOutcome struct {
	pid       uuid.UUID
	hasDyn    bool
	matched   bool
	unmatched bool
	fresh     bool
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

// processFPRankingRecord matches and upserts a single FantasyPros ECR
// record.
func (s *FPRankingsSyncer) processFPRankingRecord(ctx context.Context, p map[string]any, byNameTeam map[string]uuid.UUID) fpRankOutcome {
	rec, ok := parseFPRankingRecord(p)
	if !ok {
		return fpRankOutcome{}
	}

	pid, ok := matchNameKey(byNameTeam, rec.nameKey)
	if !ok {
		return fpRankOutcome{hasDyn: true, unmatched: true}
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO player_ranking (player_id, source, market, position, team,
		                            overall_rank, position_rank, snapshot_date)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, CURRENT_DATE)
		ON CONFLICT (player_id, source, market) DO UPDATE SET
			position = EXCLUDED.position, team = EXCLUDED.team,
			overall_rank = EXCLUDED.overall_rank, position_rank = EXCLUDED.position_rank,
			snapshot_date = CURRENT_DATE, updated_at = now()
	`, pid, fpRankingsSource, fpRankingsMarket, rec.pos, rec.team, rec.overall, rec.posRank)
	if err != nil {
		slog.Warn("FP ranking upsert", "player", pid, "err", err)
		return fpRankOutcome{pid: pid, hasDyn: true, fresh: true}
	}

	return fpRankOutcome{pid: pid, hasDyn: true, matched: true, fresh: true}
}

func getNested(m map[string]any, key string) (map[string]any, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	result, ok := v.(map[string]any)
	return result, ok
}
