package pipeline

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/telemetry"
)

const (
	rssFeedURL  = "https://feeds.test/nfl.xml"
	rssSourceID = "00000000-0000-0000-0000-000000000051"
	rssRawID    = "00000000-0000-0000-0000-0000000000d1"
	rssItemID   = "00000000-0000-0000-0000-0000000000e1"
)

var (
	rssSourceReply = scriptedReply{
		match: "SELECT id, etag, last_modified FROM source",
		rows:  [][]string{{rssSourceID, `"v1"`, "Mon, 01 Jan 2026 00:00:00 GMT"}},
	}
	rssRawReply    = scriptedReply{match: "INSERT INTO raw_document", rows: [][]string{{rssRawID}}}
	rssLengthReply = scriptedReply{match: "SELECT COALESCE(length(content_text), 0)", rows: [][]string{{"5000"}}}
)

// rssItem renders a feed entry published at the given time.
func rssItem(guid, title, description string, published time.Time) string {
	return fmt.Sprintf(`<item><guid>%s</guid><link>https://news.test/%s</link><title>%s</title>
		<description>%s</description><pubDate>%s</pubDate></item>`,
		guid, guid, title, description, published.UTC().Format(time.RFC1123Z))
}

func rssFeed(items ...string) string {
	return `<?xml version="1.0"?><rss version="2.0"><channel><title>NFL</title>` + strings.Join(items, "") + `</channel></rss>`
}

// feedClient answers every request the same way and records the last one.
func feedClient(status int, header http.Header, body string, seen **http.Request) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		*seen = req
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
}

func TestRSSFetch_IngestsNewItemsOnly(t *testing.T) {
	t.Parallel()
	recent := time.Now().Add(-time.Hour)
	pool, pg := newScriptedPostgres(t, rssSourceReply, rssRawReply,
		scriptedReply{match: "AND external_id = 'known'", rows: [][]string{{rssItemID}}},
		rssLengthReply,
	)
	body := rssFeed(
		rssItem("fresh", "Back signs", "He signed today.", recent),
		rssItem("known", "Back practices", "He practiced.", recent),
		rssItem("stale", "Old story", "Long ago.", recent.AddDate(0, 0, -30)),
		rssItem("other", "MLB scores", "Baseball results.", recent),
	)
	var req *http.Request
	header := http.Header{"Etag": {`"v2"`}, "Content-Type": {"text/xml"}}
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, header, body, &req)}

	result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7)
	want := FetchResult{
		SourceID: rssSourceID, URL: rssFeedURL, ItemsFetched: 4, ItemsNew: 1, ItemsUpdated: 1, ItemsSkippedOld: 1,
		HTTPStatus: http.StatusOK, Status: "ok",
	}
	if err != nil || *result != want {
		t.Fatalf("Fetch() = %+v, %v, want %+v", result, err, want)
	}
	if req.Header.Get("If-None-Match") != `"v1"` || req.Header.Get("If-Modified-Since") == "" || req.Header.Get("User-Agent") != userAgent {
		t.Errorf("request headers = %v, want the stored validators", req.Header)
	}
	pg.wantOne(t, "INSERT INTO raw_document", rssSourceID, "'text/xml'", "Back signs")
	pg.wantOne(t, "INSERT INTO news_item", "'fresh'", rssRawID, "'He signed today.'", "'t' , 'f' )")
	pg.wantOne(t, "UPDATE news_item SET", "'Back practices'", rssItemID)
	pg.wantNone(t, "INSERT INTO news_item", "'stale'")
	pg.wantNone(t, "INSERT INTO news_item", "'other'")
	// The new validator is stored; the one the server left out is kept.
	pg.wantOne(t, "UPDATE source SET etag = '\"v2\"'", "last_modified = 'Mon, 01 Jan 2026 00:00:00 GMT'", rssSourceID)
}

func TestRSSFetch_AgeLimitIsOptional(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t, rssSourceReply, rssRawReply)
	var req *http.Request
	body := rssFeed(rssItem("old", "Old story", "Long ago.", time.Now().AddDate(-1, 0, 0)))
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
	if result, err := fetcher.Fetch(t.Context(), rssFeedURL, 0); err != nil || result.ItemsNew != 1 {
		t.Errorf("Fetch() = %+v, %v, want the old item", result, err)
	}
}

func TestRSSFetch_NotModifiedOnlyUpdatesPollTime(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, rssSourceReply)
	var req *http.Request
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusNotModified, http.Header{}, "", &req)}
	result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7)
	if err != nil || result.Status != "not_modified" || result.HTTPStatus != http.StatusNotModified {
		t.Fatalf("Fetch() = %+v, %v", result, err)
	}
	pg.wantOne(t, "UPDATE source SET etag = '\"v1\"'", rssSourceID)
	pg.wantNone(t, "INSERT INTO")
}

func TestRSSFetch_ReportsFailures(t *testing.T) {
	t.Parallel()
	feed := rssFeed(rssItem("a", "A", "B", time.Now()))
	for _, tt := range []struct {
		name, body, want string
		status           int
		replies          []scriptedReply
	}{
		{"unknown source", feed, "source not found", http.StatusOK, nil},
		{"server error", "down", errFeedHTTP.Error() + " (503)", http.StatusServiceUnavailable, []scriptedReply{rssSourceReply}},
		{"not a feed", "<html></html>", "parse feed", http.StatusOK, []scriptedReply{rssSourceReply}},
		{"raw document not stored", feed, "scripted failure", http.StatusOK, []scriptedReply{
			rssSourceReply, {match: "INSERT INTO raw_document", fails: true},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, pg := newScriptedPostgres(t, tt.replies...)
			var req *http.Request
			fetcher := &RSSFetcher{pool: pool, client: feedClient(tt.status, http.Header{"Retry-After": {"60"}}, tt.body, &req)}
			result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
			if result != nil && result.Status != statusError {
				t.Errorf("status = %q, want %q", result.Status, statusError)
			}
			// Storing the new validators would hide the feed until it changes again.
			pg.wantNone(t, "UPDATE source")
			pg.wantNone(t, "INSERT INTO news_item")
		})
	}
}

// The scheme is checked before the client gets the request, whichever client it is.
func TestRSSFetch_RefusesDisallowedScheme(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, rssSourceReply)
	var req *http.Request
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, rssFeed(), &req)}
	result, err := fetcher.Fetch(t.Context(), "file:///etc/passwd", 7)
	if !errors.Is(err, telemetry.ErrDisallowedScheme) || result == nil || result.Status != statusError {
		t.Errorf("Fetch() = %+v, %v, want an error result with ErrDisallowedScheme", result, err)
	}
	if req != nil {
		t.Errorf("%s was requested", req.URL)
	}
	pg.wantNone(t, "INSERT INTO")
}

func TestRSSFetch_KeepsValidatorsTheServerLeavesOut(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, rssSourceReply, rssRawReply)
	var req *http.Request
	header := http.Header{"Last-Modified": {"Tue, 02 Jan 2026 00:00:00 GMT"}}
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, header, rssFeed(), &req)}
	if _, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err != nil {
		t.Fatal(err)
	}
	pg.wantOne(t, "UPDATE source SET etag = '\"v1\"'", "last_modified = 'Tue, 02 Jan 2026 00:00:00 GMT'")
}

// One bad item must not stop the rest of the feed.
func TestRSSFetch_ContinuesAfterFailedItem(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t, rssSourceReply, rssRawReply,
		scriptedReply{match: "'https://news.test/bad'", fails: true})
	var req *http.Request
	body := rssFeed(rssItem("bad", "Bad", "One.", time.Now()), rssItem("good", "Good", "Two.", time.Now()))
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
	if result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err != nil || result.ItemsNew != 1 || result.ItemsFetched != 2 {
		t.Errorf("Fetch() = %+v, %v, want 1 of 2 items", result, err)
	}
}

func TestRSSFetch_RetiresEvergreenItems(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, rssSourceReply, rssRawReply,
		scriptedReply{match: "AND external_id = 'tracker-known'", rows: [][]string{{rssItemID}}}, rssLengthReply)
	var req *http.Request
	body := rssFeed(
		rssItem("tracker-new", "Injury tracker", "All injuries.", time.Now()),
		rssItem("tracker-known", "Injury tracker", "All injuries.", time.Now()),
	)
	fetcher := &RSSFetcher{
		pool: pool, evergreen: []string{"/tracker-"}, client: feedClient(http.StatusOK, http.Header{}, body, &req),
	}
	if _, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err != nil {
		t.Fatal(err)
	}
	pg.wantOne(t, "INSERT INTO news_item", "'tracker-new'", "'f' , 'f' )")
	pg.wantOne(t, "SET is_news = false, is_relevant = false, news_story = NULL", rssItemID)
}

// A feed that changes its GUIDs must not duplicate the items it already has.
func TestRSSFetch_MatchesKnownItemByURL(t *testing.T) {
	t.Parallel()
	hash := urlHash("https://news.test/renamed")
	pool, pg := newScriptedPostgres(t, rssSourceReply, rssRawReply,
		scriptedReply{match: "canonical_url_hash = '" + hash + "'", rows: [][]string{{rssItemID}}}, rssLengthReply)
	var req *http.Request
	body := rssFeed(rssItem("renamed", "Same story", "Text.", time.Now()))
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
	if result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err != nil || result.ItemsUpdated != 1 || result.ItemsNew != 0 {
		t.Errorf("Fetch() = %+v, %v, want 1 update", result, err)
	}
	pg.wantNone(t, "INSERT INTO news_item")
}

func TestRSSFetch_ReplacesContentOnlyWithLongerContent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, storedLength string
		replaces           bool
	}{{"stored text is longer", "5000", false}, {"stored text is shorter", "3", true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, pg := newScriptedPostgres(t, rssSourceReply, rssRawReply,
				scriptedReply{match: "AND external_id = 'known'", rows: [][]string{{rssItemID}}},
				scriptedReply{match: "SELECT COALESCE(length(content_text), 0)", rows: [][]string{{tt.storedLength}}})
			var req *http.Request
			body := rssFeed(rssItem("known", "New title", "New text.", time.Now()))
			fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
			if _, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err != nil {
				t.Fatal(err)
			}
			pg.wantOne(t, "UPDATE news_item SET", "title = 'New title'", rssItemID)
			if replaced := len(pg.containing("content_text = 'New text.'")) == 1; replaced != tt.replaces {
				t.Errorf("content replaced = %v, want %v", replaced, tt.replaces)
			}
		})
	}
}

func TestRSSFetch_FailedUpdateIsNotCounted(t *testing.T) {
	t.Parallel()
	for _, storedLength := range []string{"0", "5000"} {
		pool, _ := newScriptedPostgres(t, rssSourceReply, rssRawReply,
			scriptedReply{match: "AND external_id = 'known'", rows: [][]string{{rssItemID}}},
			scriptedReply{match: "SELECT COALESCE(length(content_text), 0)", rows: [][]string{{storedLength}}},
			scriptedReply{match: "UPDATE news_item SET", fails: true})
		var req *http.Request
		body := rssFeed(rssItem("known", "Title", "Text.", time.Now()))
		fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
		if result, err := fetcher.Fetch(t.Context(), rssFeedURL, 7); err == nil || result.ItemsUpdated != 0 || result.ItemsFailed != 1 {
			t.Errorf("Fetch() = %+v, %v, want an error and one failed item", result, err)
		}
	}
}

func TestReadAndParseFeed_ReportsReadError(t *testing.T) {
	t.Parallel()
	resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(&failingReader{})}
	if _, _, _, _, err := (&RSSFetcher{}).readAndParseFeed(resp); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("error = %v, want the read error", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
