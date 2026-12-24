package pipeline

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	bodyLoadMatch    = "SELECT id, url, title, summary_short, content_text"
	bodyClaimMatch   = "RETURNING body_fetch_attempts"
	bodyReleaseMatch = "make_interval(mins"
	bodyStoreMatch   = "SET content_text ="
	bodyFetchedMatch = "SET body_fetch_status = 'fetched'"
	bodySkippedMatch = "SET body_fetch_status = 'skipped'"
	bodyPendingMatch = "SET body_fetch_status = 'pending'"
)

var articlePage = `<html><body><nav>Site menu</nav><p>` +
	strings.Repeat("Josh Allen practiced in full. ", 30) + `</p></body></html>`

func pendingBodies(rows ...[]any) scriptedAnswer {
	return scriptedAnswer{
		oids: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID},
		rows: rows,
	}
}

func bodyAttempts(n int) scriptedAnswer {
	return scriptedAnswer{oids: []uint32{pgtype.Int4OID}, rows: [][]any{{n}}}
}

func TestBodyFetchBatch_RecordsOutcome(t *testing.T) {
	servePage := func(status int, contentType, page string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			if status == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, page)
		}
	}
	stub := `<html><body><!--` + strings.Repeat("x", minRawBodyBytes) + `--><p>Subscribe to read.</p></body></html>`
	article := servePage(200, "text/html", articlePage)
	for name, tc := range map[string]struct {
		url      string
		site     http.HandlerFunc
		attempts int
		existing any
		store    scriptedAnswer
		want     string
		fetched  int
		skipped  int
	}{
		"article":            {site: article, attempts: 1, want: bodyStoreMatch, fetched: 1},
		"we have more text":  {site: article, attempts: 1, existing: strings.Repeat("ä", 2000), want: bodyFetchedMatch, fetched: 1},
		"more bytes only":    {site: article, attempts: 1, existing: strings.Repeat("ä", 800), want: bodyStoreMatch, fetched: 1},
		"gone":               {site: servePage(404, "text/html", articlePage), attempts: 1, want: bodySkippedMatch, skipped: 1},
		"not a page":         {site: servePage(200, "application/pdf", articlePage), attempts: 1, want: bodySkippedMatch, skipped: 1},
		"page without text":  {site: servePage(200, "text/html", stub), attempts: 1, want: bodySkippedMatch, skipped: 1},
		"outage":             {site: servePage(503, "text/html", articlePage), attempts: maxBodyAttempts - 1, want: bodyPendingMatch},
		"outage, last try":   {site: servePage(503, "text/html", articlePage), attempts: maxBodyAttempts, want: bodySkippedMatch, skipped: 1},
		"store fails":        {site: article, attempts: 1, store: scriptedFailed, want: bodyPendingMatch},
		"bot-blocked host":   {url: "https://www.ESPN.com/story", attempts: 1, want: bodySkippedMatch, skipped: 1},
		"unsupported scheme": {url: "ftp://news.example/story", attempts: 1, want: bodySkippedMatch, skipped: 1},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.url == "" {
				tc.url = "https://news.example/story"
			}
			if tc.site == nil {
				tc.site = func(http.ResponseWriter, *http.Request) { t.Error("the site must not be contacted") }
			}
			pool, script := newScriptedDB(
				t,
				onSQL(bodyReleaseMatch, scriptedOK),
				onSQL(bodyLoadMatch, pendingBodies([]any{scriptedID(1), tc.url, nil, nil, tc.existing})),
				onSQL(bodyClaimMatch, bodyAttempts(tc.attempts)),
				onSQL(bodyStoreMatch, tc.store),
				onSQL("SET body_fetch_status =", scriptedOK),
			)
			fetcher := &BodyFetcher{pool: pool, client: newStubSiteClient(t, tc.site)}
			got, err := fetcher.FetchBatch(t.Context(), 5)
			if wantErr := strings.HasPrefix(name, "outage") || name == "store fails"; (err != nil) != wantErr {
				t.Fatalf("error = %v, want one: %v", err, wantErr)
			}
			if want := (BodyFetchResult{Checked: 1, Fetched: tc.fetched, Skipped: tc.skipped, Status: "ok"}); *got != want {
				t.Errorf("result = %+v, want %+v", *got, want)
			}
			writes := script.find("UPDATE news_item SET", "WHERE id = '"+scriptedID(1).String()+"'")
			last := writes[len(writes)-1]
			if !strings.Contains(last, tc.want) {
				t.Errorf("last write = %.200s, want %s", last, tc.want)
			}
		})
	}
}

func TestBodyFetchBatch_StoresExtractedArticle(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(bodyReleaseMatch, scriptedOK),
		onSQL(bodyLoadMatch, pendingBodies([]any{scriptedID(1), "https://news.example/story", "T", "S", "short"})),
		onSQL(bodyClaimMatch, bodyAttempts(1)),
		onSQL(bodyStoreMatch, scriptedOK),
	)
	fetcher := NewBodyFetcher(pool)
	fetcher.client = newStubSiteClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "news.example" || r.URL.Path != "/story" || r.UserAgent() != bodyUserAgent {
			t.Errorf("unexpected request %s%s by %q", r.Host, r.URL.Path, r.UserAgent())
		}
		_, _ = io.WriteString(w, articlePage)
	})
	if _, err := fetcher.FetchBatch(t.Context(), 5); err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(strings.Repeat("Josh Allen practiced in full. ", 30))
	script.wantCount(t, 1, bodyStoreMatch, "'"+text+"'", "<p>Josh Allen", "'"+contentHash(text)+"'")
	script.wantCount(t, 0, "Site menu")
}

// Another run may take an item between the query and the claim.
func TestBodyFetchBatch_LeavesItemsThatItCannotClaim(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(bodyReleaseMatch, scriptedFailed), // must not stop the batch
		onSQL(bodyLoadMatch, pendingBodies(
			[]any{scriptedID(1), "https://news.example/taken", nil, nil, nil},
			[]any{scriptedID(2), "https://news.example/free", nil, nil, nil},
		)),
		scriptedRule{bodyClaimMatch, func(sql string) scriptedAnswer {
			if strings.Contains(sql, scriptedID(1).String()) {
				return scriptedOK
			}
			return bodyAttempts(1)
		}},
		onSQL(bodyStoreMatch, scriptedOK),
	)
	fetcher := &BodyFetcher{pool: pool, client: newStubSiteClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/free" {
			t.Errorf("fetched %s, which was not claimed", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, articlePage)
	})}
	got, err := fetcher.FetchBatch(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := (BodyFetchResult{Checked: 2, Fetched: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	script.wantCount(t, 1, "UPDATE news_item SET", scriptedID(1).String()) // the claim itself
}

func TestBodyFetchBatch_QueryFailure(t *testing.T) {
	broken := pendingBodies([]any{scriptedID(1), "https://news.example/story", nil, nil, nil})
	broken.fails = true
	pool, script := newScriptedDB(t, onSQL(bodyReleaseMatch, scriptedOK), onSQL(bodyLoadMatch, broken))
	if got, err := NewBodyFetcher(pool).FetchBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, bodyClaimMatch)
}

// A connection that breaks says nothing about the article, so it is tried again.
func TestFetchArticleHTML_BrokenConnectionIsRetried(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"before the response": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"during the body": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Length", "100000")
			_, _ = io.WriteString(w, articlePage)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fetcher := &BodyFetcher{client: newStubSiteClient(t, handler)}
			if page, outcome := fetcher.fetchArticleHTML(t.Context(), "https://news.example/a"); outcome != bodyOutcomeRetry || page != "" {
				t.Errorf("got %d bytes with outcome %d, want a retry", len(page), outcome)
			}
		})
	}
}
