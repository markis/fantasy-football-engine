package pipeline

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	bodyItemA = "00000000-0000-0000-0000-00000000000a"
	bodyItemB = "00000000-0000-0000-0000-00000000000b"
)

// longArticleText is the text of longArticlePage, which is long enough to be stored.
var (
	longArticleText = strings.TrimSpace(strings.Repeat("The rookie back took every snap. ", 20))
	longArticlePage = "<html><script>track()</script><nav>Menu</nav><p>" + longArticleText + "</p></html>"
)

// claimReply answers the statement that claims an item with its attempt number.
func claimReply(attempt string) scriptedReply {
	return scriptedReply{match: "RETURNING body_fetch_attempts", rows: [][]string{{attempt}}}
}

// pageClient answers a request with the page for its URL, or with 404.
func pageClient(pages map[string]string, seen *[]*http.Request) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		*seen = append(*seen, req)
		page, found := pages[req.URL.String()]
		status := http.StatusOK
		if !found {
			status, page = http.StatusNotFound, longArticlePage
		}
		header := http.Header{"Content-Type": {"text/html; charset=utf-8"}}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(page)), Request: req}, nil
	})}
}

func TestBodyFetchBatch_StoresArticleText(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, claimReply("1"), scriptedReply{
		match: "SELECT id, url, title",
		rows:  [][]string{{bodyItemA, "https://news.test/a", "Title", sqlNull, sqlNull}},
	})
	var requests []*http.Request
	fetcher := &BodyFetcher{pool: pool, client: pageClient(map[string]string{"https://news.test/a": longArticlePage}, &requests)}

	result, err := fetcher.FetchBatch(t.Context(), 25)
	if err != nil || *result != (BodyFetchResult{Checked: 1, Fetched: 1, Status: "ok"}) {
		t.Fatalf("FetchBatch() = %+v, %v", result, err)
	}
	if len(requests) != 1 || requests[0].Header.Get("User-Agent") != bodyUserAgent {
		t.Errorf("requests = %+v, want one with the browser User-Agent", requests)
	}
	pg.wantOne(t, "body_fetch_attempts < '3'", "LIMIT '25'")
	pg.wantOne(t, "SET body_fetch_status = 'fetching'", bodyItemA)
	pg.wantOne(t, "content_text = '"+longArticleText+"'", "content_hash = '"+contentHash(longArticleText)+"'",
		"body_fetch_status = 'fetched'", bodyItemA)
	pg.wantNone(t, "track()")
	pg.wantNone(t, "body_fetch_status = 'skipped'")
}

func TestBodyFetchBatch_SkipsUnusablePages(t *testing.T) {
	t.Parallel()
	pages := map[string]string{
		"https://news.test/short":  "<p>Too short.</p>",
		"https://news.test/markup": "<p>Only markup.</p>" + strings.Repeat("<br>", 500),
	}
	for name, target := range map[string]string{
		"not found": "https://news.test/missing", "short page": "https://news.test/short",
		"no text": "https://news.test/markup", "blocked host": "https://www.espn.com/a", "bad scheme": "file:///etc/passwd",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool, pg := newScriptedPostgres(t, claimReply("1"), scriptedReply{
				match: "SELECT id, url, title", rows: [][]string{{bodyItemA, target, "Title", "Summary", ""}},
			})
			var requests []*http.Request
			result, err := (&BodyFetcher{pool: pool, client: pageClient(pages, &requests)}).FetchBatch(t.Context(), 5)
			if err != nil || *result != (BodyFetchResult{Checked: 1, Skipped: 1, Status: "ok"}) {
				t.Errorf("FetchBatch() = %+v, %v", result, err)
			}
			pg.wantOne(t, "body_fetch_status = 'skipped'", bodyItemA)
			pg.wantNone(t, "content_text = ")
		})
	}
}

// A page that has less text than the feed already sent must not replace it, and
// the item must not stay in the 'fetching' state.
func TestBodyFetchBatch_KeepsLongerFeedContent(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t, claimReply("1"), scriptedReply{
		match: "SELECT id, url, title",
		rows:  [][]string{{bodyItemA, "https://news.test/a", "Title", "Summary", longArticleText + " And more."}},
	})
	var requests []*http.Request
	fetcher := &BodyFetcher{pool: pool, client: pageClient(map[string]string{"https://news.test/a": longArticlePage}, &requests)}
	result, err := fetcher.FetchBatch(t.Context(), 5)
	if err != nil || result.Fetched != 1 {
		t.Fatalf("FetchBatch() = %+v, %v", result, err)
	}
	pg.wantOne(t, "SET body_fetch_status = 'fetched'", bodyItemA)
	pg.wantNone(t, "content_text = ")
}

func TestBodyFetchBatch_FailedStoreCountsAsSkipped(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t,
		claimReply("3"), // the last attempt
		scriptedReply{match: "SELECT id, url, title", rows: [][]string{
			{bodyItemA, "https://news.test/a", "Title", "", ""},
			{bodyItemB, "https://news.test/a", "Title", "", longArticleText},
		}},
		scriptedReply{match: "body_fetch_status = 'fetched'", fails: true},
	)
	var requests []*http.Request
	fetcher := &BodyFetcher{pool: pool, client: pageClient(map[string]string{"https://news.test/a": longArticlePage}, &requests)}
	result, err := fetcher.FetchBatch(t.Context(), 5)
	if !errors.Is(err, errBodyUnavailable) || result.Skipped != 2 || result.Fetched != 0 {
		t.Fatalf("FetchBatch() = %+v, %v, want an error and 2 skipped", result, err)
	}
	pg.wantOne(t, "body_fetch_status = 'skipped'", bodyItemA)
	pg.wantOne(t, "body_fetch_status = 'skipped'", bodyItemB)
}

// A fetcher built without its constructor must still refuse internal hosts.
func TestZeroValueFetchers_UseGuardedClient(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, longArticlePage)
	}))
	defer server.Close()

	if outcome := (&BodyFetcher{}).processItem(t.Context(), &pendingItem{url: server.URL}); outcome != bodyOutcomePermanent {
		t.Errorf("processItem() = %v, want a permanent failure", outcome)
	}
	resp, err := (&RSSFetcher{}).doConditionalFetch(t.Context(), server.URL, nil, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Error("the feed on a loopback address was fetched")
	}
	if hits.Load() != 0 {
		t.Errorf("the loopback server got %d requests", hits.Load())
	}
}

func TestCheckBodyFetchURL_NamesBlockedHost(t *testing.T) {
	t.Parallel()
	blocked := &url.URL{Scheme: "https", Host: "WWW.ESPN.com:443"}
	if err := checkBodyFetchURL(blocked); err == nil || !strings.Contains(err.Error(), "WWW.ESPN.com") {
		t.Errorf("error = %v, want one that names the host", err)
	}
	for _, allowed := range []*url.URL{nil, {Scheme: "https", Host: "espn.example"}} {
		if err := checkBodyFetchURL(allowed); err != nil {
			t.Errorf("checkBodyFetchURL(%v) = %v", allowed, err)
		}
	}
}
