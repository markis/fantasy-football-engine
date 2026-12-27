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
	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/db"
	"ff-engine/internal/htmlx"
	"ff-engine/internal/util"
)

// Clusterer groups the articles about one subject into stories.
type Clusterer struct {
	pool     *db.Pool
	embedder *Embedder
}

// NewClusterer creates a new clusterer.
func NewClusterer(pool *db.Pool, embedder *Embedder) *Clusterer {
	return &Clusterer{pool: pool, embedder: embedder}
}

const (
	clusterCosineThreshold = 0.78
	clusterWindowDays      = 7
)

// ClusterResult is the result of a clustering run.
type ClusterResult struct {
	ClustersCreated int    `json:"clustersCreated"`
	ClustersReused  int    `json:"clustersReused"`
	ItemsAssigned   int    `json:"itemsAssigned"`
	Status          string `json:"status"`
}

// unclusteredItem is an article that is in no story yet.
type unclusteredItem struct {
	ID          uuid.UUID
	Title       string
	Description string
	Published   time.Time
}

// leadText says what the article is about: its headline and the description from
// the feed. The page is no use for that, because all pages of a website share
// menus, advertising and links to its latest articles.
func (it *unclusteredItem) leadText() string {
	if chunks := buildItemChunks(it.Title, it.Description, htmlx.StripTags(it.Description)); len(chunks) > 0 {
		return chunks[0].Text
	}
	return it.Title
}

// AssignBatch puts up to limit articles into stories, the newest first.
func (c *Clusterer) AssignBatch(ctx context.Context, limit int) (*ClusterResult, error) {
	if limit <= 0 {
		limit = defaultClusterBatch
	}
	rows, err := c.pool.Query(ctx, `
		SELECT id, title, COALESCE(summary_short, ''), COALESCE(published_at, created_at)
		FROM news_item
		WHERE cluster_id IS NULL
		  AND title <> ''
		  AND COALESCE(is_news, true)
		  AND is_relevant = true
		  AND COALESCE(quality_score, 0) >= 0
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query unclustered items: %w", err)
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[unclusteredItem])
	if err != nil {
		return nil, fmt.Errorf("read unclustered items: %w", err)
	}

	result := &ClusterResult{Status: "ok"}
	var outcomes util.BatchErrors
	for batch := range slices.Chunk(items, c.embedder.batchSize) {
		if ctx.Err() != nil {
			break
		}
		c.assignItems(ctx, batch, result, &outcomes)
	}
	slog.Info("cluster batch complete", "created", result.ClustersCreated,
		"reused", result.ClustersReused, "assigned", result.ItemsAssigned)
	return result, outcomes.Err(ctx, "cluster items")
}

// assignItems embeds the articles with one request and puts each into a story.
func (c *Clusterer) assignItems(ctx context.Context, items []unclusteredItem, result *ClusterResult, outcomes *util.BatchErrors) {
	leads := make([]chunkItem, len(items))
	published := make(map[uuid.UUID]time.Time, len(items))
	for i := range items {
		leads[i] = chunkItem{id: items[i].ID, text: items[i].leadText()}
		published[items[i].ID] = items[i].Published
	}
	embedded, vecs, err := c.embedder.embedSlice(ctx, leads)
	for range len(leads) - len(embedded) {
		outcomes.Record(err)
	}
	for i, lead := range embedded {
		if ctx.Err() != nil {
			return
		}
		reused, err := c.assign(ctx, lead.id, published[lead.id], pgvector.NewVector(vecs[i]))
		outcomes.Record(err)
		if err != nil {
			slog.Warn("cluster item", "id", lead.id, "err", err)
			continue
		}
		result.ItemsAssigned++
		if reused {
			result.ClustersReused++
		} else {
			result.ClustersCreated++
		}
	}
}

// assign puts an article into the most similar story, or starts a new one, and
// reports whether it joined one. All articles of a story have to be similar to
// each other and to be published within seven days. If one similar article were
// enough, a story would move from subject to subject and never end.
func (c *Clusterer) assign(ctx context.Context, id uuid.UUID, published time.Time, lead pgvector.Vector) (bool, error) {
	var story uuid.UUID
	err := c.pool.QueryRow(ctx, `
		SELECT cluster_id FROM news_item
		WHERE cluster_id IN (
			SELECT cluster_id FROM news_item
			WHERE cluster_id IS NOT NULL
			GROUP BY cluster_id
			HAVING greatest(max(published_at), $2) - least(min(published_at), $2) <= make_interval(days => $3)
		)
		GROUP BY cluster_id
		HAVING max(lead_embedding <=> $1) <= $4
		ORDER BY max(lead_embedding <=> $1)
		LIMIT 1
	`, lead, published, clusterWindowDays, 1-clusterCosineThreshold).Scan(&story)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, err = c.pool.Exec(ctx, `
			WITH story AS (INSERT INTO story_cluster DEFAULT VALUES RETURNING id)
			UPDATE news_item SET cluster_id = story.id, lead_embedding = $2 FROM story WHERE news_item.id = $1
		`, id, lead); err != nil {
			return false, fmt.Errorf("start story: %w", err)
		}
		return false, nil
	case err != nil:
		return false, fmt.Errorf("find story: %w", err)
	}
	if _, err = c.pool.Exec(ctx,
		"UPDATE news_item SET cluster_id = $3, lead_embedding = $2 WHERE id = $1", id, lead, story); err != nil {
		return false, fmt.Errorf("add article to story: %w", err)
	}
	return true, nil
}
