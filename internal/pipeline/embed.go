package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"
	"golang.org/x/sync/errgroup"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/util"
)

const (
	defaultEmbedBatchSize   = 32
	updateChunkEmbeddingSQL = "UPDATE news_chunk SET embedding = $1 WHERE id = $2"
)

// Embedder generates and stores embeddings for news chunks.
type Embedder struct {
	pool           *db.Pool
	embedClient    *embed.Client
	batchSize      int
	maxConcurrency int
}

// NewEmbedder creates a new embedder. batchSize is the number of chunks sent
// per EmbedBatch HTTP call (defaults to 32); maxConcurrency caps in-flight
// batch requests.
func NewEmbedder(pool *db.Pool, embedClient *embed.Client, batchSize, maxConcurrency int) *Embedder {
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 8
	}
	return &Embedder{pool: pool, embedClient: embedClient, batchSize: batchSize, maxConcurrency: maxConcurrency}
}

// EmbedResult is the result of embedding chunks in batch.
type EmbedResult struct {
	Embedded int    `json:"embedded"`
	Errors   int    `json:"errors"`
	Total    int    `json:"total"`
	Status   string `json:"status"`
}

type chunkItem struct {
	id   uuid.UUID
	text string
}

// EmbedChunkBatch embeds news_chunk rows that lack embeddings in batches of
// e.batchSize, calling EmbedBatch for each slice and persisting the resulting
// vectors via pgx.Batch.
func (e *Embedder) EmbedChunkBatch(ctx context.Context, limit int) (*EmbedResult, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id, chunk_text FROM news_chunk
		WHERE embedding IS NULL
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query chunks for embedding: %w", err)
	}
	defer rows.Close()

	var items []chunkItem
	for rows.Next() {
		var it chunkItem
		if err := rows.Scan(&it.id, &it.text); err != nil {
			return nil, fmt.Errorf("scan chunk: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunks for embedding: %w", err)
	}

	result := &EmbedResult{Status: "ok", Total: len(items)}
	if len(items) == 0 {
		slog.Info("chunk embed batch complete", "embedded", 0, "errors", 0)
		return result, nil
	}

	batchSize := e.batchSize
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}

	var mu sync.Mutex
	var outcomes util.BatchErrors
	var g errgroup.Group
	g.SetLimit(e.maxConcurrency)

	for chunkSlice := range slices.Chunk(items, batchSize) {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			embedded, err := e.embedAndStoreSlice(ctx, chunkSlice)
			mu.Lock()
			defer mu.Unlock()
			result.Embedded += embedded
			result.Errors += len(chunkSlice) - embedded
			if embedded > 0 {
				err = nil
			}
			outcomes.Record(err)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("chunk embed batch: %w", err)
	}

	slog.Info("chunk embed batch complete", "embedded", result.Embedded, "errors", result.Errors)
	return result, outcomes.Err(ctx, "embed chunks")
}

// embedAndStoreSlice embeds a slice of chunks and stores the vectors. It
// returns how many chunks were stored and one of the errors if some were not.
func (e *Embedder) embedAndStoreSlice(ctx context.Context, chunkSlice []chunkItem) (int, error) {
	embedded, vecs, embedErr := e.embedSlice(ctx, chunkSlice)
	stored, storeErr := e.storeEmbeddings(ctx, embedded, vecs)
	if storeErr != nil {
		return stored, storeErr
	}
	return stored, embedErr
}

// embedSlice embeds chunkSlice in a single EmbedBatch HTTP call. That call
// fails as a whole, so when it does the chunks are embedded one at a time and a
// chunk the server cannot embed only loses itself; an outage ends this early. It
// returns the chunks that were embedded along with their vectors, and the last
// error if some were not.
func (e *Embedder) embedSlice(ctx context.Context, chunkSlice []chunkItem) ([]chunkItem, [][]float32, error) {
	texts := make([]string, len(chunkSlice))
	for i, it := range chunkSlice {
		texts[i] = it.text
	}

	vecs, err := e.embedClient.EmbedBatch(ctx, texts)
	if err == nil {
		return chunkSlice, vecs, nil
	}
	slog.Warn("embed chunk batch failed; embedding its chunks one at a time", "count", len(chunkSlice), "err", err)

	embedded := make([]chunkItem, 0, len(chunkSlice))
	vecs = make([][]float32, 0, len(chunkSlice))
	var lastErr error
	// One request that finds the server unavailable can be the fault of its text,
	// which may crash the server. After two in a row it is an outage, in which the
	// remaining chunks would each wait for their retries in vain.
	unavailable := errors.Is(err, embed.ErrUnavailable)
	for _, it := range chunkSlice {
		if ctx.Err() != nil {
			return embedded, vecs, err
		}
		vec, embedErr := e.embedClient.Embed(ctx, it.text)
		if embedErr != nil {
			lastErr = embedErr
			slog.Warn("embed chunk error", "id", it.id, "err", embedErr)
			wasUnavailable := unavailable
			unavailable = errors.Is(embedErr, embed.ErrUnavailable)
			if wasUnavailable && unavailable {
				break
			}
			continue
		}
		unavailable = false
		embedded = append(embedded, it)
		vecs = append(vecs, vec)
	}
	return embedded, vecs, lastErr
}

// storeEmbeddings writes the vector of each chunk to Postgres and returns how
// many were stored, and the last error if some were not. Postgres runs a batch as a single transaction, so when one
// update fails none is kept, and the updates are run again one at a time.
func (e *Embedder) storeEmbeddings(ctx context.Context, chunks []chunkItem, vecs [][]float32) (int, error) {
	if len(chunks) == 0 {
		return 0, nil
	}
	batch := queueEmbeddings(chunks, vecs)
	batchErr := e.pool.SendBatch(ctx, batch).Close()
	if batchErr == nil {
		return len(chunks), nil
	}

	slog.Warn("store chunk embeddings failed; storing them one at a time", "count", len(chunks), "err", batchErr)
	stored := 0
	var lastErr error
	for i, q := range batch.QueuedQueries {
		if _, err := e.pool.Exec(ctx, q.SQL, q.Arguments...); err != nil {
			slog.Warn("store chunk embedding", "id", chunks[i].id, "err", err)
			lastErr = fmt.Errorf("store chunk embedding: %w", err)
			continue
		}
		stored++
	}
	return stored, lastErr
}

// queueEmbeddings queues one update per chunk, where vecs[i] belongs to
// chunks[i].
func queueEmbeddings(chunks []chunkItem, vecs [][]float32) *pgx.Batch {
	batch := &pgx.Batch{}
	for i, it := range chunks {
		batch.Queue(updateChunkEmbeddingSQL, pgvector.NewVector(vecs[i]), it.id)
	}
	return batch
}
