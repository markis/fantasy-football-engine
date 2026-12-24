package sync

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
)

// PlayerSyncer syncs the full Sleeper NFL player database.
type PlayerSyncer struct {
	pool    *db.Pool
	sleeper *sleeper.Client
}

// NewPlayerSyncer creates a new player syncer.
func NewPlayerSyncer(pool *db.Pool, sleeperClient *sleeper.Client) *PlayerSyncer {
	return &PlayerSyncer{pool: pool, sleeper: sleeperClient}
}

// PlayerSyncResult is the result of a player sync.
type PlayerSyncResult struct {
	Synced     int            `json:"synced"`
	ByPosition map[string]int `json:"byPosition"`
	Status     string         `json:"status"`
}

// Sync streams the full player dump and upserts into the player table,
// flushing rows incrementally so peak memory stays at one flush batch.
func (s *PlayerSyncer) Sync(ctx context.Context) (*PlayerSyncResult, error) {
	slog.Info("fetching player dump from Sleeper...")

	batch := &pgxBatch{pool: s.pool}
	count, stored := 0, 0

	streamErr := s.sleeper.StreamPlayerDump(ctx, func(pid string, p *sleeper.Player) error {
		batch.add(projectPlayer(pid, p))
		count++
		if batch.batch.Len() >= pgxFlushBatchSize {
			stored += batch.flush(ctx)
		}
		return nil
	})
	if streamErr != nil {
		return nil, fmt.Errorf("fetch player dump: %w", streamErr)
	}
	slog.Info("player dump received", "players", count)

	stored += batch.flush(ctx)

	result := &PlayerSyncResult{
		Synced:     stored,
		Status:     "ok",
		ByPosition: make(map[string]int),
	}
	if ctx.Err() != nil {
		return result, fmt.Errorf("store players: %w", ctx.Err())
	}
	if err := checkStored("store players", count, stored); err != nil {
		return result, err
	}

	// Count by position. The players are stored, so a failure is not fatal.
	rows, err := s.pool.Query(ctx, `
		SELECT position, count(*), count(*) FILTER (WHERE active)
		FROM player GROUP BY position ORDER BY position
	`)
	if err != nil {
		slog.Warn("count players by position", "err", err)
		return result, nil
	}
	defer rows.Close()
	for rows.Next() {
		var pos *string
		var total, active int
		if err := rows.Scan(&pos, &total, &active); err != nil {
			continue
		}
		key := "?"
		if pos != nil {
			key = *pos
		}
		result.ByPosition[key] = total
	}
	if err := rows.Err(); err != nil {
		slog.Warn("count players by position", "err", err)
	}

	slog.Info("player sync complete", "synced", stored, "failed", count-stored)
	return result, nil
}

func projectPlayer(pid string, p *sleeper.Player) []any {
	// active is bool/number/string/null in the dump; coerce to bool.
	var active bool
	switch v := p.Active.(type) {
	case bool:
		active = v
	case float64:
		active = v != 0
	case string:
		active = v == "true" || v == "True"
	default:
		active = false
	}

	// news_updated is an epoch-ms number or null; convert to a timestamp or nil.
	newsUpdated := coerceNewsUpdated(p.NewsUpdated)

	fantasyPositions := p.FantasyPositions
	if fantasyPositions == nil {
		fantasyPositions = []string{}
	}

	return []any{
		pid,
		p.FirstName,
		p.LastName,
		p.FullName,
		p.SearchFullName,
		p.Position,
		fantasyPositions,
		p.Team,
		p.TeamAbbr,
		p.Status,
		active,
		p.InjuryStatus,
		p.InjuryBodyPart,
		p.InjuryNotes,
		coerceDatePtr(p.InjuryStartDate),
		p.Age,
		p.YearsExp,
		coerceDatePtr(p.BirthDate),
		p.Height,
		p.Weight,
		p.College,
		p.Number,
		coerceTextPtr(p.DepthChartPosition),
		p.DepthChartOrder,
		p.PracticeParticipation,
		p.PracticeDescription,
		p.GsisID,
		p.EspnID.Ptr(),
		p.RotowireID.Ptr(),
		p.RotoworldID.Ptr(),
		p.YahooID.Ptr(),
		p.SportradarID.Ptr(),
		p.StatsID.Ptr(),
		newsUpdated,
	}
}

// pgxFlushBatchSize is how many player rows accumulate before being
// pipelined to Postgres via pgx.Batch. Keeping this bounded caps the sync's
// peak memory; rows are streamed in from the player dump, not held all
// at once.
const pgxFlushBatchSize = dbBatchSize

var playerUpsertCols = []string{
	"first_name", "last_name", "full_name", "search_full_name",
	"position", "fantasy_positions", "team", "team_abbr", "status", "active",
	"injury_status", "injury_body_part", "injury_notes", "injury_start_date",
	"age", "years_exp", "birth_date", "height", "weight", "college", "number",
	"depth_chart_position", "depth_chart_order",
	"practice_participation", "practice_description",
	"gsis_id", "espn_id", "rotowire_id", "rotoworld_id", "yahoo_id",
	"sportradar_id", "stats_id", "news_updated",
}

var playerUpsertSQL = buildPlayerUpsertSQL()

func buildPlayerUpsertSQL() string {
	up := buildUpsertParts(playerUpsertCols, 2)
	return fmt.Sprintf(`
		INSERT INTO player (sleeper_player_id, %s, last_synced_at)
		VALUES ($1, %s, now())
		ON CONFLICT (sleeper_player_id) DO UPDATE SET %s, last_synced_at = now(), updated_at = now()
	`, up.colNames, up.placeholders, up.updates)
}

// pgxBatch accumulates player rows and pipelines them via pgx.Batch.
type pgxBatch struct {
	pool  *db.Pool
	batch pgx.Batch
}

func (b *pgxBatch) add(row []any) {
	b.batch.Queue(playerUpsertSQL, row...)
}

// flush stores the accumulated rows and returns how many were stored.
func (b *pgxBatch) flush(ctx context.Context) int {
	if b.batch.Len() == 0 {
		return 0
	}
	stored := sendBatchExec(ctx, b.pool, &b.batch, "player upsert error")
	b.batch = pgx.Batch{}
	return stored
}
