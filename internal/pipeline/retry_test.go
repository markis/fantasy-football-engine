package pipeline

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// shortOutage answers the first request with a 503 and later ones with an
// article.
type shortOutage struct{ requests int }

func (o *shortOutage) RoundTrip(req *http.Request) (*http.Response, error) {
	o.requests++
	status := http.StatusOK
	if o.requests == 1 {
		status = http.StatusServiceUnavailable
	}
	return &http.Response{
		StatusCode: status, Request: req, Header: http.Header{"Content-Type": {"text/html"}},
		Body: io.NopCloser(strings.NewReader(strings.Repeat("article ", 100))),
	}, nil
}

func checkRetriedOnce(t *testing.T, fetch func(t *testing.T, client *http.Client)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		site := &shortOutage{}
		start := time.Now()
		fetch(t, &http.Client{Transport: site})
		if took := time.Since(start); site.requests != 2 || took != time.Second {
			t.Errorf("%d requests in %v, want 2 in 1s", site.requests, took)
		}
	})
}

func TestFeedRetriesShortOutage(t *testing.T) {
	checkRetriedOnce(t, func(t *testing.T, client *http.Client) {
		t.Helper()
		resp, err := (&RSSFetcher{client: client}).doConditionalFetch(t.Context(), "https://feed.example/rss", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200", resp.StatusCode)
		}
	})
}

func TestBodyRetriesShortOutage(t *testing.T) {
	checkRetriedOnce(t, func(t *testing.T, client *http.Client) {
		t.Helper()
		_, outcome := (&BodyFetcher{client: client}).fetchArticleHTML(t.Context(), "https://site.example/story")
		if outcome != bodyOutcomeFetched {
			t.Errorf("outcome = %v, want fetched", outcome)
		}
	})
}

func TestFPNewsRetriesShortOutage(t *testing.T) {
	fetcher := newFPNewsTestFetcher(t, nil, nil)
	checkRetriedOnce(t, func(t *testing.T, client *http.Client) {
		t.Helper()
		fetcher.client = client
		// The article is not JSON, which shows that the second answer was read.
		if _, err := fetcher.fetchNotes(t.Context()); err == nil || !strings.Contains(err.Error(), "decode FP news") {
			t.Errorf("error = %v, want a decode error", err)
		}
	})
}
