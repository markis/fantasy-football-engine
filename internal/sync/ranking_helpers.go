package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/db"
)

// dbBatchSize is the maximum number of statements queued per pgx.Batch
// round-trip across bulk syncers.
const dbBatchSize = 500

// errNothingStored means that a sync had rows to store and every write failed.
var errNothingStored = errors.New("no row could be stored")

// batchConn is the part of db.Pool that execBatch needs, so tests can stand in
// for a database.
type batchConn interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// execBatch runs every statement queued in batch in one round trip and returns
// one error per statement, in queue order. A nil error means that the statement
// was applied.
//
// Postgres runs a batch as a single transaction: one failing statement, or one
// argument that pgx cannot encode, undoes all the others. When a batch fails,
// its statements are run again one at a time, so a bad row only loses itself.
// Queue only statements that are safe to repeat, such as upserts.
func execBatch(ctx context.Context, conn batchConn, batch *pgx.Batch) []error {
	errs := make([]error, batch.Len())
	if len(errs) == 0 {
		return errs
	}

	// Close reads every result and returns the first failure. The results of the
	// single statements say nothing until then: a later failure also undoes the
	// ones that already reported success.
	batchErr := conn.SendBatch(ctx, batch).Close()
	if batchErr == nil {
		return errs
	}

	slog.Warn("batch failed; running its statements one at a time", "statements", len(errs), "err", batchErr)
	for i, q := range batch.QueuedQueries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs[i] = fmt.Errorf("run batched statement: %w", ctxErr)
			continue
		}
		_, errs[i] = conn.Exec(ctx, q.SQL, q.Arguments...)
	}
	return errs
}

// sendBatchExec runs all statements queued in batch and returns how many were
// applied. Each statement that failed is logged with warnMsg.
func sendBatchExec(ctx context.Context, conn batchConn, batch *pgx.Batch, warnMsg string) int {
	applied := 0
	for _, err := range execBatch(ctx, conn, batch) {
		if err != nil {
			slog.Warn(warnMsg, "err", err)
			continue
		}
		applied++
	}
	return applied
}

// sid2pidMap builds a sleeper_player_id -> player.id lookup used to match
// externally-sourced rankings/values against the local player table.
func sid2pidMap(ctx context.Context, pool *db.Pool) (map[string]uuid.UUID, error) {
	sid2pid := make(map[string]uuid.UUID)
	rows, err := pool.Query(ctx, "SELECT id, sleeper_player_id FROM player")
	if err != nil {
		return nil, fmt.Errorf("query players: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var sid string
		if err := rows.Scan(&id, &sid); err != nil {
			continue
		}
		if sid != "" {
			sid2pid[sid] = id
		}
	}
	// With only some of the players, the syncs would delete the rankings of the
	// others as stale.
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate players: %w", err)
	}
	return sid2pid, nil
}

// upsertParts holds the SQL fragments produced by buildUpsertParts.
type upsertParts struct {
	colNames     string
	placeholders string
	updates      string
}

// buildUpsertParts builds the column-list, placeholder-list, and
// "col = EXCLUDED.col" fragments for a dynamic set of columns, with
// placeholders numbered starting at $offset.
func buildUpsertParts(cols []string, offset int) upsertParts {
	colNames := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	updates := make([]string, len(cols))
	for i, col := range cols {
		colNames[i] = col
		placeholders[i] = "$" + strconv.Itoa(i+offset)
		updates[i] = col + " = EXCLUDED." + col
	}
	return upsertParts{
		colNames:     strings.Join(colNames, ", "),
		placeholders: strings.Join(placeholders, ", "),
		updates:      strings.Join(updates, ", "),
	}
}

// checkStored returns errNothingStored if a sync queued rows but stored none.
func checkStored(what string, queued, stored int) error {
	if queued > 0 && stored == 0 {
		return fmt.Errorf("%s: %w (%d tried)", what, errNothingStored, queued)
	}
	return nil
}

// deleteStaleRankings removes player_ranking rows for the given source/market
// that are not present in freshIDs. It is a no-op when freshIDs is empty, to
// avoid wiping existing rows on an empty or failed sync.
func deleteStaleRankings(ctx context.Context, pool *db.Pool, source string, market int, freshIDs []uuid.UUID) (int, error) {
	if len(freshIDs) == 0 {
		return 0, nil
	}
	ct, err := pool.Exec(ctx,
		"DELETE FROM player_ranking WHERE source = $1 AND market = $2 AND NOT (player_id = ANY($3))",
		source, market, freshIDs)
	if err != nil {
		return 0, fmt.Errorf("delete stale rankings for %s/%d: %w", source, market, err)
	}
	return int(ct.RowsAffected()), nil
}
