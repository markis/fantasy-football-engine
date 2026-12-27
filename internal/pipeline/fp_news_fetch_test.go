package pipeline

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"ff-engine/internal/config"
	"ff-engine/internal/db"
)

const (
	fpSourceMatch    = "SELECT id FROM source WHERE name ="
	fpNewSourceMatch = "INSERT INTO source"
	fpLookupMatch    = "AND external_id ="
	fpInsertMatch    = "INSERT INTO news_item"
)

func newFPNewsTestFetcher(t *testing.T, pool *db.Pool, handler http.HandlerFunc) *FPNewsFetcher {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fp-key"), []byte("secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FF_SECRETS_DIR", dir)
	cfg := &config.Config{}
	cfg.FantasyPros.APIKeySecret = "fp-key"
	fetcher := NewFPNewsFetcher(pool, cfg)
	fetcher.client = newStubSiteClient(t, handler)
	return fetcher
}

func TestFPNewsFetch_StoresNotes(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(fpSourceMatch, scriptedIDs(90)),
		onSQL(fpLookupMatch+" '6'", feedStored(2, false)),
		onSQL(fpLookupMatch+" '7'", feedStored(1, true)),
		onSQL(fpLookupMatch, scriptedOK),
		onSQL(fpInsertMatch, scriptedOK),
		onSQL(feedHideMatch, scriptedOK),
	)
	fetcher := newFPNewsTestFetcher(t, pool, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.fantasypros.com" || r.URL.Query().Get("limit") != "500" || r.Header.Get("X-Api-Key") != "secret-key" {
			t.Errorf("unexpected request %s%s with key %q", r.Host, r.URL, r.Header.Get("X-Api-Key"))
		}
		_, _ = io.WriteString(w, `{"news":[
			{"id":6,"title":"Unchanged note","desc":"Knox caught two passes."},
			{"id":7,"title":"Extended note","desc":"Allen sat out.","impact":"Start Cook.","created":"2026-10-04 17:00:00"},
			{"id":"8","title":"New note","desc":"Cook is healthy.","created":"yesterday"},
			{"id":"9","title":"NBA note","desc":"A trade."},
			{"title":"Note without id","desc":"Text."}]}`)
	})
	got, err := fetcher.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "ok" {
		t.Errorf("status = %q, want ok", got.Status)
	}
	content := "Allen sat out.\n\nStart Cook."
	script.wantCount(t, 1, feedHideMatch)
	script.wantCount(t, 1, feedHideMatch, scriptedID(1).String())
	script.wantCount(t, 1, fpInsertMatch, "'7'", "'Extended note'", "'Allen sat out. Start Cook.'", "'"+contentHash(content)+"'",
		"2026-10-04 17:00:00", "'fetched', 't' )")
	script.wantCount(t, 2, fpInsertMatch)
	script.wantCount(t, 1, fpInsertMatch, scriptedID(90).String(), "'8'",
		"'New note' , 'Cook is healthy.' , 'Cook is healthy.' , '"+contentHash("Cook is healthy.")+"'",
		"COALESCE( null , now()), null IS NULL, now(), 'fetched', 'f' )")
	script.wantCount(t, 0, fpNewSourceMatch)
}

func TestFPNewsFetch_CreatesSource(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(fpSourceMatch, scriptedOK),
		onSQL(fpNewSourceMatch, scriptedIDs(91)),
		onSQL(fpLookupMatch, scriptedOK),
		onSQL(fpInsertMatch, scriptedOK),
	)
	fetcher := newFPNewsTestFetcher(t, pool, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"news":[{"id":"8","title":"New note","desc":"Text."}]}`)
	})
	if _, err := fetcher.Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	script.wantCount(t, 1, fpNewSourceMatch, "'"+fpNewsSourceName+"'")
	script.wantCount(t, 1, fpInsertMatch, scriptedID(91).String())
}

func TestFPNewsFetch_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		target  error
	}{
		"HTTP error": {handler: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "bad key", http.StatusForbidden)
		}, target: errFPNewsHTTP},
		"not JSON":          {handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }},
		"broken connection": {handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		"broken error body": {handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusBadGateway)
		}, target: io.ErrUnexpectedEOF},
		"source cannot be created": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"news":[{"id":"8","title":"New note","desc":"Text."}]}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := newScriptedDB(t, onSQL(fpSourceMatch, scriptedOK), onSQL(fpNewSourceMatch, scriptedFailed))
			got, err := newFPNewsTestFetcher(t, pool, tc.handler).Fetch(t.Context())
			if err == nil || (tc.target != nil && !errors.Is(err, tc.target)) {
				t.Errorf("got %+v with error %v, want %v", got, err, tc.target)
			}
		})
	}
}

func TestFPNewsFetch_MissingKey(t *testing.T) {
	fetcher := newFPNewsTestFetcher(t, nil, func(http.ResponseWriter, *http.Request) { t.Error("requested without a key") })
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	if got, err := fetcher.Fetch(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %+v with error %v, want a missing file", got, err)
	}
}
