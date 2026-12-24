package sleeper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCacheStoresRawBytesAndIsolatesCallers(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `[{"roster_id":1,"players":["p1","p2"]}]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	ctx := context.Background()

	first, err := c.GetLeagueRosters(ctx, "lg-raw")
	if err != nil {
		t.Fatalf("first GetLeagueRosters: %v", err)
	}
	// Mutate the returned slice to verify the cache returns an isolated decode.
	first[0].Players[0] = "MUTATED"

	second, err := c.GetLeagueRosters(ctx, "lg-raw")
	if err != nil {
		t.Fatalf("second GetLeagueRosters: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("want 1 HTTP hit, got %d", got)
	}
	if second[0].Players[0] != "p1" {
		t.Fatalf("caller mutation leaked into cache: got %q, want p1", second[0].Players[0])
	}

	c.mu.Lock()
	entry, ok := c.cache["league/lg-raw/rosters"]
	c.mu.Unlock()
	if !ok || !strings.Contains(string(entry.data), `"players":["p1","p2"]`) {
		t.Fatalf("expected raw JSON bytes stored in cache, got ok=%v data=%q", ok, string(entry.data))
	}
}

func hasCacheKey(c *Client, key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.cache[key]
	return ok
}

func cacheSize(c *Client) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.cache)
}

func mustGetRosters(t *testing.T, c *Client, leagueID string) []Roster {
	t.Helper()
	r, err := c.GetLeagueRosters(context.Background(), leagueID)
	if err != nil {
		t.Fatalf("GetLeagueRosters(%s): %v", leagueID, err)
	}
	return r
}

func TestCacheTargetedEvictionPreservesHotKeys(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/state/nfl" {
			_, _ = io.WriteString(w, `{"week":5,"season":"2026","season_type":"regular","league_season":"2026"}`)
			return
		}
		_, _ = io.WriteString(w, `[{"roster_id":1,"players":["p1"]}]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	c.cacheMaxEntries = 5
	ctx := context.Background()

	// Prime hot key state/nfl first, then fill 4 cold slots to reach cap of 5.
	if _, err := c.GetNFLState(ctx); err != nil {
		t.Fatalf("GetNFLState: %v", err)
	}
	for i := range 4 {
		mustGetRosters(t, c, fmt.Sprintf("cold-%d", i))
	}

	// Touch state/nfl so it becomes the most recently used entry, then push 2 new leagues past cap.
	if _, err := c.GetNFLState(ctx); err != nil {
		t.Fatalf("hot GetNFLState: %v", err)
	}
	for i := range 2 {
		mustGetRosters(t, c, fmt.Sprintf("new-%d", i))
	}

	if got := cacheSize(c); got != 5 {
		t.Fatalf("cache length = %d, want cap 5 (no full wipe)", got)
	}
	if !hasCacheKey(c, "state/nfl") {
		t.Fatal("hot key state/nfl was unexpectedly evicted")
	}
	if hasCacheKey(c, "league/cold-0/rosters") || hasCacheKey(c, "league/cold-1/rosters") {
		t.Fatal("oldest cold keys should have been evicted")
	}
	if !hasCacheKey(c, "league/cold-2/rosters") || !hasCacheKey(c, "league/new-1/rosters") {
		t.Fatal("newer entries should remain cached")
	}

	// Reading state/nfl again must still be a cache hit (no additional HTTP call).
	hitsBefore := hits.Load()
	if _, err := c.GetNFLState(ctx); err != nil {
		t.Fatalf("post-eviction GetNFLState: %v", err)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("state/nfl should have been a cache hit; hits went %d -> %d", hitsBefore, hits.Load())
	}
}

func TestCacheEvictionPrunesExpiredBeforeLRU(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	c.cacheMaxEntries = 3

	now := time.Now()
	c.mu.Lock()
	c.cache["expired-1"] = cacheEntry{data: []byte("[]"), expires: now.Add(-time.Minute), seq: 100}
	c.cache["expired-2"] = cacheEntry{data: []byte("[]"), expires: now.Add(-time.Second), seq: 101}
	c.cache["live-old"] = cacheEntry{data: []byte("[]"), expires: now.Add(time.Minute), seq: 1}
	c.cacheSeq = 101
	c.mu.Unlock()

	// Inserting a 4th entry triggers eviction; expired entries should be pruned
	// first so live-old (despite seq=1) is retained.
	if _, err := c.GetLeagueRosters(context.Background(), "fresh"); err != nil {
		t.Fatalf("GetLeagueRosters: %v", err)
	}

	c.mu.Lock()
	_, hasLiveOld := c.cache["live-old"]
	_, hasExp1 := c.cache["expired-1"]
	_, hasExp2 := c.cache["expired-2"]
	_, hasFresh := c.cache["league/fresh/rosters"]
	c.mu.Unlock()

	if !hasLiveOld || !hasFresh || hasExp1 || hasExp2 {
		t.Fatalf("unexpected cache state: liveOld=%v fresh=%v exp1=%v exp2=%v",
			hasLiveOld, hasFresh, hasExp1, hasExp2)
	}
}

func TestCacheSingleflightDeduplicatesConcurrentMisses(t *testing.T) {
	const workers = 12
	var hits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = io.WriteString(w, `[{"roster_id":7,"players":["4046"]}]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	ctx := context.Background()

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			rosters, err := c.GetLeagueRosters(ctx, "lg-sf")
			if err != nil {
				t.Errorf("GetLeagueRosters: %v", err)
				return
			}
			if len(rosters) != 1 || rosters[0].RosterID != 7 {
				t.Errorf("unexpected rosters: %+v", rosters)
			}
		})
	}

	<-started
	// Give the remaining goroutines a brief moment to join the in-flight call.
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("singleflight should coalesce %d concurrent misses into 1 HTTP call, got %d", workers, got)
	}
}

func TestCacheDropsResponseOfWrongShape(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"error":"temporarily unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, `[{"roster_id":7}]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	if rosters, err := c.GetLeagueRosters(context.Background(), "lg-1"); err == nil {
		t.Fatalf("an object instead of a list must fail to decode, got %+v", rosters)
	}
	if hasCacheKey(c, "league/lg-1/rosters") {
		t.Fatal("a response that does not decode must not stay cached")
	}
	if rosters := mustGetRosters(t, c, "lg-1"); len(rosters) != 1 || rosters[0].RosterID != 7 {
		t.Fatalf("second call: rosters = %+v, want the fresh response", rosters)
	}
}

func TestInvalidateLeague(t *testing.T) {
	var hits sync.Map // request path to *atomic.Int32
	hitsOf := func(path string) int32 {
		n, _ := hits.LoadOrStore(path, new(atomic.Int32))
		return n.(*atomic.Int32).Load()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := hits.LoadOrStore(r.URL.Path, new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	readAll := func() {
		t.Helper()
		// lg-10 checks that a longer id with the same start is left alone.
		for _, leagueID := range []string{"lg-1", "lg-10"} {
			mustGetRosters(t, c, leagueID)
			if _, err := c.GetLeagueTransactions(context.Background(), leagueID, 5); err != nil {
				t.Fatalf("GetLeagueTransactions(%s): %v", leagueID, err)
			}
			if _, err := c.GetLeagueMatchups(context.Background(), leagueID, 5); err != nil {
				t.Fatalf("GetLeagueMatchups(%s): %v", leagueID, err)
			}
		}
	}

	readAll()
	c.InvalidateLeague("lg-1")
	readAll()

	for _, page := range []string{"rosters", "transactions/5", "matchups/5"} {
		if got := hitsOf("/league/lg-1/" + page); got != 2 {
			t.Errorf("lg-1 %s requests = %d, want 2 (fetched again after the invalidation)", page, got)
		}
		if got := hitsOf("/league/lg-10/" + page); got != 1 {
			t.Errorf("lg-10 %s requests = %d, want 1 (still cached)", page, got)
		}
	}
}

// roundTripFunc answers the client's requests without a network, which lets a
// test run on synctest's fake clock.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newSlowOnceClient returns a client whose first request takes a minute and
// returns roster 1. Every later request returns roster 2 at once.
func newSlowOnceClient() *Client {
	var requests atomic.Int32
	c := New("http://sleeper.test")
	c.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `[{"roster_id":2}]`
		if requests.Add(1) == 1 {
			select {
			case <-time.After(time.Minute):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			body = `[{"roster_id":1}]`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return c
}

func TestInvalidateLeagueSkipsFetchInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSlowOnceClient()
		var older sync.WaitGroup
		older.Go(func() { _, _ = c.GetLeagueRosters(context.Background(), "lg-1") })
		synctest.Wait()

		c.InvalidateLeague("lg-1")
		if got := mustGetRosters(t, c, "lg-1"); got[0].RosterID != 2 {
			t.Errorf("read after the invalidation joined the older fetch: %+v", got)
		}
		older.Wait()
		if got := mustGetRosters(t, c, "lg-1"); got[0].RosterID != 2 {
			t.Errorf("the older fetch replaced the fresh response in the cache: %+v", got)
		}
	})
}

func TestSharedFetchOutlivesCallerThatStartedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSlowOnceClient()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var first sync.WaitGroup
		first.Go(func() {
			if _, err := c.GetLeagueRosters(ctx, "lg-1"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("first caller: err = %v, want its own deadline", err)
			}
		})
		synctest.Wait()

		if got := mustGetRosters(t, c, "lg-1"); got[0].RosterID != 1 {
			t.Errorf("second caller got %+v, want roster 1 from the fetch it joined", got)
		}
		first.Wait()
	})
}

func TestSlowFetchDoesNotHoldUpLaterCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSlowOnceClient()
		var slow sync.WaitGroup
		slow.Go(func() { _, _ = c.GetLeagueRosters(context.Background(), "lg-1") })
		time.Sleep(flightJoinWindow + time.Millisecond)

		start := time.Now()
		got := mustGetRosters(t, c, "lg-1")
		if waited := time.Since(start); waited != 0 || got[0].RosterID != 2 {
			t.Errorf("caller after the join window waited %v and got %+v, want roster 2 at once", waited, got)
		}
		slow.Wait()
	})
}
