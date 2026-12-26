package pipeline

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mmcdole/gofeed/v2"

	"ff-engine/internal/db"
)

const (
	feedSourceMatch    = "SELECT id, etag, last_modified FROM source"
	feedRawMatch       = "INSERT INTO raw_document"
	feedByGUIDMatch    = "AND external_id ="
	feedByURLMatch     = "AND canonical_url_hash ="
	feedLengthMatch    = "SELECT COALESCE(length(content_text), 0)"
	feedInsertMatch    = "INSERT INTO news_item"
	feedReplaceMatch   = "content_html = "
	feedRefreshMatch   = "content_hash = CASE"
	feedEvergreenMatch = "SET is_news = false"
	feedPollMatch      = "UPDATE source SET etag ="
)

// newFeedTestFetcher returns a fetcher for the feeds of local test servers.
func newFeedTestFetcher(pool *db.Pool) *RSSFetcher {
	f := NewRSSFetcher(pool, []string{"/tracker"})
	f.client = &http.Client{} // the default client refuses the test server's loopback address
	return f
}

func feedSource(etag, lastModified any) scriptedAnswer {
	return scriptedAnswer{
		oids: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID},
		rows: [][]any{{scriptedID(90), etag, lastModified}},
	}
}

func feedTextLength(n int) scriptedAnswer {
	return scriptedAnswer{oids: []uint32{pgtype.Int4OID}, rows: [][]any{{n}}}
}

func feedEntry(guid, path, title string, age time.Duration) string {
	return fmt.Sprintf(`<item><guid>%s</guid><link>https://news.example%s</link><title>%s</title>`+
		`<description>Bills notes from practice.</description><pubDate>%s</pubDate></item>`,
		guid, path, title, time.Now().Add(-age).Format(time.RFC1123Z))
}

func feedDocument(entries ...string) string {
	return `<rss version="2.0"><channel><title>Feed</title>` + strings.Join(entries, "") + `</channel></rss>`
}

func newFeedServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func TestFeedFetch_StoresEntries(t *testing.T) {
	const month = 30 * 24 * time.Hour
	document := feedDocument(
		feedEntry("guid-new", "/new/", "Brand new", time.Hour),
		feedEntry("guid-longer", "/longer", "Feed has more text", time.Hour),
		feedEntry("guid-changed", "/moved", "Found by URL", time.Hour),
		feedEntry("guid-tracker", "/tracker/1", "Known tracker", time.Hour),
		feedEntry("guid-tracker-new", "/tracker/2", "New tracker", time.Hour),
		feedEntry("guid-old", "/old", "Old news", 2*month),
		feedEntry("guid-nba", "/nba", "NBA draft news", time.Hour),
	)
	url := newFeedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != `"v1"` || r.Header.Get("If-Modified-Since") != "" || r.UserAgent() != userAgent {
			t.Errorf("unexpected request headers: %v", r.Header)
		}
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, document)
	})
	pool, script := newScriptedDB(
		t,
		onSQL(feedSourceMatch, feedSource(`"v1"`, "")),
		onSQL(feedRawMatch, scriptedIDs(80)),
		onSQL(feedByGUIDMatch+" 'guid-longer'", scriptedIDs(1)),
		onSQL(feedByGUIDMatch+" 'guid-tracker'", scriptedIDs(3)),
		onSQL(feedByGUIDMatch, scriptedOK),
		onSQL(feedByURLMatch+" '"+urlHash("https://news.example/moved")+"'", scriptedIDs(2)),
		onSQL(feedByURLMatch, scriptedOK),
		scriptedRule{feedLengthMatch, func(sql string) scriptedAnswer {
			if strings.Contains(sql, scriptedID(1).String()) {
				return feedTextLength(5)
			}
			return feedTextLength(5000)
		}},
		onSQL(feedInsertMatch, scriptedOK),
		onSQL("UPDATE news_item SET", scriptedOK),
		onSQL(feedPollMatch, scriptedOK),
	)
	got, err := newFeedTestFetcher(pool).Fetch(t.Context(), url, 45)
	if err != nil {
		t.Fatal(err)
	}
	want := FetchResult{
		SourceID: scriptedID(90).String(), URL: url,
		ItemsFetched: 7, ItemsNew: 2, ItemsUpdated: 3, ItemsSkippedOld: 1, HTTPStatus: 200, Status: "ok",
	}
	if *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	script.wantCount(t, 1, feedRawMatch, "'application/xml'", "Brand new")
	script.wantCount(t, 0, feedByGUIDMatch, "guid-old")
	script.wantCount(t, 0, feedByGUIDMatch, "guid-nba")

	script.wantCount(t, 1, feedInsertMatch, "'guid-new'", scriptedID(80).String(), "'https://news.example/new/'", "'https://news.example/new'",
		"'pending' , 't' , 'f' )")
	script.wantCount(t, 1, feedInsertMatch, "'guid-tracker-new'", "'pending' , 'f' , 'f' )")

	// Only longer text replaces the stored text.
	script.wantCount(t, 1, "UPDATE news_item SET", feedReplaceMatch)
	script.wantCount(t, 1, "UPDATE news_item SET", feedReplaceMatch, "'Feed has more text'", scriptedID(1).String())
	script.wantCount(t, 1, feedRefreshMatch, "'Found by URL'", scriptedID(2).String())

	// A known evergreen article is hidden again on every fetch, and no other one.
	script.wantCount(t, 1, feedEvergreenMatch)
	script.wantCount(t, 1, feedEvergreenMatch, scriptedID(3).String())

	script.wantCount(t, 1, feedPollMatch, `etag = '"v2"'`, scriptedID(90).String())
}

// Atom requires only <updated>, so the recency filter must also work without a
// published date.
func TestFeedFetch_SkipsOldAtomEntryWithoutPublishedDate(t *testing.T) {
	entry := func(id string, age time.Duration) string {
		return fmt.Sprintf(`<entry><id>%s</id><title>Bills notes</title><link href="https://news.example/%s"/><updated>%s</updated></entry>`,
			id, id, time.Now().Add(-age).Format(time.RFC3339))
	}
	document := `<feed xmlns="http://www.w3.org/2005/Atom"><title>Feed</title>` +
		entry("atom-new", time.Hour) + entry("atom-old", 60*24*time.Hour) + `</feed>`
	url := newFeedServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, document) })
	pool, script := newScriptedDB(
		t,
		onSQL(feedSourceMatch, feedSource(nil, nil)),
		onSQL(feedRawMatch, scriptedIDs(80)),
		onSQL("SELECT id FROM news_item", scriptedOK),
		onSQL(feedInsertMatch, scriptedOK),
		onSQL(feedPollMatch, scriptedOK),
	)
	got, err := newFeedTestFetcher(pool).Fetch(t.Context(), url, 45)
	if err != nil {
		t.Fatal(err)
	}
	if got.ItemsNew != 1 || got.ItemsSkippedOld != 1 {
		t.Errorf("result = %+v, want 1 new and 1 skipped as old", *got)
	}
	script.wantCount(t, 1, feedInsertMatch, "'atom-new'")
	script.wantCount(t, 0, feedInsertMatch, "'atom-old'")
}

func TestFeedEntries_FailedOneDoesNotStopTheOthers(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL("SELECT id FROM news_item", scriptedOK),
		scriptedRule{feedInsertMatch, func(sql string) scriptedAnswer {
			return scriptedAnswer{fails: strings.Contains(sql, "'guid-broken'")}
		}},
	)
	feed := &gofeed.Feed{Items: []gofeed.Item{
		{ID: "guid-broken", Title: "Cannot be stored"}, {ID: "guid-fine", Title: "Fine"},
	}}
	var got FetchResult
	if err := newFeedTestFetcher(pool).processFeedEntries(t.Context(), scriptedID(90), feed, scriptedID(80), 45, &got); err != nil {
		t.Fatal(err)
	}
	if want := (FetchResult{ItemsNew: 1, ItemsFailed: 1}); got != want {
		t.Errorf("result = %+v, want %+v", got, want)
	}
	script.wantCount(t, 1, feedInsertMatch, "'guid-fine'")
}

func TestFeedFetch_KeepsValidatorsThatTheServerDoesNotRepeat(t *testing.T) {
	const modified = "Sun, 04 Oct 2026 17:00:00 GMT"
	for name, tc := range map[string]struct {
		status int
		want   string
	}{
		"not modified":           {http.StatusNotModified, "not_modified"},
		"answer without headers": {http.StatusOK, "ok"},
	} {
		t.Run(name, func(t *testing.T) {
			url := newFeedServer(t, func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("If-Modified-Since"); got != modified {
					t.Errorf("If-Modified-Since = %q, want %q", got, modified)
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = io.WriteString(w, feedDocument())
				}
			})
			pool, script := newScriptedDB(
				t,
				onSQL(feedSourceMatch, feedSource(`"v1"`, modified)),
				onSQL(feedRawMatch, scriptedIDs(80)),
				onSQL(feedPollMatch, scriptedOK),
			)
			got, err := newFeedTestFetcher(pool).Fetch(t.Context(), url, 45)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.want || got.HTTPStatus != tc.status {
				t.Errorf("result = %+v, want status %s (%d)", *got, tc.want, tc.status)
			}
			script.wantCount(t, 1, feedPollMatch, `etag = '"v1"'`, "'"+modified+"'")
		})
	}
}

// After a failure the source keeps its poll state: with a new ETag stored, the
// server would answer "not modified" and the lost entries would never arrive.
func TestFeedFetch_Failures(t *testing.T) {
	serve := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"v2"`)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		status  int
		target  error
	}{
		"HTTP error":        {handler: serve(http.StatusForbidden, "blocked"), status: 403, target: errFeedHTTP},
		"not a feed":        {handler: serve(http.StatusOK, "<html>captcha</html>"), status: 200},
		"broken connection": {handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		"cut-off response": {handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100000")
			_, _ = io.WriteString(w, feedDocument())
		}, status: 200},
		"document not stored": {handler: serve(http.StatusOK, feedDocument()), status: 200},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(t, onSQL(feedSourceMatch, feedSource(nil, nil)), onSQL(feedRawMatch, scriptedFailed))
			got, err := newFeedTestFetcher(pool).Fetch(t.Context(), newFeedServer(t, tc.handler), 45)
			if err == nil || (tc.target != nil && !errors.Is(err, tc.target)) {
				t.Fatalf("error = %v, want %v", err, tc.target)
			}
			if got.Status != statusError || got.HTTPStatus != tc.status {
				t.Errorf("result = %+v, want an error with HTTP status %d", *got, tc.status)
			}
			script.wantCount(t, 0, feedPollMatch)
		})
	}
}

func TestFeedFetch_UnknownSource(t *testing.T) {
	url := newFeedServer(t, func(http.ResponseWriter, *http.Request) { t.Error("the feed must not be requested") })
	pool, _ := newScriptedDB(t, onSQL(feedSourceMatch, scriptedOK))
	if got, err := newFeedTestFetcher(pool).Fetch(t.Context(), url, 45); err == nil {
		t.Errorf("got %+v, want an error", got)
	}
}

func TestFeedUpdate_ReportsDatabaseErrors(t *testing.T) {
	for name, rules := range map[string][]scriptedRule{
		"length":  {onSQL(feedLengthMatch, scriptedFailed)},
		"replace": {onSQL(feedLengthMatch, feedTextLength(0)), onSQL(feedReplaceMatch, scriptedFailed)},
		"refresh": {onSQL(feedLengthMatch, feedTextLength(5000)), onSQL(feedRefreshMatch, scriptedFailed)},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(t, append(rules, onSQL(feedByGUIDMatch, scriptedIDs(1)))...)
			item := feedItem("https://news.example/tracker/1", "Title", "Some text", "", nil)
			isNew, isUpdated, err := newFeedTestFetcher(pool).upsertNewsItem(t.Context(), scriptedID(90), "rss", item, scriptedID(80))
			if err == nil || isNew || isUpdated {
				t.Errorf("got new %v, updated %v, error %v, want only an error", isNew, isUpdated, err)
			}
			script.wantCount(t, 0, feedEvergreenMatch)
		})
	}
}
