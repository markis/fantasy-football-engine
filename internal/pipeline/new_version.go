package pipeline

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/db"
)

// repeatedFactHours is the age up to which facts are dropped together with the
// version they come from, because the new version states them again. Older facts
// stay: a weekly article keeps its id, but what it said about Week 3 remains
// true of Week 3.
const repeatedFactHours = 48

// storedItem is the version of an article that is in the database.
type storedItem struct {
	id       uuid.UUID
	relevant bool
	outdated bool // the source has a newer version
}

// itemWriter is the pool or a transaction.
type itemWriter interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// replaceItem hides the stored version of an article and has insert store the
// new one as an item of its own. Every later step then starts over, and an LLM
// answer about the old version that is still on its way cannot end up under the
// new headline.
func replaceItem(ctx context.Context, pool *db.Pool, oldID uuid.UUID, insert func(itemWriter) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			slog.Warn("rollback new version", "err", rbErr)
		}
	}()

	// The new version takes over the external id, which is unique per source.
	if _, err := tx.Exec(ctx, `
		WITH chunks AS (
			DELETE FROM news_chunk WHERE news_item_id = $1
		), facts AS (
			DELETE FROM fact WHERE news_item_id = $1 AND occurred_at > now() - make_interval(hours => $2)
		)
		UPDATE news_item
		SET external_id = external_id || '#' || id, is_news = false, is_relevant = false, cluster_id = NULL
		WHERE id = $1
	`, oldID, repeatedFactHours); err != nil {
		return fmt.Errorf("hide old version %s: %w", oldID, err)
	}
	if err := insert(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit new version of %s: %w", oldID, err)
	}
	committed = true
	return nil
}
