package sync

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// jsonUnmarshal is a thin alias keeping helper tests readable.
func jsonUnmarshal(data string, v any) error { return json.Unmarshal([]byte(data), v) }

// --- leaguemates helpers ---

func TestRosterSlot(t *testing.T) {
	starters := []string{"1"}
	taxi := []string{"2"}
	reserve := []string{"3"}
	if got := rosterSlot("1", starters, taxi, reserve); got != "starter" {
		t.Fatalf("starter: %q", got)
	}
	if got := rosterSlot("2", starters, taxi, reserve); got != "taxi" {
		t.Fatalf("taxi: %q", got)
	}
	if got := rosterSlot("3", starters, taxi, reserve); got != "reserve" {
		t.Fatalf("reserve: %q", got)
	}
	if got := rosterSlot("9", starters, taxi, reserve); got != "bench" {
		t.Fatalf("bench: %q", got)
	}
}

func TestNilIfEmpty(t *testing.T) {
	if got := nilIfEmpty(""); got != nil {
		t.Fatalf("empty: %v", got)
	}
	if got := nilIfEmpty("<nil>"); got != nil {
		t.Fatalf("sentinel: %v", got)
	}
	if got := nilIfEmpty("value"); got != "value" {
		t.Fatalf("value: %v", got)
	}
}

func TestHasSuperflexAndBestBall(t *testing.T) {
	sf := &sleeper.League{RosterPositions: []string{"QB", "super_flex"}}
	if !hasSuperflex(sf) {
		t.Fatal("super_flex must match case-insensitively")
	}
	if hasSuperflex(&sleeper.League{RosterPositions: []string{"QB", "FLEX"}}) {
		t.Fatal("no superflex must be false")
	}
	if isBestBall(&sleeper.League{}) {
		t.Fatal("nil settings must be false")
	}
	bb := &sleeper.League{}
	var settings sleeper.Settings
	if err := jsonUnmarshal(`{"best_ball":1}`, &settings); err != nil {
		t.Fatal(err)
	}
	bb.Settings = &settings
	if !isBestBall(bb) {
		t.Fatal("best_ball=1 must be true")
	}
}

// --- trades helpers ---

func TestScanWeeksFor(t *testing.T) {
	// Known current week: most recent maxWeeks weeks, descending.
	got := scanWeeksFor(8, 3)
	if len(got) != 3 || got[0] != 8 || got[1] != 7 || got[2] != 6 {
		t.Fatalf("weeks wrong: %v", got)
	}
	// Clamped at week 1.
	got = scanWeeksFor(2, 5)
	if len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("clamp wrong: %v", got)
	}
	// Unknown week: scan from the start.
	got = scanWeeksFor(0, 4)
	if len(got) != 4 || got[0] != 1 || got[3] != 4 {
		t.Fatalf("default scan wrong: %v", got)
	}
	// Off-season (CurrentWeek reports 18): Sleeper books off-season trades
	// under week 1, so the daily three-week window must include it.
	got = scanWeeksFor(18, 3)
	if !slices.Equal(got, []int{18, 17, 16, 1}) {
		t.Fatalf("off-season scan wrong: %v", got)
	}
}

func TestTradeInvolvesWatchSet(t *testing.T) {
	watch := map[string]bool{"1": true}
	if !tradeInvolvesWatchSet(map[string]any{"1": nil, "2": nil}, nil, watch) {
		t.Fatal("add hit must match")
	}
	if !tradeInvolvesWatchSet(nil, map[string]any{"9": nil, "1": nil}, watch) {
		t.Fatal("drop hit must match")
	}
	if tradeInvolvesWatchSet(map[string]any{"7": nil}, map[string]any{"8": nil}, watch) {
		t.Fatal("no overlap must not match")
	}
}

// --- injuries helpers ---

func TestMatchInjuryPlayer(t *testing.T) {
	p1 := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	p2 := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	p3 := uuid.MustParse("00000000-0000-0000-0000-000000000003")
	byYahoo := map[string]uuid.UUID{
		"Y1":      p1,
		"1234567": p3,
	}
	byNameTeam := map[string]uuid.UUID{"player two|SF": p2, "player three|JAX": p3}
	if v, ok := matchInjuryPlayer(map[string]any{"yahoo_id": "Y1"}, byYahoo, byNameTeam); !ok || v != p1 {
		t.Fatalf("yahoo match wrong: %v %v", v, ok)
	}
	// Numeric JSON float64 >= 1e6 must format as decimal, not scientific notation.
	if v, ok := matchInjuryPlayer(map[string]any{"yahoo_id": float64(1234567)}, byYahoo, byNameTeam); !ok || v != p3 {
		t.Fatalf("numeric yahoo match wrong: %v %v", v, ok)
	}
	// yahoo_id absent falls back to name|team.
	if v, ok := matchInjuryPlayer(map[string]any{"name": "Player Two", "team_id": "SF"}, byYahoo, byNameTeam); !ok || v != p2 {
		t.Fatalf("name match wrong: %v %v", v, ok)
	}
	// FantasyPros writes JAC where the player table has Sleeper's JAX.
	if v, ok := matchInjuryPlayer(map[string]any{"name": "Player Three", "team_id": "JAC"}, byYahoo, byNameTeam); !ok || v != p3 {
		t.Fatalf("Jaguars match wrong: %v %v", v, ok)
	}
	// FantasyPros adds a suffix that the player table may not have.
	if v, ok := matchInjuryPlayer(map[string]any{"name": "Player Two III", "team_id": "SF"}, byYahoo, byNameTeam); !ok || v != p2 {
		t.Fatalf("suffix match wrong: %v %v", v, ok)
	}
	if _, ok := matchInjuryPlayer(map[string]any{"name": "Nobody"}, byYahoo, byNameTeam); ok {
		t.Fatal("unknown player must not match")
	}
}

func TestExtractInjuryFields(t *testing.T) {
	// Missing/nil status must become "" (SQL NULL via NULLIF), never "<nil>".
	got := extractInjuryFields(map[string]any{
		"status":                      nil,
		"injury_type":                 nil,
		"comment":                     nil,
		"practice_report_injury_type": "Hamstring",
		"practice_2":                  "LP",
	})
	if got.status != "" {
		t.Fatalf("nil status must be empty, got %q", got.status)
	}
	if got.injuryType != "Hamstring" {
		t.Fatalf("injuryType fallback: got %q, want %q", got.injuryType, "Hamstring")
	}
	if got.comment != "" {
		t.Fatalf("nil comment must be empty, got %q", got.comment)
	}
	if got.practice != "LP" {
		t.Fatalf("practice: got %q, want %q", got.practice, "LP")
	}
	if got.practiceDesc != "Hamstring" {
		t.Fatalf("practiceDesc: got %q, want %q", got.practiceDesc, "Hamstring")
	}

	got2 := extractInjuryFields(map[string]any{
		"status":      "Questionable",
		"injury_type": "Knee",
		"comment":     "Limited Friday",
	})
	if got2.status != "Questionable" || got2.injuryType != "Knee" || got2.comment != "Limited Friday" {
		t.Fatalf("populated fields wrong: %+v", got2)
	}
}

func TestLatestPractice(t *testing.T) {
	item := map[string]any{
		"practice_1": "LP",
		"practice_2": "DNP",
		"practice_3": nil,
	}
	if got := latestPractice(item); got != "DNP" {
		t.Fatalf("latest non-nil practice must win: %q", got)
	}
	if got := latestPractice(map[string]any{}); got != "" {
		t.Fatalf("no practice must be empty: %q", got)
	}
	if got := latestPractice(map[string]any{"practice_3": "<nil>"}); got != "" {
		t.Fatalf("sentinel must be skipped: %q", got)
	}
}

// --- team assessment ---

func TestClassifyZone(t *testing.T) {
	cases := []struct {
		winNow, future float64
		want           string
	}{
		{60000, 50000, "CONTENDER"},
		{55000, 41000, "CONTENDER"},
		{45000, 20000, "WIN-NOW-AGING"},
		{25000, 23000, "REBUILDING"}, // young roster: future <= winNow with high retention ratio
		{28000, 21000, "REBUILDING"}, // ratio == 0.75 boundary
		{25000, 15000, "FRINGE/RETOOL"},
		{10000, 10000, "TANKING"},
		{0, 0, "TANKING"},
		{35000, 35000, "FRINGE/RETOOL"},
	}
	for _, tc := range cases {
		if got := classifyZone(tc.winNow, tc.future); got != tc.want {
			t.Errorf("classifyZone(%v, %v) = %q, want %q", tc.winNow, tc.future, got, tc.want)
		}
	}
}

func TestScoreRosterReachesAllZones(t *testing.T) {
	rosters := []struct {
		name string
		vals []*playerValuation
		want string
	}{
		{
			name: "contender",
			vals: []*playerValuation{
				{sleeperID: "1", position: "QB", age: new(26), tradeValue: 20000},
				{sleeperID: "2", position: "WR", age: new(24), tradeValue: 20000},
				{sleeperID: "3", position: "RB", age: new(24), tradeValue: 18000},
			},
			want: "CONTENDER",
		},
		{
			name: "win-now-aging",
			vals: []*playerValuation{
				{sleeperID: "1", position: "RB", age: new(29), tradeValue: 16000},
				{sleeperID: "2", position: "WR", age: new(31), tradeValue: 15000},
				{sleeperID: "3", position: "QB", age: new(35), tradeValue: 15000},
			},
			want: "WIN-NOW-AGING",
		},
		{
			name: "rebuilding",
			vals: []*playerValuation{
				{sleeperID: "1", position: "WR", age: new(22), tradeValue: 10000},
				{sleeperID: "2", position: "RB", age: new(22), tradeValue: 8000},
				{sleeperID: "3", position: "QB", age: new(23), tradeValue: 8000},
			},
			want: "REBUILDING",
		},
		{
			name: "tanking",
			vals: []*playerValuation{
				{sleeperID: "1", position: "WR", age: new(23), tradeValue: 6000},
				{sleeperID: "2", position: "RB", age: new(27), tradeValue: 6000},
			},
			want: "TANKING",
		},
		{
			name: "fringe-retool",
			vals: []*playerValuation{
				{sleeperID: "1", position: "WR", age: new(26), tradeValue: 18000},
				{sleeperID: "2", position: "RB", age: new(26), tradeValue: 18000},
			},
			want: "FRINGE/RETOOL",
		},
	}

	for _, tc := range rosters {
		t.Run(tc.name, func(t *testing.T) {
			ids := make([]string, len(tc.vals))
			m := make(map[string]*playerValuation, len(tc.vals))
			for i, pv := range tc.vals {
				ids[i] = pv.sleeperID
				m[pv.sleeperID] = pv
			}
			winNow, future := scoreRoster(ids, m)
			if future > winNow {
				t.Fatalf("future (%v) must not exceed winNow (%v)", future, winNow)
			}
			if got := classifyZone(winNow, future); got != tc.want {
				t.Errorf("winNow=%v future=%v: got %q, want %q", winNow, future, got, tc.want)
			}
		})
	}
}

func TestValuationTarget(t *testing.T) {
	// League with FantasyCalc market uses FantasyCalc and format-specific trade_value.
	src, mkt, sf := valuationTarget(&models.LeagueFormat{NumQbs: 2, Market: new(2)})
	if src != "FantasyCalc" || mkt != 2 || sf {
		t.Fatalf("mapped SF league: got (%q, %d, %v)", src, mkt, sf)
	}
	// Unmapped SF league falls back to Dynasty Daddy market 14 with sf_trade_value.
	src, mkt, sf = valuationTarget(&models.LeagueFormat{NumQbs: 2, Market: nil})
	if src != "Dynasty Daddy" || mkt != 14 || !sf {
		t.Fatalf("unmapped SF league: got (%q, %d, %v)", src, mkt, sf)
	}
	// More than two quarterbacks are superflex too.
	src, mkt, sf = valuationTarget(&models.LeagueFormat{NumQbs: 3, Market: nil})
	if src != "Dynasty Daddy" || mkt != 14 || !sf {
		t.Fatalf("unmapped 3QB league: got (%q, %d, %v)", src, mkt, sf)
	}
	// Unmapped 1QB league falls back to Dynasty Daddy market 14 with 1QB trade_value.
	src, mkt, sf = valuationTarget(&models.LeagueFormat{NumQbs: 1, Market: nil})
	if src != "Dynasty Daddy" || mkt != 14 || sf {
		t.Fatalf("unmapped 1QB league: got (%q, %d, %v)", src, mkt, sf)
	}
}
