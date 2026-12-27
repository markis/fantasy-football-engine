package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mmcdole/gofeed/v2"

	"ff-engine/internal/db"
	"ff-engine/internal/htmlx"
	"ff-engine/internal/telemetry"
	"ff-engine/internal/util"
)

var errFeedHTTP = errors.New("feed HTTP error")

const (
	userAgent = "fantasy-football-engine/1.0"

	// maxFeedBytes caps how much of an RSS/Atom response body is read into
	// memory. Feeds are fetched 8-at-a-time, so without a cap a single huge
	// or hostile response balloons the daemon's heap.
	maxFeedBytes = 10 << 20 // 10 MiB
)

// RSSFetcher fetches and ingests RSS/Atom feeds into the database.
type RSSFetcher struct {
	pool      *db.Pool
	client    *http.Client
	evergreen []string // canonical-URL substrings whose items are de-flagged as stale/evergreen
}

// NewRSSFetcher creates a new RSS fetcher. evergreen is a list of canonical-URL
// substrings whose articles are evergreen aggregators (republished with a fresh
// pubDate but stale body); matching items are ingested with is_news=false,
// is_relevant=false so they never surface as current news.
//
// A feed's host must resolve to public addresses only. Feeds on a private
// network, such as a self-hosted RSS bridge, are refused.
func NewRSSFetcher(pool *db.Pool, evergreen []string) *RSSFetcher {
	return &RSSFetcher{
		pool:      pool,
		client:    telemetry.NewSafeHTTPClient(30*time.Second, nil),
		evergreen: evergreen,
	}
}

func (f *RSSFetcher) httpClient() *http.Client {
	if f.client != nil {
		return f.client
	}
	return telemetry.NewSafeHTTPClient(30*time.Second, nil)
}

// isEvergreen reports whether the item's canonical URL matches an evergreen
// blocklist pattern.
func (f *RSSFetcher) isEvergreen(canonicalURL string) bool {
	if canonicalURL == "" {
		return false
	}
	for _, p := range f.evergreen {
		if p != "" && strings.Contains(canonicalURL, p) {
			return true
		}
	}
	return false
}

// FetchResult is the result of fetching one feed.
type FetchResult struct {
	SourceID        string `json:"sourceId"`
	URL             string `json:"url"`
	ItemsFetched    int    `json:"itemsFetched"`
	ItemsNew        int    `json:"itemsNew"`
	ItemsUpdated    int    `json:"itemsUpdated"`
	ItemsSkippedOld int    `json:"itemsSkippedOld"`
	ItemsFailed     int    `json:"itemsFailed"`
	HTTPStatus      int    `json:"httpStatus"`
	Status          string `json:"status"`
}

// sourceLookup holds a source's id and conditional-request cache validators.
type sourceLookup struct {
	sourceID     uuid.UUID
	etag         *string
	lastModified *string
}

// lookupSource looks up a source's id and conditional-request cache
// validators by feed URL.
func (f *RSSFetcher) lookupSource(ctx context.Context, feedURL string) (sourceLookup, error) {
	var sl sourceLookup
	err := f.pool.QueryRow(ctx,
		"SELECT id, etag, last_modified FROM source WHERE url = $1", feedURL,
	).Scan(&sl.sourceID, &sl.etag, &sl.lastModified)
	if err != nil {
		return sl, fmt.Errorf("query source %s: %w", feedURL, err)
	}
	return sl, nil
}

// doConditionalFetch issues a GET request for the feed URL with conditional
// request headers (If-None-Match / If-Modified-Since) set when available.
func (f *RSSFetcher) doConditionalFetch(ctx context.Context, feedURL string, etag, lastModified *string) (*http.Response, error) {
	if _, err := telemetry.ValidateExternalURL(feedURL); err != nil {
		return nil, fmt.Errorf("validate feed URL: %w", err)
	}

	headers := map[string]string{"User-Agent": userAgent}
	if etag != nil && *etag != "" {
		headers["If-None-Match"] = *etag
	}
	if lastModified != nil && *lastModified != "" {
		headers["If-Modified-Since"] = *lastModified
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := telemetry.DoWithRetry(f.httpClient(), req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	return resp, nil
}

// readAndParseFeed reads the response body and parses it as an RSS/Atom
// feed, also returning the marshaled response headers and content type for
// raw-document storage.
func (f *RSSFetcher) readAndParseFeed(
	resp *http.Response,
) (string, *gofeed.Feed, []byte, string, error) {
	var (
		body        string
		feed        *gofeed.Feed
		headersJSON []byte
		contentType string
	)
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes))
	if err != nil {
		return "", nil, nil, "", fmt.Errorf("read body: %w", err)
	}
	body = string(bodyBytes)

	contentType = resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/rss+xml"
	}

	feed, err = gofeed.ParseString(body)
	if err != nil {
		return "", nil, nil, "", fmt.Errorf("parse feed: %w", err)
	}

	headersJSON, err = json.Marshal(resp.Header)
	if err != nil {
		slog.Warn("failed to marshal response headers", "err", err)
		headersJSON = []byte("{}")
	}
	return body, feed, headersJSON, contentType, nil
}

// storeRawDocument inserts the fetched raw feed document and returns its id.
func (f *RSSFetcher) storeRawDocument(
	ctx context.Context, sourceID uuid.UUID, feedURL string, statusCode int, headersJSON []byte, body, contentType string,
) (uuid.UUID, error) {
	var rawDocID uuid.UUID
	err := f.pool.QueryRow(ctx, `
		INSERT INTO raw_document (source_id, url, fetch_status, headers, body_text, content_type)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
	`, sourceID, feedURL, statusCode, headersJSON, body, contentType).Scan(&rawDocID)
	if err != nil {
		return rawDocID, fmt.Errorf("insert raw document for %s: %w", feedURL, err)
	}
	return rawDocID, nil
}

// processFeedEntries upserts each feed entry (skipping ones older than the
// max age cutoff) and tallies new/updated/skipped/failed counts into result. It
// returns an error if every entry it tried failed or ctx ended.
func (f *RSSFetcher) processFeedEntries(
	ctx context.Context, sourceID uuid.UUID, feed *gofeed.Feed, rawDocID uuid.UUID, maxAgeDays int, result *FetchResult,
) error {
	var cutoff time.Time
	if maxAgeDays > 0 {
		cutoff = time.Now().UTC().AddDate(0, 0, -maxAgeDays)
	}

	var outcomes util.BatchErrors
	for i := range feed.Items {
		item := &feed.Items[i]
		if ctx.Err() != nil {
			break
		}
		// Recency filter. Atom entries may have only an updated date.
		if published := resolvePublished(item); maxAgeDays > 0 && published != nil && published.Before(cutoff) {
			result.ItemsSkippedOld++
			continue
		}

		// Skip non-football sports articles at ingest so they never enter the pipeline.
		if isNonFootballSport(item.Title, item.Description) {
			continue
		}

		isNew, isUpdated, err := f.upsertNewsItem(ctx, sourceID, "rss", item, rawDocID)
		outcomes.Record(err)
		if err != nil {
			result.ItemsFailed++
			slog.Warn("upsert news item", "title", item.Title, "err", err)
			continue
		}
		if isNew {
			result.ItemsNew++
		} else if isUpdated {
			result.ItemsUpdated++
		}
	}
	return outcomes.Err(ctx, "store feed entries")
}

// Fetch fetches a single RSS feed, stores the raw document, and upserts news items.
func (f *RSSFetcher) Fetch(ctx context.Context, feedURL string, maxAgeDays int) (*FetchResult, error) {
	result := &FetchResult{URL: feedURL, Status: "ok"}

	src, err := f.lookupSource(ctx, feedURL)
	if err != nil {
		return nil, fmt.Errorf("source not found for URL %s: %w", feedURL, err)
	}
	sourceID, etag, lastModified := src.sourceID, src.etag, src.lastModified
	result.SourceID = sourceID.String()

	resp, err := f.doConditionalFetch(ctx, feedURL, etag, lastModified)
	if err != nil {
		result.Status = statusError
		return result, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		f.updateSourcePoll(ctx, sourceID, etag, lastModified)
		result.HTTPStatus = 304
		result.Status = "not_modified"
		slog.Info("rss not modified", "url", feedURL)
		return result, nil
	}

	if resp.StatusCode != http.StatusOK {
		result.Status = statusError
		result.HTTPStatus = resp.StatusCode
		return result, fmt.Errorf("%w (%d) for %s", errFeedHTTP, resp.StatusCode, feedURL)
	}
	result.HTTPStatus = resp.StatusCode

	body, feed, headersJSON, contentType, err := f.readAndParseFeed(resp)
	if err != nil {
		result.Status = statusError
		return result, err
	}
	result.ItemsFetched = len(feed.Items)

	rawDocID, err := f.storeRawDocument(ctx, sourceID, feedURL, resp.StatusCode, headersJSON, body, contentType)
	if err != nil {
		result.Status = statusError
		return result, fmt.Errorf("insert raw_document: %w", err)
	}

	storeErr := f.processFeedEntries(ctx, sourceID, feed, rawDocID, maxAgeDays, result)
	if storeErr != nil || result.ItemsFailed > 0 {
		// Keep the old validators. With the new ones the server would answer "not
		// modified" from now on and never offer the failed entries again.
		f.updateSourcePoll(ctx, sourceID, etag, lastModified)
		result.Status = statusPartial
		if storeErr != nil {
			result.Status = statusError
		}
		slog.Warn("rss feed not stored completely", "url", feedURL, "items", result.ItemsFetched, "failed", result.ItemsFailed)
		return result, storeErr
	}

	// Update source poll state
	newETag := resp.Header.Get("ETag")
	newLastModified := resp.Header.Get("Last-Modified")
	newETagPtr := &newETag
	if newETag == "" {
		newETagPtr = etag
	}
	newLMPtr := &newLastModified
	if newLastModified == "" {
		newLMPtr = lastModified
	}
	f.updateSourcePoll(ctx, sourceID, newETagPtr, newLMPtr)

	slog.Info("rss fetched", "url", feedURL, "items", result.ItemsFetched,
		"new", result.ItemsNew, "updated", result.ItemsUpdated)
	return result, nil
}

func (f *RSSFetcher) updateSourcePoll(ctx context.Context, sourceID uuid.UUID, etag, lastModified *string) {
	_, err := f.pool.Exec(ctx, `
		UPDATE source SET etag = $1, last_modified = $2,
			last_poll_at = now(), next_poll_at = now() + (poll_interval_sec || ' seconds')::interval
		WHERE id = $3
	`, etag, lastModified, sourceID)
	if err != nil {
		slog.Warn("update source poll", "err", err)
	}
}

// repeatedSlashesRe matches repeated slashes in a path, but not those of an address
// inside it, as web archives have.
var repeatedSlashesRe = regexp.MustCompile(`([^:/])/{2,}`)

// singleSlashes returns a link without repeated slashes in its path. Rotowire's feed
// has links such as https://www.rotowire.com//football/player/….
func singleSlashes(rawURL string) string {
	path := rawURL
	if end := strings.IndexAny(rawURL, "?#"); end >= 0 {
		path = rawURL[:end]
	}
	return repeatedSlashesRe.ReplaceAllString(path, "$1/") + rawURL[len(path):]
}

func canonicalizeURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	path := strings.TrimRight(parsed.Path, "/")
	if path == "" {
		path = "/"
	}
	scheme := parsed.Scheme
	if scheme == "" {
		scheme = "https"
	}
	canonical := singleSlashes(fmt.Sprintf("%s://%s%s", scheme, strings.ToLower(parsed.Host), path))
	if parsed.RawQuery != "" {
		return canonical + "?" + parsed.RawQuery
	}
	return canonical
}

// urlHash hashes the canonical form of rawURL. It returns "" when there is no
// URL; store that as NULL, so that such items do not seem to share a link.
func urlHash(rawURL string) string {
	c := canonicalizeURL(rawURL)
	if c == "" {
		return ""
	}
	h := sha256.Sum256([]byte(c))
	return hex.EncodeToString(h[:])
}

func contentHash(text string) string {
	if text == "" {
		return ""
	}
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

// normalizedItem holds a feed entry's fields after normalization, ready to
// be inserted or used to update an existing news item.
type normalizedItem struct {
	link         string
	guid         string
	title        string
	author       string
	contentHTML  string
	contentText  string
	summaryShort string
	cHash        string
	cURL         string
	cURLHash     string
	published    *time.Time
	// publishedInferred says that published is the fetch time, because the feed
	// carried no date. Without one the item would be invisible to every recency
	// filter.
	publishedInferred bool
	bodyStatus        string
	simhash           int64
}

// extractAuthor returns the name of the entry's first author.
func extractAuthor(item *gofeed.Item) string {
	if len(item.Authors) == 0 {
		return ""
	}
	return item.Authors[0].Name
}

// extractContentFields derives HTML content, a short plain-text summary, and
// plain-text content from a feed entry's content:encoded/description fields.
func extractContentFields(item *gofeed.Item) (string, string, string) {
	var contentHTML, summaryShort, contentText string
	// content:encoded (RSS 2.0) or Atom content
	if item.Content != "" {
		contentHTML = item.Content
	}
	if contentHTML == "" && item.Description != "" {
		contentHTML = item.Description
	}

	summaryShort = item.Description
	if summaryShort == "" && contentHTML != "" {
		summaryShort = htmlx.StripTags(contentHTML)
		if len(summaryShort) > 500 {
			summaryShort = util.TruncateRunes(summaryShort, 500)
		}
	}

	if contentHTML != "" && contentHTML != summaryShort {
		contentText = htmlx.StripTags(contentHTML)
	} else if summaryShort != "" {
		contentText = htmlx.StripTags(summaryShort)
	}
	return contentHTML, summaryShort, contentText
}

// resolvePublished picks the entry's published timestamp, falling back to
// its updated timestamp.
func resolvePublished(item *gofeed.Item) *time.Time {
	if !item.Published.IsZero() {
		t := item.Published.UTC()
		return &t
	}
	if !item.Updated.IsZero() {
		t := item.Updated.UTC()
		return &t
	}
	return nil
}

// normalizeFeedItem converts a raw feed entry into a normalizedItem with all
// derived fields (content, hashes, body status, simhash) computed.
func normalizeFeedItem(item *gofeed.Item) normalizedItem {
	link := singleSlashes(item.Link)
	guid := item.Link // as the feed has it, or the stored articles would look new
	if item.ID != "" {
		guid = item.ID
	}
	title := item.Title
	author := extractAuthor(item)

	contentHTML, summaryShort, contentText := extractContentFields(item)

	// Hash the text that is stored. The description alone can stay the same
	// while the article text grows, and then the item would not be re-chunked.
	cHash := contentHash(contentText)
	if cHash == "" {
		cHash = contentHash(contentHTML)
	}
	cURL := canonicalizeURL(link)
	cURLHash := urlHash(link)

	published := resolvePublished(item)

	// Body fetch status: RSS-only pipeline
	bodyStatus := statusSkipped
	if utf8.RuneCountInString(contentText) > 2000 {
		bodyStatus = statusFetched
	} else if link != "" {
		bodyStatus = "pending"
	}

	sh := SimhashCompute(contentText)
	if sh == 0 && summaryShort != "" {
		sh = SimhashCompute(summaryShort)
	}
	if sh == 0 {
		sh = SimhashCompute(title)
	}

	return normalizedItem{
		link: link, guid: guid, title: title, author: author,
		contentHTML: contentHTML, contentText: contentText, summaryShort: summaryShort,
		cHash: cHash, cURL: cURL, cURLHash: cURLHash, published: published,
		publishedInferred: published == nil, bodyStatus: bodyStatus, simhash: sh,
	}
}

// storedItemSQL reads the stored version of a feed entry. The entry holds a newer
// one if its title, description or date has changed, or if its text is no longer
// nearly the same: some feeds have the whole article, and update it silently. An
// older date means that the feed came from a cache with the version before.
const (
	storedItemSQL = `
		SELECT id, COALESCE(is_relevant, false),
		       (title IS DISTINCT FROM $3 OR summary_short IS DISTINCT FROM $4
		        OR published_at IS DISTINCT FROM COALESCE($5::timestamptz, published_at)
		        OR COALESCE(hamming_distance(simhash, $6) > $7, false))
		       AND (published_at_inferred OR COALESCE($5::timestamptz >= published_at, true))
		FROM news_item WHERE source_id = $1 AND `
	storedItemByIDSQL   = storedItemSQL + "external_id = $2"
	storedItemByLinkSQL = storedItemSQL + `canonical_url_hash = $2 AND title = $3
		  AND ($5::timestamptz IS NULL OR published_at = $5)
		ORDER BY created_at DESC LIMIT 1`
)

// findStoredItem looks up the stored article of a feed entry by the entry's GUID.
// A feed may change the format of its GUIDs, so an unknown one also finds an
// article with the same link, title and date. The link alone does not tell
// articles apart: Rotowire links all notes about a player to the player's page.
func (f *RSSFetcher) findStoredItem(ctx context.Context, sourceID uuid.UUID, n *normalizedItem) (*storedItem, error) {
	item, err := f.queryStoredItem(ctx, storedItemByIDSQL, sourceID, n.guid, n)
	if err != nil {
		return nil, fmt.Errorf("look up item by guid: %w", err)
	}
	if item == nil && n.cURLHash != "" {
		if item, err = f.queryStoredItem(ctx, storedItemByLinkSQL, sourceID, n.cURLHash, n); err != nil {
			return nil, fmt.Errorf("look up item by canonical url hash: %w", err)
		}
	}
	return item, nil
}

func (f *RSSFetcher) queryStoredItem(
	ctx context.Context, sql string, sourceID uuid.UUID, key string, n *normalizedItem,
) (*storedItem, error) {
	var item storedItem
	err := f.pool.QueryRow(ctx, sql, sourceID, key, n.title, n.summaryShort, n.published, n.simhash, simhashThreshold).
		Scan(&item.id, &item.relevant, &item.outdated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // no stored item is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("query news item: %w", err)
	}
	return &item, nil
}

// insertPublished returns the published_at to store for a new item, and whether
// it is the fetch time rather than the feed's date. An item without a date must
// still get one: every recency filter looks at it.
func insertPublished(n *normalizedItem) (*time.Time, bool) {
	if n.published != nil {
		return n.published, false
	}
	now := time.Now().UTC()
	return &now, true
}

// insertItem stores a feed entry as a new item. relevant says whether to show it
// among the relevant news before it is rated.
func (f *RSSFetcher) insertItem(
	ctx context.Context, w itemWriter, sourceID uuid.UUID, sourceType string, rawDocID uuid.UUID, n *normalizedItem, relevant bool,
) error {
	// Evergreen aggregator articles (republished with a fresh pubDate but stale
	// body — e.g. CBS's "training camp injuries tracker") must never surface as
	// current news. De-flag them at ingest.
	isNews, isRelevant := true, relevant
	if f.isEvergreen(n.cURL) {
		isNews, isRelevant = false, false
	}

	// A feed entry without a date still needs one, or no recency filter finds it.
	published, inferred := insertPublished(n)

	_, err := w.Exec(ctx, `
		INSERT INTO news_item
			(source_id, source_type, external_id, raw_document_id,
			 url, canonical_url, canonical_url_hash, title, author,
			 published_at, published_at_inferred, content_html, content_text, content_markdown, summary_short,
			 content_hash, simhash, fetched_at, body_fetch_status, is_news, is_relevant)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, now(), $18, $19, $20)
	`, sourceID, sourceType, n.guid, rawDocID,
		n.link, n.cURL, util.NilIfEmpty(&n.cURLHash), n.title, n.author,
		published, inferred, n.contentHTML, n.contentText, n.contentHTML, n.summaryShort,
		n.cHash, n.simhash, n.bodyStatus, isNews, isRelevant)
	if err != nil {
		return fmt.Errorf("insert news item: %w", err)
	}
	return nil
}

func (f *RSSFetcher) upsertNewsItem(
	ctx context.Context, sourceID uuid.UUID, sourceType string, item *gofeed.Item, rawDocID uuid.UUID,
) (bool, bool, error) {
	n := normalizeFeedItem(item)

	stored, err := f.findStoredItem(ctx, sourceID, &n)
	switch {
	case err != nil:
		return false, false, err
	case stored == nil:
		err = f.insertItem(ctx, f.pool, sourceID, sourceType, rawDocID, &n, false)
		return err == nil, false, err
	case stored.outdated && !f.isEvergreen(n.cURL):
		err = replaceItem(ctx, f.pool, stored.id, func(w itemWriter) error {
			return f.insertItem(ctx, w, sourceID, sourceType, rawDocID, &n, stored.relevant)
		})
		return false, err == nil, err
	default:
		return false, false, f.refreshItem(ctx, stored.id, rawDocID, &n)
	}
}

// refreshItem stores where an article was found last. Feeds change the links of
// their articles. An evergreen article is hidden again, also if it was stored
// before its pattern was configured.
func (f *RSSFetcher) refreshItem(ctx context.Context, id, rawDocID uuid.UUID, n *normalizedItem) error {
	if _, err := f.pool.Exec(ctx, `
		UPDATE news_item SET external_id = $1, url = $2, canonical_url = $3, canonical_url_hash = $4, author = $5,
			raw_document_id = $6, fetched_at = now()
		WHERE id = $7
	`, n.guid, n.link, n.cURL, util.NilIfEmpty(&n.cURLHash), n.author, rawDocID, id); err != nil {
		return fmt.Errorf("refresh news item %s: %w", id, err)
	}
	if !f.isEvergreen(n.cURL) {
		return nil
	}
	if _, err := f.pool.Exec(ctx,
		"UPDATE news_item SET is_news = false, is_relevant = false, news_story = NULL WHERE id = $1", id); err != nil {
		slog.Warn("de-flag evergreen item", "id", id, "err", err)
	}
	return nil
}
