package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/net/html/charset"

	"ff-engine/internal/db"
	"ff-engine/internal/htmlx"
	"ff-engine/internal/telemetry"
	"ff-engine/internal/util"
)

var errSkippedHost = errors.New("pages of this host are not downloaded")

// BodyFetcher downloads full article bodies for news items.
type BodyFetcher struct {
	pool   *db.Pool
	client *http.Client
}

// NewBodyFetcher creates a new body fetcher.
func NewBodyFetcher(pool *db.Pool) *BodyFetcher {
	return &BodyFetcher{
		pool:   pool,
		client: telemetry.NewSafeHTTPClient(20*time.Second, checkBodyFetchURL),
	}
}

func (b *BodyFetcher) httpClient() *http.Client {
	if b.client != nil {
		return b.client
	}
	return telemetry.NewSafeHTTPClient(20*time.Second, checkBodyFetchURL)
}

func isSkippedHost(u *url.URL) bool {
	if u == nil {
		return false
	}
	return skippedHosts[strings.ToLower(u.Hostname())]
}

func checkBodyFetchURL(u *url.URL) error {
	if isSkippedHost(u) {
		return fmt.Errorf("%w: %s", errSkippedHost, u.Hostname())
	}
	return nil
}

const (
	maxBodyAttempts      = 3
	staleFetchingMinutes = 10
	stuckItemDays        = 7
	minBodyChars         = 200
	minRawBodyBytes      = 500
	bodyUserAgent        = "Mozilla/5.0 (X11; Linux x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"

	// maxBodyFetchBytes caps how much of an article page is read into
	// memory; anything larger can't be a usable article body.
	maxBodyFetchBytes = 5 << 20 // 5 MiB
)

// skippedHosts are sites whose articles keep the text of the feed. ESPN refuses
// bots. Rotowire's feed holds the whole note, and links to the player's profile.
var skippedHosts = map[string]bool{
	"www.espn.com":     true,
	"www.rotowire.com": true,
}

// errBodyUnavailable is a failure that may be gone on the next try.
var errBodyUnavailable = errors.New("article could not be fetched or stored")

type bodyFetchOutcome int

const (
	bodyOutcomeFetched bodyFetchOutcome = iota
	bodyOutcomeRetry
	bodyOutcomePermanent
)

// BodyFetchResult is the result of a body fetch batch.
type BodyFetchResult struct {
	Checked int    `json:"checked"`
	Fetched int    `json:"fetched"`
	Skipped int    `json:"skipped"`
	Status  string `json:"status"`
}

// pendingItem is a news_item row awaiting a full-body fetch.
type pendingItem struct {
	id      uuid.UUID
	url     string
	title   string
	summary string
	content string
}

// classifyBodyHTTPStatus maps an HTTP response status code to a body-fetch
// outcome: 200 OK proceeds, 408/429/5xx are transient retries, and 4xx/other
// non-200 responses are treated as permanent failures.
func classifyBodyHTTPStatus(statusCode int) bodyFetchOutcome {
	switch {
	case statusCode == http.StatusOK:
		return bodyOutcomeFetched
	case statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusRequestTimeout ||
		statusCode >= http.StatusInternalServerError:
		return bodyOutcomeRetry
	default:
		return bodyOutcomePermanent
	}
}

// classifyBodyFetchError maps a failed request to a body-fetch outcome. A URL
// that the HTTP client refuses to follow is refused again on the next try;
// anything else is a network failure.
func classifyBodyFetchError(err error) bodyFetchOutcome {
	for _, refused := range []error{
		errSkippedHost, telemetry.ErrBlockedAddress, telemetry.ErrDisallowedScheme,
		telemetry.ErrMissingHost, telemetry.ErrTooManyRedirects,
	} {
		if errors.Is(err, refused) {
			return bodyOutcomePermanent
		}
	}
	return bodyOutcomeRetry
}

// isHTMLContentType reports whether the HTTP Content-Type header indicates an
// HTML or text document suitable for article body extraction.
func isHTMLContentType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(ct, "text/") || strings.HasPrefix(ct, "application/xhtml")
}

// shouldSkipBody reports whether a failed body fetch should transition
// permanently to 'skipped' rather than returning to 'pending' for retry.
func shouldSkipBody(outcome bodyFetchOutcome, attempts int) bool {
	return outcome == bodyOutcomePermanent || attempts >= maxBodyAttempts
}

// releaseStuckItems returns items that an interrupted run left in 'fetching' to
// the queue. Items with no attempts left become 'skipped' instead, also when
// they are 'pending': loadPendingItems never selects them again, and facts and
// stories wait for a final status. Pending items older than stuckItemDays stay
// as they are, because releasing them all would queue months of news for the LLM.
func (b *BodyFetcher) releaseStuckItems(ctx context.Context) {
	if _, err := b.pool.Exec(ctx, `
		UPDATE news_item
		SET body_fetch_status = CASE WHEN body_fetch_attempts >= $1 THEN 'skipped' ELSE 'pending' END
		WHERE (body_fetch_status = 'fetching' AND body_fetched_at < now() - make_interval(mins => $2))
		   OR (body_fetch_status = 'pending' AND body_fetch_attempts >= $1
		       AND created_at > now() - make_interval(days => $3))
	`, maxBodyAttempts, staleFetchingMinutes, stuckItemDays); err != nil {
		slog.Warn("release stuck items", "err", err)
	}
}

// FetchBatch fetches bodies for pending items.
func (b *BodyFetcher) FetchBatch(ctx context.Context, limit int) (*BodyFetchResult, error) {
	b.releaseStuckItems(ctx)

	items, err := b.loadPendingItems(ctx, limit)
	if err != nil {
		return nil, err
	}

	result := &BodyFetchResult{Checked: len(items), Status: "ok"}

	var outcomes util.BatchErrors
	for i := range items {
		if ctx.Err() != nil {
			break
		}
		item := &items[i]
		// Claim the row atomically and retrieve the incremented attempt count.
		var attempts int
		if claimErr := b.pool.QueryRow(ctx, `
			UPDATE news_item SET body_fetch_status = 'fetching',
				body_fetch_attempts = body_fetch_attempts + 1, body_fetched_at = now()
			WHERE id = $1 AND body_fetch_status = 'pending'
			RETURNING body_fetch_attempts
		`, item.id).Scan(&attempts); claimErr != nil {
			// Without a row, another run has claimed the item in the meantime.
			if !errors.Is(claimErr, pgx.ErrNoRows) {
				slog.Warn("mark fetching", "id", item.id, "err", claimErr)
				outcomes.Record(fmt.Errorf("claim item: %w", claimErr))
			}
			continue
		}

		outcome := b.processItem(ctx, item)
		if outcome == bodyOutcomeRetry {
			outcomes.Record(errBodyUnavailable)
		} else if mayRequest(item.url) {
			outcomes.Record(nil) // stored, or the site works and only this article is unusable
		}
		switch {
		case outcome == bodyOutcomeFetched:
			result.Fetched++
		case shouldSkipBody(outcome, attempts):
			if _, execErr := b.pool.Exec(ctx,
				"UPDATE news_item SET body_fetch_status = 'skipped', body_fetched_at = now() WHERE id = $1",
				item.id); execErr != nil {
				slog.Warn("mark skipped", "id", item.id, "err", execErr)
			}
			result.Skipped++
		default:
			// Transient failure with attempts remaining: return to pending.
			if _, execErr := b.pool.Exec(ctx,
				"UPDATE news_item SET body_fetch_status = 'pending', body_fetched_at = now() WHERE id = $1",
				item.id); execErr != nil {
				slog.Warn("mark pending for retry", "id", item.id, "err", execErr)
			}
		}
	}

	slog.Info("body fetch complete", "checked", result.Checked, "fetched", result.Fetched, "skipped", result.Skipped)
	return result, outcomes.Err(ctx, "fetch bodies")
}

func (b *BodyFetcher) loadPendingItems(ctx context.Context, limit int) ([]pendingItem, error) {
	rows, err := b.pool.Query(ctx, `
		SELECT id, url, title, summary_short, content_text
		FROM news_item
		WHERE body_fetch_status = 'pending'
		  AND url IS NOT NULL AND url != ''
		  AND body_fetch_attempts < $1
		ORDER BY published_at DESC NULLS LAST, created_at DESC
		LIMIT $2
	`, maxBodyAttempts, limit)
	if err != nil {
		return nil, fmt.Errorf("query pending bodies: %w", err)
	}
	defer rows.Close()

	var items []pendingItem
	for rows.Next() {
		var it pendingItem
		var urlStr, title, summary, content *string
		if err := rows.Scan(&it.id, &urlStr, &title, &summary, &content); err != nil {
			return nil, fmt.Errorf("scan pending body row: %w", err)
		}
		if urlStr != nil {
			it.url = *urlStr
		}
		if title != nil {
			it.title = *title
		}
		if summary != nil {
			it.summary = *summary
		}
		if content != nil {
			it.content = *content
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending bodies: %w", err)
	}
	return items, nil
}

// mayRequest reports whether an article may be requested at all: its URL is not
// an internal one, and its site is not one of the skipped hosts.
func mayRequest(rawURL string) bool {
	parsed, err := telemetry.ValidateExternalURL(rawURL)
	return err == nil && !isSkippedHost(parsed)
}

// fetchArticleHTML downloads raw HTML for a single URL, distinguishing
// transient HTTP/network failures from permanent ones (4xx, skipped hosts,
// non-HTML Content-Type, or stub bodies).
func (b *BodyFetcher) fetchArticleHTML(ctx context.Context, rawURL string) (string, bodyFetchOutcome) {
	if !mayRequest(rawURL) {
		return "", bodyOutcomePermanent
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return "", bodyOutcomePermanent
	}
	req.Header.Set("User-Agent", bodyUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := telemetry.DoWithRetry(b.httpClient(), req)
	if err != nil {
		// The error quotes the last redirect target, which can be megabytes long.
		slog.Warn("fetch body", "url", util.TruncateRunes(rawURL, 300), "err", util.TruncateRunes(err.Error(), 1000))
		return "", classifyBodyFetchError(err)
	}
	defer resp.Body.Close()

	if statusOutcome := classifyBodyHTTPStatus(resp.StatusCode); statusOutcome != bodyOutcomeFetched {
		slog.Warn("fetch body", "url", util.TruncateRunes(rawURL, 300), "status", resp.StatusCode)
		return "", statusOutcome
	}

	if !isHTMLContentType(resp.Header.Get("Content-Type")) {
		return "", bodyOutcomePermanent
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyFetchBytes))
	if err != nil {
		slog.Warn("read body", "url", util.TruncateRunes(rawURL, 300), "err", err)
		return "", bodyOutcomeRetry
	}
	if len(bodyBytes) < minRawBodyBytes {
		return "", bodyOutcomePermanent
	}
	return decodePage(bodyBytes, resp.Header.Get("Content-Type")), bodyOutcomeFetched
}

// decodePage returns a page as valid UTF-8, the only encoding that the database
// accepts. Some sites still serve windows-1252.
func decodePage(page []byte, contentType string) string {
	if utf8.Valid(page) {
		return string(page)
	}
	enc, _, _ := charset.DetermineEncoding(page, contentType)
	if decoded, err := enc.NewDecoder().Bytes(page); err == nil {
		page = decoded
	}
	return strings.ToValidUTF8(string(page), "\uFFFD")
}

func (b *BodyFetcher) processItem(ctx context.Context, item *pendingItem) bodyFetchOutcome {
	htmlStr, outcome := b.fetchArticleHTML(ctx, item.url)
	if outcome != bodyOutcomeFetched {
		return outcome
	}

	contentText := htmlx.ExtractText(htmlStr)
	if utf8.RuneCountInString(contentText) < minBodyChars {
		return bodyOutcomePermanent
	}

	// Only overwrite content if the newly fetched body is longer than what
	// we already have — but the status update must still happen, or the row
	// is left stuck at 'fetching' until the staleness reset kicks it back.
	if utf8.RuneCountInString(contentText) <= utf8.RuneCountInString(item.content) {
		_, execErr := b.pool.Exec(ctx,
			"UPDATE news_item SET body_fetch_status = 'fetched', body_fetched_at = now() WHERE id = $1",
			item.id)
		if execErr != nil {
			slog.Warn("mark fetched", "id", item.id, "err", execErr)
			return bodyOutcomeRetry
		}
		return bodyOutcomeFetched
	}

	h := sha256.Sum256([]byte(contentText))
	cHash := hex.EncodeToString(h[:])

	contentHTML := htmlx.ExtractMainHTML(htmlStr)

	// Queue an item that gave no facts or no story from the old text again.
	_, err := b.pool.Exec(ctx, `
		UPDATE news_item SET
			content_text = $1, content_html = $2, content_hash = $3,
			body_fetch_status = 'fetched', body_fetched_at = now(),
			facts_extracted_at = NULL,
			news_story_generated_at = CASE WHEN news_story IS NOT NULL THEN news_story_generated_at END,
			news_story_model = CASE WHEN news_story IS NOT NULL THEN news_story_model END
		WHERE id = $4
	`, contentText, contentHTML, cHash, item.id)
	if err != nil {
		slog.Warn("store fetched body", "id", item.id, "err", err)
		return bodyOutcomeRetry
	}
	return bodyOutcomeFetched
}
