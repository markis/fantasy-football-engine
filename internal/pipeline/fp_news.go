package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/fantasypros"
	"ff-engine/internal/telemetry"
	"ff-engine/internal/util"
)

var errFPNewsHTTP = errors.New("FP news HTTP error")

// maxFPNewsResponseBytes caps how much of a 200 OK FantasyPros news JSON
// response body is decoded into memory. It is a var so tests can lower it.
var maxFPNewsResponseBytes int64 = 16 << 20 // 16 MiB

// FPNewsFetcher fetches FantasyPros player news via API.
type FPNewsFetcher struct {
	pool   *db.Pool
	cfg    *config.Config
	client *http.Client
}

// NewFPNewsFetcher creates a new FantasyPros news fetcher.
func NewFPNewsFetcher(pool *db.Pool, cfg *config.Config) *FPNewsFetcher {
	return &FPNewsFetcher{
		pool:   pool,
		cfg:    cfg,
		client: telemetry.NewHTTPClient(20 * time.Second),
	}
}

const fpNewsSourceName = "FantasyPros Player News"

// fpNewsURL is a var (not a const) so tests can point it at a stub server.
var fpNewsURL = "https://api.fantasypros.com/public/v2/json/nfl/news"

// FPNewsResult is the result of a FantasyPros news fetch.
type FPNewsResult struct {
	Ingested int    `json:"ingested"`
	Status   string `json:"status"`
}

// Fetch fetches the latest FantasyPros player news.
func (f *FPNewsFetcher) Fetch(ctx context.Context) (*FPNewsResult, error) {
	result := &FPNewsResult{Status: "ok"}

	items, err := f.fetchNotes(ctx)
	if err != nil {
		return nil, err
	}

	// Ensure source exists
	sourceID, err := f.ensureSource(ctx)
	if err != nil {
		return nil, err
	}

	var outcomes util.BatchErrors
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		id := getStr(item, "id")
		if id == "" || isNonFootballSport(getStr(item, "title"), getStr(item, "desc")) {
			continue
		}
		err := f.upsertNews(ctx, sourceID, id, item)
		outcomes.Record(err)
		if err != nil {
			slog.Warn("store FP news", "id", id, "err", err)
			continue
		}
		result.Ingested++
	}

	slog.Info("FP news fetched", "ingested", result.Ingested)
	return result, outcomes.Err(ctx, "store FP news")
}

// fetchNotes downloads the latest player notes.
func (f *FPNewsFetcher) fetchNotes(ctx context.Context) ([]map[string]any, error) {
	var apiResp struct {
		News []map[string]any `json:"news"`
	}
	if err := fantasypros.GetJSON(ctx, f.client, &fantasypros.Request{
		URL:          fpNewsURL,
		APIKeySecret: f.cfg.FantasyPros.APIKeySecret,
		MaxBytes:     maxFPNewsResponseBytes,
		HTTPErr:      errFPNewsHTTP,
		Name:         "FP news",
	}, &apiResp); err != nil {
		return nil, err
	}
	return apiResp.News, nil
}

func (f *FPNewsFetcher) ensureSource(ctx context.Context) (uuid.UUID, error) {
	var sourceID uuid.UUID
	err := f.pool.QueryRow(ctx, "SELECT id FROM source WHERE name = $1", fpNewsSourceName).Scan(&sourceID)
	if err == nil {
		return sourceID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("query FP news source: %w", err)
	}
	err = f.pool.QueryRow(ctx, `
		INSERT INTO source (name, type, url, fetch_method, poll_interval_sec, is_active)
		VALUES ($1, 'api', $2, 'http', 3600, true) RETURNING id
	`, fpNewsSourceName, fpNewsURL).Scan(&sourceID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert FP news source: %w", err)
	}
	return sourceID, nil
}

func (f *FPNewsFetcher) upsertNews(ctx context.Context, sourceID uuid.UUID, id string, item map[string]any) error {
	title := getStr(item, "title")
	desc := getStr(item, "desc")
	impact := getStr(item, "impact")
	created := getStr(item, "created")

	// Content: desc + impact
	content := desc
	if impact != "" {
		content = desc + "\n\n" + impact
	}

	// Published at
	var published *time.Time
	if created != "" {
		if t, err := time.Parse("2006-01-02 15:04:05", created); err == nil {
			t = t.UTC()
			published = &t
		}
	}

	cHash := contentHash(content)
	sh := SimhashCompute(content)

	// Check existing
	var existingID *uuid.UUID
	if err := f.pool.QueryRow(ctx,
		"SELECT id FROM news_item WHERE source_id = $1 AND external_id = $2",
		sourceID, id).Scan(&existingID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("query existing news item: %w", err)
	}

	// is_relevant/is_news/quality_score are deliberately left unset here (as
	// the RSS path in fetch.go also does): leaving quality_score NULL keeps
	// FantasyPros items in the same Enricher/DedupChecker work queue as
	// every other source, so they get real relevance classification and
	// entity/topic extraction instead of a blanket, always-relevant default.
	if existingID != nil {
		// FantasyPros adds to a note after publishing it. When the text changed,
		// an item that gave no facts or no story from the old text is queued again.
		_, err := f.pool.Exec(ctx, `
			UPDATE news_item SET title = $1, summary_short = $2, content_text = $3,
				content_hash = $4, simhash = $5, published_at = COALESCE($6, published_at, now()),
				published_at_inferred = CASE WHEN $6 IS NULL THEN published_at_inferred ELSE false END,
				body_fetch_status = 'fetched', fetched_at = now(),
				facts_extracted_at = CASE
					WHEN content_hash IS NOT DISTINCT FROM $4 THEN facts_extracted_at END,
				news_story_generated_at = CASE
					WHEN news_story IS NOT NULL OR content_hash IS NOT DISTINCT FROM $4 THEN news_story_generated_at END,
				news_story_model = CASE
					WHEN news_story IS NOT NULL OR content_hash IS NOT DISTINCT FROM $4 THEN news_story_model END
			WHERE id = $7
		`, title, desc, content, cHash, sh, published, *existingID)
		if err != nil {
			return fmt.Errorf("update news item: %w", err)
		}
		return nil
	}

	_, err := f.pool.Exec(ctx, `
		INSERT INTO news_item
			(source_id, source_type, external_id, title, summary_short, content_text,
			 content_hash, simhash, published_at, published_at_inferred, fetched_at, body_fetch_status)
		VALUES ($1, 'api', $2, $3, $4, $5, $6, $7, COALESCE($8, now()), $8 IS NULL, now(), 'fetched')
	`, sourceID, id, title, desc, content, cHash, sh, published)
	if err != nil {
		return fmt.Errorf("insert news item: %w", err)
	}
	return nil
}

func getStr(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}
