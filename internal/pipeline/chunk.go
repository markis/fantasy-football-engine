package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/db"
	"ff-engine/internal/htmlx"
	"ff-engine/internal/util"
)

const (
	chunkInsertBatchSize = 500
	chunkInsertSQL       = `
		INSERT INTO news_chunk (news_item_id, chunk_index, heading, chunk_text)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (news_item_id, chunk_index) DO UPDATE SET
			heading = EXCLUDED.heading,
			chunk_text = EXCLUDED.chunk_text
	`
)

// Chunker splits news items into section-level chunks by HTML headings.
type Chunker struct {
	pool *db.Pool
}

// NewChunker creates a new chunker.
func NewChunker(pool *db.Pool) *Chunker {
	return &Chunker{pool: pool}
}

// ChunkResult is the result of a chunk batch.
type ChunkResult struct {
	ItemsChecked  int    `json:"itemsChecked"`
	ChunksCreated int    `json:"chunksCreated"`
	Errors        int    `json:"errors"`
	Status        string `json:"status"`
}

// chunkCandidate is a news_item row queued for chunking.
type chunkCandidate struct {
	id          uuid.UUID
	title       string
	contentHTML string
	contentText string
	contentHash string
}

// chunkRow is a chunk to insert, derived from splitting a news item.
type chunkRow struct {
	newsItemID uuid.UUID
	chunkIndex int
	heading    string
	chunkText  string
}

// buildItemChunks splits an item's HTML (or falls back to plain content_text,
// such as FantasyPros news items where content_html is NULL) into chunks.
func buildItemChunks(articleTitle, contentHTML, contentText string) []htmlx.Chunk {
	var chunks []htmlx.Chunk
	if contentHTML != "" {
		chunks = htmlx.SplitByHeadings(contentHTML, articleTitle)
	}
	if len(chunks) == 0 {
		cleanText := strings.TrimSpace(contentText)
		if cleanText == "" {
			return nil
		}
		prefix := strings.TrimSpace(articleTitle)
		fullText := cleanText
		if prefix != "" {
			fullText = prefix + " " + cleanText
		}
		chunks = htmlx.SplitLongChunks([]htmlx.Chunk{{Heading: "", Text: fullText, Prefix: prefix}})
	}
	return chunks
}

// ChunkBatch finds news items with content_html or content_text that haven't
// been chunked yet (or whose content_hash has changed since last chunking),
// splits them by heading boundaries, and inserts the resulting chunks into
// news_chunk (without embeddings — embeddings are added by the Embedder).
func (c *Chunker) ChunkBatch(ctx context.Context, limit int) (*ChunkResult, error) {
	ids, err := c.findCandidates(ctx, limit)
	if err != nil {
		return nil, err
	}

	result := &ChunkResult{Status: "ok"}

	var outcomes util.BatchErrors
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		created, err := c.chunkOne(ctx, id)
		outcomes.Record(err)
		if err != nil {
			slog.Warn("chunk item", "id", id, "err", err)
			result.Errors++
			continue
		}
		result.ItemsChecked++
		result.ChunksCreated += created
	}

	slog.Info("chunk batch complete", "items", result.ItemsChecked, "chunks", result.ChunksCreated, "errors", result.Errors)
	return result, outcomes.Err(ctx, "chunk items")
}

// chunkOne replaces the chunks of one item and returns how many it has now.
func (c *Chunker) chunkOne(ctx context.Context, id uuid.UUID) (int, error) {
	item, err := c.loadCandidate(ctx, id)
	if err != nil {
		return 0, err
	}
	chunks := buildItemChunks(item.title, item.contentHTML, item.contentText)
	chunkRows := make([]chunkRow, len(chunks))
	for i, ch := range chunks {
		chunkRows[i] = chunkRow{
			newsItemID: item.id,
			chunkIndex: i,
			heading:    ch.Heading,
			chunkText:  ch.Text,
		}
	}

	// Always record chunked_content_hash (even when len(chunkRows) == 0)
	// so empty/un-chunkable HTML like <div></div> does not loop forever
	// and starve the LIMIT batch.
	if err := c.replaceChunks(ctx, chunkRows, item.id, item.contentHash); err != nil {
		return 0, err
	}
	return len(chunkRows), nil
}

// findCandidates returns the ids of the items to chunk, newest first. The cursor
// is closed before any write transaction begins, so ChunkBatch never holds two
// pool connections at once.
func (c *Chunker) findCandidates(ctx context.Context, limit int) ([]uuid.UUID, error) {
	rows, err := c.pool.Query(ctx, `
		SELECT ni.id
		FROM news_item ni
		WHERE (
		    (ni.content_html IS NOT NULL AND ni.content_html != '')
		    OR (ni.content_text IS NOT NULL AND ni.content_text != '')
		  )
		  AND COALESCE(ni.is_news, true)
		  AND (
		    ni.chunked_content_hash IS NULL
		    OR ni.chunked_content_hash IS DISTINCT FROM COALESCE(ni.content_hash, '')
		  )
		ORDER BY ni.created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query items for chunking: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("read items for chunking: %w", err)
	}
	return ids, nil
}

// loadCandidate reads one item. Items are not loaded all at once because a
// stored page can take several MiB.
func (c *Chunker) loadCandidate(ctx context.Context, id uuid.UUID) (*chunkCandidate, error) {
	var title, contentHTML, contentText, contentHash *string
	if err := c.pool.QueryRow(ctx,
		"SELECT title, content_html, content_text, content_hash FROM news_item WHERE id = $1", id,
	).Scan(&title, &contentHTML, &contentText, &contentHash); err != nil {
		return nil, fmt.Errorf("query news item: %w", err)
	}
	return &chunkCandidate{
		id:          id,
		title:       util.StrOrEmpty(title),
		contentHTML: util.StrOrEmpty(contentHTML),
		contentText: util.StrOrEmpty(contentText),
		contentHash: util.StrOrEmpty(contentHash),
	}, nil
}

func (c *Chunker) replaceChunks(ctx context.Context, rows []chunkRow, newsItemID uuid.UUID, contentHash string) error {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			slog.Warn("rollback chunk tx", "err", rbErr)
		}
	}()

	_, err = tx.Exec(ctx, "DELETE FROM news_chunk WHERE news_item_id = $1", newsItemID)
	if err != nil {
		return fmt.Errorf("delete old chunks: %w", err)
	}

	for chunkRows := range slices.Chunk(rows, chunkInsertBatchSize) {
		var batch pgx.Batch
		for _, r := range chunkRows {
			batch.Queue(chunkInsertSQL, r.newsItemID, r.chunkIndex, r.heading, r.chunkText)
		}
		br := tx.SendBatch(ctx, &batch)
		for _, r := range chunkRows {
			if _, insertErr := br.Exec(); insertErr != nil {
				if closeErr := br.Close(); closeErr != nil {
					slog.Warn("close chunk insert batch after error", "err", closeErr)
				}
				return fmt.Errorf("insert chunk %d: %w", r.chunkIndex, insertErr)
			}
		}
		if closeErr := br.Close(); closeErr != nil {
			return fmt.Errorf("close chunk insert batch: %w", closeErr)
		}
	}

	_, err = tx.Exec(ctx, "UPDATE news_item SET chunked_content_hash = $1 WHERE id = $2", contentHash, newsItemID)
	if err != nil {
		return fmt.Errorf("update chunked_content_hash: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit chunk tx: %w", err)
	}
	committed = true
	return nil
}

// fetchChunkVectors loads the embedding vectors for an item's chunks as text,
// suitable for casting to vector in a similarity query.
func fetchChunkVectors(ctx context.Context, pool *db.Pool, itemID uuid.UUID) ([]string, error) {
	rows, err := pool.Query(ctx,
		"SELECT embedding::text FROM news_chunk WHERE news_item_id = $1 AND embedding IS NOT NULL",
		itemID)
	if err != nil {
		return nil, fmt.Errorf("query item chunk vectors: %w", err)
	}
	defer rows.Close()
	var vecs []string
	for rows.Next() {
		var v *string
		if err := rows.Scan(&v); err != nil {
			continue
		}
		if v != nil && *v != "" {
			vecs = append(vecs, *v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate item chunk vectors: %w", err)
	}
	return vecs, nil
}
