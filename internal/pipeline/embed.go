package pipeline

import (
	"context"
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
	var g errgroup.Group
	g.SetLimit(e.maxConcurrency)

	for chunkSlice := range slices.Chunk(items, batchSize) {
		g.Go(func() error {
			embedded, errs := e.embedAndStoreSlice(ctx, chunkSlice)
			mu.Lock()
			result.Embedded += embedded
			result.Errors += errs
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("chunk embed batch: %w", err)
	}

	slog.Info("chunk embed batch complete", "embedded", result.Embedded, "errors", result.Errors)
	return result, nil
}

// embedAndStoreSlice embeds a slice of chunks and stores the vectors. It
// returns how many chunks were stored and how many failed.
func (e *Embedder) embedAndStoreSlice(ctx context.Context, chunkSlice []chunkItem) (int, int) {
	embedded, vecs := e.embedSlice(ctx, chunkSlice)
	stored := e.storeEmbeddings(ctx, embedded, vecs)
	return stored, len(chunkSlice) - stored
}

// embedSlice embeds chunkSlice in a single EmbedBatch HTTP call. That call
// fails as a whole, so when it does the chunks are embedded one at a time and a
// chunk the server cannot embed only loses itself. It returns the chunks that
// were embedded along with their vectors.
func (e *Embedder) embedSlice(ctx context.Context, chunkSlice []chunkItem) ([]chunkItem, [][]float32) {
	texts := make([]string, len(chunkSlice))
	for i, it := range chunkSlice {
		texts[i] = it.text
	}

	vecs, err := e.embedClient.EmbedBatch(ctx, texts)
	if err == nil && len(vecs) == len(chunkSlice) {
		return chunkSlice, vecs
	}
	slog.Warn("embed chunk batch failed; embedding its chunks one at a time",
		"count", len(chunkSlice), "got", len(vecs), "err", err)

	embedded := make([]chunkItem, 0, len(chunkSlice))
	vecs = make([][]float32, 0, len(chunkSlice))
	for _, it := range chunkSlice {
		vec, embedErr := e.embedClient.Embed(ctx, it.text)
		if embedErr != nil {
			slog.Warn("embed chunk error", "id", it.id, "err", embedErr)
			continue
		}
		embedded = append(embedded, it)
		vecs = append(vecs, vec)
	}
	return embedded, vecs
}

// storeEmbeddings writes the vector of each chunk to Postgres and returns how
// many were stored. Postgres runs a batch as a single transaction, so when one
// update fails none is kept, and the updates are run again one at a time.
func (e *Embedder) storeEmbeddings(ctx context.Context, chunks []chunkItem, vecs [][]float32) int {
	if len(chunks) == 0 {
		return 0
	}
	batch := queueEmbeddings(chunks, vecs)
	batchErr := e.pool.SendBatch(ctx, batch).Close()
	if batchErr == nil {
		return len(chunks)
	}

	slog.Warn("store chunk embeddings failed; storing them one at a time", "count", len(chunks), "err", batchErr)
	stored := 0
	for i, q := range batch.QueuedQueries {
		if _, err := e.pool.Exec(ctx, q.SQL, q.Arguments...); err != nil {
			slog.Warn("store chunk embedding", "id", chunks[i].id, "err", err)
			continue
		}
		stored++
	}
	return stored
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
