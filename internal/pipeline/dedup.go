package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/db"
	"ff-engine/internal/util"
)

// DedupChecker runs staged dedup (simhash -> semantic) on items.
type DedupChecker struct {
	pool *db.Pool
}

// NewDedupChecker creates a new dedup checker.
func NewDedupChecker(pool *db.Pool) *DedupChecker {
	return &DedupChecker{pool: pool}
}

const (
	simhashThreshold = 3
	cosineThreshold  = 0.88
	timeWindowHours  = 48

	// similarChunkLimit is how many of the nearest chunks are looked at for each
	// chunk. It leaves room for several articles about the same news.
	similarChunkLimit = 20

	nearDupQuery = `
		SELECT id, simhash FROM news_item
		WHERE source_id = $1 AND simhash IS NOT NULL AND id != $2
		  AND title IS NOT DISTINCT FROM (SELECT title FROM news_item WHERE id = $2)
		  AND created_at < $3
		  AND created_at >= $3::timestamptz - make_interval(hours => $4)
		  AND COALESCE(is_news, true) AND COALESCE(quality_score, 0) >= 0
	`
)

// DedupResult is the result of a dedup check run.
type DedupResult struct {
	Checked      int    `json:"checked"`
	NearDups     int    `json:"nearDups"`
	SemanticDups int    `json:"semanticDups"`
	NewItems     int    `json:"newItems"`
	Status       string `json:"status"`
}

// dedupItem is a news item pending dedup checks.
type dedupItem struct {
	id        uuid.UUID
	sourceID  uuid.UUID
	simhash   *int64
	published *time.Time
	createdAt time.Time
}

// loadDedupItems fetches unchecked items, those that EnrichBatch rates next, and
// closes the cursor before any per-item follow-up queries run. Evergreen items
// (is_news = false) are left out: EnrichBatch never scores them, so they would
// hold batch slots forever.
func (d *DedupChecker) loadDedupItems(ctx context.Context, limit int) ([]dedupItem, error) {
	rows, err := d.pool.Query(ctx, `
		SELECT id, source_id, simhash, published_at, created_at
		FROM news_item
		WHERE quality_score IS NULL
		  AND COALESCE(is_news, true)
		ORDER BY published_at DESC NULLS LAST, created_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query items for dedup: %w", err)
	}
	defer rows.Close()

	var items []dedupItem
	for rows.Next() {
		var it dedupItem
		if err := rows.Scan(&it.id, &it.sourceID, &it.simhash, &it.published, &it.createdAt); err != nil {
			return nil, fmt.Errorf("scan dedup item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dedup items: %w", err)
	}
	return items, nil
}

// CheckBatch runs dedup on items that haven't been checked yet.
func (d *DedupChecker) CheckBatch(ctx context.Context, limit int) (*DedupResult, error) {
	items, err := d.loadDedupItems(ctx, limit)
	if err != nil {
		return nil, err
	}
	// Check the items in the order they were stored. An item marked as a duplicate is
	// hidden and must not hide others, so it has to be marked before later ones look
	// at it.
	slices.SortStableFunc(items, func(a, b dedupItem) int { return a.createdAt.Compare(b.createdAt) })

	result := &DedupResult{Checked: len(items), Status: "ok"}
	var outcomes util.BatchErrors
	for i := range items {
		if ctx.Err() != nil {
			break
		}
		err := d.checkItem(ctx, &items[i], result)
		outcomes.Record(err)
		if err != nil {
			slog.Warn("dedup item", "id", items[i].id, "err", err)
		}
	}

	result.NewItems = result.Checked - result.NearDups - result.SemanticDups
	slog.Info("dedup complete", "checked", result.Checked, "near", result.NearDups, "semantic", result.SemanticDups)
	return result, outcomes.Err(ctx, "check duplicates")
}

// checkItem looks for an earlier copy of the item, marks the item if there is
// one, and counts it in result. A stage that fails does not keep the later ones
// from finding a copy.
func (d *DedupChecker) checkItem(ctx context.Context, it *dedupItem, result *DedupResult) error {
	var failures []error
	for _, stage := range []struct {
		isDup func(context.Context, *dedupItem) (bool, error)
		mark  string // sets the quality_score of a duplicate
		count *int
	}{
		{d.isNearDup, "UPDATE news_item SET quality_score = -0.5, is_relevant = false WHERE id = $1", &result.NearDups},
		{d.isSemanticDup, "UPDATE news_item SET quality_score = -0.3, is_relevant = false WHERE id = $1", &result.SemanticDups},
	} {
		isDup, err := stage.isDup(ctx, it)
		if err != nil {
			failures = append(failures, err)
		}
		if !isDup {
			continue
		}
		if _, err := d.pool.Exec(ctx, stage.mark, it.id); err != nil {
			return fmt.Errorf("mark duplicate: %w", err)
		}
		*stage.count++
		return nil
	}
	return errors.Join(failures...)
}

// isNearDup checks if the source has published the item before: within the last
// timeWindowHours, under the same headline and with nearly the same text (by
// simhash). The text alone is not enough, because short notes about two players
// may differ only in the name. Hidden items (evergreen or marked as duplicates)
// do not count as originals, or neither article would be shown.
func (d *DedupChecker) isNearDup(ctx context.Context, it *dedupItem) (bool, error) {
	if it.simhash == nil {
		return false, nil
	}
	rows, err := d.pool.Query(ctx, nearDupQuery, it.sourceID, it.id, it.createdAt, timeWindowHours)
	if err != nil {
		return false, fmt.Errorf("query near duplicates: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var candID uuid.UUID
		var candSimhash int64
		if err := rows.Scan(&candID, &candSimhash); err != nil {
			return false, fmt.Errorf("scan near duplicate: %w", err)
		}
		if HammingDistance(*it.simhash, candSimhash) <= simhashThreshold {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate near duplicates: %w", err)
	}
	return false, nil
}

// isSemanticDup checks if an item is a semantic duplicate using chunk
// embeddings. Each of the item's chunk vectors is searched against the HNSW
// index on news_chunk.embedding (excluding chunks from the same item/source and
// from hidden items, see isNearDup); sharesHalfOfChunks decides on the matches.
func (d *DedupChecker) isSemanticDup(ctx context.Context, it *dedupItem) (bool, error) {
	vecs, err := fetchChunkVectors(ctx, d.pool, it.id)
	if err != nil {
		return false, err
	}
	matches := make([][]uuid.UUID, len(vecs))
	var failures []error
	for i, vec := range vecs {
		matches[i], err = d.similarArticles(ctx, it, vec)
		if err != nil {
			failures = append(failures, err)
		}
	}
	return sharesHalfOfChunks(matches), errors.Join(failures...)
}

// similarArticles returns the articles that own the chunks nearest to vec and
// closer than the threshold. An article with several such chunks is repeated.
func (d *DedupChecker) similarArticles(ctx context.Context, it *dedupItem, vec string) ([]uuid.UUID, error) {
	rows, err := d.pool.Query(ctx, `
		SELECT id FROM (
			SELECT ni.id, nc.embedding <=> $1::vector AS distance
			FROM news_chunk nc
			JOIN news_item ni ON ni.id = nc.news_item_id
			WHERE ni.source_id != $2 AND ni.id != $3
			  AND nc.embedding IS NOT NULL
			  AND ni.created_at < $4
			  AND ni.created_at >= $4 - make_interval(hours => $5)
			  AND COALESCE(ni.is_news, true) AND COALESCE(ni.quality_score, 0) >= 0
			ORDER BY nc.embedding <=> $1::vector
			LIMIT $6
		) nearest
		WHERE distance < $7
	`, vec, it.sourceID, it.id, it.createdAt, timeWindowHours, similarChunkLimit, 1-cosineThreshold)
	if err != nil {
		return nil, fmt.Errorf("query similar chunks: %w", err)
	}
	articles, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("read similar chunks: %w", err)
	}
	return articles, nil
}

// sharesHalfOfChunks decides from matches, which holds for each of an item's chunks
// the articles with a similar chunk, whether the item is a duplicate. At least
// half of the chunks have to match the same article: a long roundup shares
// single sections with short notes, and is still worth showing.
func sharesHalfOfChunks(matches [][]uuid.UUID) bool {
	chunksMatched := make(map[uuid.UUID]int)
	for _, articles := range matches {
		seen := make(map[uuid.UUID]bool, len(articles))
		for _, id := range articles {
			if seen[id] {
				continue
			}
			seen[id] = true
			chunksMatched[id]++
			if 2*chunksMatched[id] >= len(matches) {
				return true
			}
		}
	}
	return false
}
