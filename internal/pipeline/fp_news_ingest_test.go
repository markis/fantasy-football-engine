package pipeline

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/config"
)

const fpNewsSourceID = "00000000-0000-0000-0000-0000000000f1"

// serveFPNews points the fetcher at a server that answers with body.
func serveFPNews(t *testing.T, body string, seen **http.Request) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = r
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	original := fpNewsURL
	t.Cleanup(func() { fpNewsURL = original })
	fpNewsURL = server.URL
}

func TestFPNewsFetch_StoresItems(t *testing.T) {
	var req *http.Request
	serveFPNews(t, `{"news":[
		{"id":101,"title":"Barkley limited","desc":"Knee issue.","impact":"Monitor him.","created":"2026-11-05 12:30:00"},
		{"id":"102","title":"Known item","desc":"Updated text.","created":"yesterday"},
		{"id":"103","title":"MLB trade","desc":"Baseball news."},
		{"title":"No id"}]}`, &req)
	pool, pg := newScriptedPostgres(t,
		scriptedReply{match: "SELECT id FROM source", rows: [][]string{{fpNewsSourceID}}},
		scriptedReply{match: "external_id = '102'", rows: [][]string{{rssItemID}}},
	)

	result, err := NewFPNewsFetcher(pool, fpNewsTestConfig(t, "fp-key")).Fetch(t.Context())
	if err != nil || result.Status != "ok" {
		t.Fatalf("Fetch() = %+v, %v", result, err)
	}
	if req.Header.Get("X-Api-Key") != "fp-key" || req.URL.Query().Get("limit") != "500" {
		t.Errorf("request %s with key %q", req.URL, req.Header.Get("X-Api-Key"))
	}
	pg.wantOne(t, "INSERT INTO news_item", fpNewsSourceID, "'101'", "'Barkley limited'", "2026-11-05 12:30:00",
		contentHash("Knee issue.\n\nMonitor him."))
	// An unreadable date is left out, so the stored one stays.
	pg.wantOne(t, "UPDATE news_item SET title = 'Known item'", "published_at = COALESCE( null , published_at, now())", rssItemID)
	if inserts := pg.containing("INSERT INTO news_item"); len(inserts) != 1 {
		t.Errorf("inserted %q, want only item 101", inserts)
	}
	pg.wantNone(t, "INSERT INTO source")
}

func TestFPNewsFetch_CreatesMissingSource(t *testing.T) {
	var req *http.Request
	serveFPNews(t, `{"news":[{"id":"1","title":"Barkley","desc":"Limited."}]}`, &req)
	pool, pg := newScriptedPostgres(t, scriptedReply{match: "INSERT INTO source", rows: [][]string{{fpNewsSourceID}}})
	if _, err := NewFPNewsFetcher(pool, fpNewsTestConfig(t, "k")).Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	pg.wantOne(t, "INSERT INTO source", "'"+fpNewsSourceName+"'")
	pg.wantOne(t, "INSERT INTO news_item", fpNewsSourceID)
}

func TestFPNewsFetch_ReportsFailures(t *testing.T) {
	var req *http.Request
	serveFPNews(t, `{"news":[{"id":"1","title":"Barkley","desc":"Limited."}]}`, &req)
	pool, pg := newScriptedPostgres(t, scriptedReply{match: "INSERT INTO source", fails: true})
	cfg := fpNewsTestConfig(t, "k")
	if _, err := NewFPNewsFetcher(pool, cfg).Fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "insert FP news source") {
		t.Errorf("error = %v, want a source error", err)
	}
	pg.wantNone(t, "INSERT INTO news_item")

	req = nil
	missing := &config.Config{FantasyPros: config.FantasyProsConfig{APIKeySecret: "no-such-secret"}}
	if _, err := NewFPNewsFetcher(pool, missing).Fetch(t.Context()); err == nil || req != nil {
		t.Errorf("without a key: error %v, request %v, want an error and no request", err, req)
	}
}

// Failed writes are logged and must not stop the items after them.
func TestFPNewsFetch_ContinuesAfterFailedWrites(t *testing.T) {
	var req *http.Request
	serveFPNews(t, `{"news":[{"id":"1","title":"First","desc":"A."},{"id":"2","title":"Second","desc":"B."},
		{"id":"3","title":"Third","desc":"C."}]}`, &req)
	pool, pg := newScriptedPostgres(t,
		scriptedReply{match: "SELECT id FROM source", rows: [][]string{{fpNewsSourceID}}},
		scriptedReply{match: "external_id = '1'", rows: [][]string{{rssItemID}}},
		scriptedReply{match: "'First'", fails: true},
		scriptedReply{match: "'Second'", fails: true},
	)
	if _, err := NewFPNewsFetcher(pool, fpNewsTestConfig(t, "k")).Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	pg.wantOne(t, "INSERT INTO news_item", "'Third'")
}
