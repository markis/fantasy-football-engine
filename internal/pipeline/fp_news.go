package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
	"ff-engine/internal/telemetry"
)

var errFPNewsHTTP = errors.New("FP news HTTP error")

// maxErrorBodyBytes caps how much of a non-200 response body is read for
// the error message — error paths must not become unbounded allocations.
const maxErrorBodyBytes = 64 << 10 // 64 KiB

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

	apiKey, err := config.ReadSecret(f.cfg.FantasyPros.APIKeySecret)
	if err != nil {
		return nil, fmt.Errorf("get FP API key: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fpNewsURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build FP news request: %w", err)
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Accept", "application/json")
	q := req.URL.Query()
	q.Add("limit", "500")
	req.URL.RawQuery = q.Encode()

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("FP news request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if readErr != nil {
			return nil, fmt.Errorf("%w (%d): read body failed: %w", errFPNewsHTTP, resp.StatusCode, readErr)
		}
		return nil, fmt.Errorf("%w (%d): %s", errFPNewsHTTP, resp.StatusCode, string(body))
	}

	var apiResp struct {
		Injuries []map[string]any `json:"injuries"`
		News     []map[string]any `json:"news"`
	}
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxFPNewsResponseBytes)).Decode(&apiResp); decodeErr != nil {
		return nil, fmt.Errorf("decode FP news: %w", decodeErr)
	}

	// Ensure source exists
	sourceID, err := f.ensureSource(ctx)
	if err != nil {
		return nil, err
	}

	items := apiResp.News
	for _, item := range items {
		f.upsertNews(ctx, sourceID, item)
		result.Ingested++
	}

	slog.Info("FP news fetched", "ingested", result.Ingested)
	return result, nil
}

func (f *FPNewsFetcher) ensureSource(ctx context.Context) (uuid.UUID, error) {
	var sourceID uuid.UUID
	err := f.pool.QueryRow(ctx, "SELECT id FROM source WHERE name = $1", fpNewsSourceName).Scan(&sourceID)
	if err == nil {
		return sourceID, nil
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

func (f *FPNewsFetcher) upsertNews(ctx context.Context, sourceID uuid.UUID, item map[string]any) {
	id := getStr(item, "id")
	if id == "" {
		return
	}

	title := getStr(item, "title")
	desc := getStr(item, "desc")
	impact := getStr(item, "impact")

	if isNonFootballSport(title, desc) {
		return
	}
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
		slog.Warn("query existing news item", "err", err)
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
				content_hash = $4, simhash = $5, published_at = COALESCE($6, published_at),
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
			slog.Warn("FP news update", "id", id, "err", err)
		}
		return
	}

	_, err := f.pool.Exec(ctx, `
		INSERT INTO news_item
			(source_id, source_type, external_id, title, summary_short, content_text,
			 content_hash, simhash, published_at, fetched_at, body_fetch_status)
		VALUES ($1, 'api', $2, $3, $4, $5, $6, $7, $8, now(), 'fetched')
	`, sourceID, id, title, desc, content, cHash, sh, published)
	if err != nil {
		slog.Warn("FP news upsert", "id", id, "err", err)
	}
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
