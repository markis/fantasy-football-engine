package query

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/sleeper"
)

func testTradeManagers() map[string]string {
	return map[string]string{
		"lg1|1": "Alice",
		"lg1|2": "Bob",
		"lg1|3": "Carol",
	}
}

func TestBuildTradeValueOutTwoTeamAndDrops(t *testing.T) {
	ts := time.Date(2026, 10, 12, 15, 0, 0, 0, time.UTC)
	// Roster 1 (Alice) sends Target P1 + 2027 R2 to Roster 2 (Bob)
	// for Player P2 + 2026 R1. Both also drop players to waivers (toR == nil).
	trades := []tradeRow{{
		txnID: "tx1", lName: "Dynasty Alpha", leagueID: "lg1",
		isMarkis: true, createdAt: &ts, fromR: new(1), toR: new(2),
	}}
	byTxn := map[string][]tradeAsset{
		"tx1": {
			buildTradeAsset(colPlayer, new("P1"), new("Target Star"), new("WR"), new("MIN"), nil, nil, new(1), new(2)),
			buildTradeAsset("pick", nil, nil, nil, nil, new("2027"), new(2), new(1), new(2)),
			buildTradeAsset(colPlayer, new("P2"), new("Return RB"), new("RB"), new("DET"), nil, nil, new(2), new(1)),
			buildTradeAsset("pick", nil, nil, nil, nil, new("2026"), new(1), new(2), new(1)),
			buildTradeAsset(colPlayer, new("P3"), new("Waiver Cut"), new("WR"), new("NYJ"), nil, nil, new(2), nil),
			buildTradeAsset(colPlayer, new("P4"), new("Alice Cut"), new("TE"), new("CAR"), nil, nil, new(1), nil),
		},
	}

	out := buildTradeValueOut(trades, byTxn, testTradeManagers(), "P1")
	if len(out) != 1 {
		t.Fatalf("len(out) = %d, want 1", len(out))
	}
	entry := out[0]
	if entry["from_manager"] != "Alice" || entry["to_manager"] != "Bob" {
		t.Errorf("managers wrong: from=%v to=%v", entry["from_manager"], entry["to_manager"])
	}

	tradedFor, _ := entry["traded_for"].([]map[string]any)
	if len(tradedFor) != 2 {
		t.Fatalf("traded_for should have 2 return assets, got %v", tradedFor)
	}
	if tradedFor[0][colPlayerID] != "P2" || tradedFor[1]["desc"] != "2026 R1" {
		t.Errorf("traded_for contents wrong: %v", tradedFor)
	}

	packagedWith, _ := entry["packaged_with"].([]map[string]any)
	if len(packagedWith) != 1 || packagedWith[0]["desc"] != "2027 R2" {
		t.Errorf("packaged_with should contain only 2027 R2, got %v", packagedWith)
	}
}

func TestBuildTradeValueOutSoloAndThreeTeam(t *testing.T) {
	ts := time.Date(2026, 10, 12, 15, 0, 0, 0, time.UTC)
	mgr := testTradeManagers()

	t.Run("solo trade omits packaged_with", func(t *testing.T) {
		trades := []tradeRow{{
			txnID: "tx2", lName: "Dynasty Alpha", leagueID: "lg1",
			createdAt: &ts, fromR: new(1), toR: new(2), teams: 2,
		}}
		byTxn := map[string][]tradeAsset{
			"tx2": {
				buildTradeAsset(colPlayer, new("P1"), new("Target Star"), new("WR"), new("MIN"), nil, nil, new(1), new(2)),
				buildTradeAsset("pick", nil, nil, nil, nil, new("2026"), new(1), new(2), new(1)),
			},
		}
		out := buildTradeValueOut(trades, byTxn, mgr, "P1")
		if _, hasPkg := out[0]["packaged_with"]; hasPkg {
			t.Errorf("solo trade must omit packaged_with, got %v", out[0]["packaged_with"])
		}
		if teams, marked := out[0]["teams"]; marked {
			t.Errorf("two-team trade must omit teams, got %v", teams)
		}
		tradedFor, _ := out[0]["traded_for"].([]map[string]any)
		if len(tradedFor) != 1 || tradedFor[0]["desc"] != "2026 R1" {
			t.Errorf("traded_for wrong: %v", tradedFor)
		}
	})

	t.Run("3-team trade includes only assets received by target sender", func(t *testing.T) {
		// Roster 1 sends P1 -> Roster 2; Roster 2 sends P2 -> Roster 3; Roster 3 sends P3 -> Roster 1.
		trades := []tradeRow{{
			txnID: "tx3", lName: "Dynasty Alpha", leagueID: "lg1",
			createdAt: &ts, fromR: new(1), toR: new(2), teams: 3,
		}}
		byTxn := map[string][]tradeAsset{
			"tx3": {
				buildTradeAsset(colPlayer, new("P1"), new("Target Star"), new("WR"), new("MIN"), nil, nil, new(1), new(2)),
				buildTradeAsset(colPlayer, new("P2"), new("Third Leg"), new("RB"), new("BUF"), nil, nil, new(2), new(3)),
				buildTradeAsset(colPlayer, new("P3"), new("Return QB"), new("QB"), new("KC"), nil, nil, new(3), new(1)),
			},
		}
		out := buildTradeValueOut(trades, byTxn, mgr, "P1")
		tradedFor, _ := out[0]["traded_for"].([]map[string]any)
		if len(tradedFor) != 1 || tradedFor[0][colPlayerID] != "P3" {
			t.Errorf("3-team traded_for should contain only P3, got %v", tradedFor)
		}
		// P3 came from Carol, not from to_manager Bob: the entry has to say so.
		if out[0]["teams"] != 3 {
			t.Errorf("3-team trade must be marked with teams=3, got %v", out[0]["teams"])
		}
	})
}

// A player who was only cut to make room in a trade has no price: without the
// filter the whole return of the trade would be reported as theirs.
func TestPlayerTradesQuerySkipsCutPlayers(t *testing.T) {
	where := strings.Index(playerTradesQuery, "AND a.to_roster_id IS NOT NULL")
	limit := strings.Index(playerTradesQuery, "LIMIT $2")
	if where < 0 || limit < where {
		t.Errorf("cut players must be filtered out before LIMIT:\n%s", playerTradesQuery)
	}
}

func TestBuildTradeValueOutFallbacksAndEmptyJSON(t *testing.T) {
	ts := time.Date(2026, 10, 12, 15, 0, 0, 0, time.UTC)
	mgr := testTradeManagers()

	t.Run("fallback when from_roster_id is nil uses to_roster_id", func(t *testing.T) {
		trades := []tradeRow{{
			txnID: "tx4", lName: "Dynasty Alpha", leagueID: "lg1",
			createdAt: &ts, fromR: nil, toR: new(2),
		}}
		byTxn := map[string][]tradeAsset{
			"tx4": {
				buildTradeAsset(colPlayer, new("P1"), new("Target Star"), new("WR"), new("MIN"), nil, nil, nil, new(2)),
				buildTradeAsset(colPlayer, new("P2"), new("Sent By Receiver"), new("RB"), new("SF"), nil, nil, new(2), new(1)),
				buildTradeAsset(colPlayer, new("P3"), new("Cut By Receiver"), new("RB"), new("SF"), nil, nil, new(2), nil),
				buildTradeAsset("pick", nil, nil, nil, nil, new("2027"), new(3), new(1), new(2)),
			},
		}
		out := buildTradeValueOut(trades, byTxn, mgr, "P1")
		tradedFor, _ := out[0]["traded_for"].([]map[string]any)
		if len(tradedFor) != 1 || tradedFor[0][colPlayerID] != "P2" {
			t.Errorf("traded_for wrong: %v", tradedFor)
		}
		packagedWith, _ := out[0]["packaged_with"].([]map[string]any)
		if len(packagedWith) != 1 || packagedWith[0]["desc"] != "2027 R3" {
			t.Errorf("packaged_with wrong: %v", packagedWith)
		}
	})

	t.Run("empty traded_for marshals as [] not null", func(t *testing.T) {
		trades := []tradeRow{{
			txnID: "tx5", lName: "Dynasty Alpha", leagueID: "lg1",
			createdAt: &ts, fromR: new(1), toR: new(2),
		}}
		byTxn := map[string][]tradeAsset{
			"tx5": {
				buildTradeAsset(colPlayer, new("P1"), new("Target Star"), new("WR"), new("MIN"), nil, nil, new(1), new(2)),
			},
		}
		out := buildTradeValueOut(trades, byTxn, mgr, "P1")
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"traded_for":[]`) {
			t.Errorf("expected empty array JSON for traded_for, got %s", raw)
		}
	})
}

func TestGetUserLeaguesDefaultsToCurrentSeason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{
			"/state/nfl":                `{"week":3,"season":"2031","season_type":"regular"}`,
			"/user/u1/leagues/nfl/2031": `[{"league_id":"now"}]`,
			"/user/u1/leagues/nfl/2025": `[{"league_id":"then"}]`,
		}[r.URL.Path]
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	svc := New(nil, nil, sleeper.New(server.URL))
	for season, want := range map[string]string{"": "now", "2025": "then"} {
		got, err := svc.GetUserLeagues(t.Context(), "u1", season)
		if err != nil || len(got) != 1 || string(got[0].LeagueID) != want {
			t.Errorf("season %q: got %v err %v, want league %q", season, got, err, want)
		}
	}
}
