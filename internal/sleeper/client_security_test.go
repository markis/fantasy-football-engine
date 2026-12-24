package sleeper

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSleeperPathTraversalRejected(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := t.Context()

	badSegments := []string{
		"",
		".",
		"..",
		"../players/nfl",
		"foo/bar",
		"foo\\bar",
		"foo..bar",
		"user?extra=1",
		"user#frag",
		"user\r\nX-Injected: 1",
	}

	for _, bad := range badSegments {
		if _, err := c.GetUserInfo(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetUserInfo(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetUserLeagues(ctx, bad, "2026"); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetUserLeagues(%q, 2026) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetUserLeagues(ctx, "123", bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetUserLeagues(123, %q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueInfo(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueInfo(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueRosters(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueRosters(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueUsers(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueUsers(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueMatchups(ctx, bad, 1); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueMatchups(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueTransactions(ctx, bad, 1); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueTransactions(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueDrafts(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueDrafts(%q) = %v, want errInvalidPathSegment", bad, err)
		}
		if _, err := c.GetLeagueTradedPicks(ctx, bad); !errors.Is(err, errInvalidPathSegment) {
			t.Errorf("GetLeagueTradedPicks(%q) = %v, want errInvalidPathSegment", bad, err)
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("traversal inputs triggered %d HTTP requests, want 0", hits.Load())
	}
}

func TestSleeperGetTrendingPlayers_RestrictsTrendType(t *testing.T) {
	t.Parallel()

	var lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[{"player_id":"1","count":10}]`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := t.Context()

	for _, okType := range []string{"add", "drop"} {
		players, err := c.GetTrendingPlayers(ctx, okType, 24, 10)
		if err != nil {
			t.Fatalf("GetTrendingPlayers(%q) unexpected error: %v", okType, err)
		}
		if len(players) != 1 || lastPath != "/players/nfl/trending/"+okType {
			t.Fatalf("GetTrendingPlayers(%q): path=%q players=%+v", okType, lastPath, players)
		}
	}

	for _, badType := range []string{"", "ADD", "drop/../nfl", "invalid", "add?x=1"} {
		if _, err := c.GetTrendingPlayers(ctx, badType, 24, 10); !errors.Is(err, errInvalidTrendType) {
			t.Errorf("GetTrendingPlayers(%q) = %v, want errInvalidTrendType", badType, err)
		}
	}
}

func TestSleeperGetUserInfo_EscapesPathSegment(t *testing.T) {
	t.Parallel()

	var gotRequestURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"user_id":"1","username":"john doe"}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	if _, err := c.GetUserInfo(t.Context(), "john%2fdoe"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotRequestURI != "/user/john%252fdoe" {
		t.Fatalf("RequestURI = %q, want /user/john%%252fdoe", gotRequestURI)
	}
}

func TestSleeperClient_OversizedBodyRejected(t *testing.T) {
	origJSONCap := maxJSONResponseBytes
	origDumpCap := maxPlayerDumpBytes
	origGQLCap := maxGraphQLResponseBytes
	t.Cleanup(func() {
		maxJSONResponseBytes = origJSONCap
		maxPlayerDumpBytes = origDumpCap
		maxGraphQLResponseBytes = origGQLCap
	})

	// 1. REST get() oversized body
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"season":"` + strings.Repeat("2", 200) + `"}`))
	}))
	defer srv.Close()

	maxJSONResponseBytes = 32
	c := New(srv.URL)
	if _, err := c.GetNFLState(t.Context()); err == nil || !strings.Contains(err.Error(), "decode sleeper response") {
		t.Fatalf("oversized REST body error = %v, want decode error", err)
	}

	// 2. StreamPlayerDump oversized body
	dumpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"1":{"first_name":"` + strings.Repeat("A", 200) + `"}}`))
	}))
	defer dumpSrv.Close()

	maxPlayerDumpBytes = 32
	c2 := New(dumpSrv.URL)
	err := c2.StreamPlayerDump(t.Context(), func(string, *Player) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "decode player") {
		t.Fatalf("oversized player dump error = %v, want decode error", err)
	}

	// 3. GraphQL runObject and runList oversized bodies
	gqlObjSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"info":{"season":"` + strings.Repeat("2", 200) + `"}}}`))
	}))
	defer gqlObjSrv.Close()

	maxGraphQLResponseBytes = 32
	gqlClient := NewGraphQL(gqlObjSrv.URL, "")
	if _, err := gqlClient.SportInfo(t.Context(), "nfl"); !errors.Is(err, errGraphQLDecode) {
		t.Fatalf("oversized GraphQL object error = %v, want errGraphQLDecode", err)
	}

	gqlListSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"stats":[{"player_id":"` + strings.Repeat("1", 200) + `"}]}}`))
	}))
	defer gqlListSrv.Close()

	gqlClient2 := NewGraphQL(gqlListSrv.URL, "")
	if _, err := gqlClient2.SeasonStats(t.Context(), &StatQuery{Season: "2026"}); !errors.Is(err, errGraphQLDecode) {
		t.Fatalf("oversized GraphQL list error = %v, want errGraphQLDecode", err)
	}
}
