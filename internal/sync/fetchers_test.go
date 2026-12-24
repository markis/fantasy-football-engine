package sync

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/config"
	"ff-engine/internal/models"
)

// --- pure helpers ---

func TestToInt(t *testing.T) {
	f := 3.0
	i := 5
	if got := toInt(nil); got != nil {
		t.Fatalf("nil must stay nil: %v", got)
	}
	if got := toInt(f); got == nil || *got != 3 {
		t.Fatalf("float64: %v", got)
	}
	if got := toInt(i); got == nil || *got != 5 {
		t.Fatalf("int: %v", got)
	}
	if got := toInt("42"); got == nil || *got != 42 {
		t.Fatalf("string: %v", got)
	}
	// A fractional value rounds the same way as a number and as a string.
	for _, v := range []any{12.6, "12.6", json.Number("12.6")} {
		if got := toInt(v); got == nil || *got != 13 {
			t.Fatalf("fractional %T must round to 13: %v", v, got)
		}
	}
	if got := toInt("nope"); got != nil {
		t.Fatalf("unparseable string must be nil: %v", got)
	}
	if got := toInt(json.Number("7")); got == nil || *got != 7 {
		t.Fatalf("json.Number: %v", got)
	}
	if got := toInt(true); got != nil {
		t.Fatalf("unsupported type must be nil: %v", got)
	}
}

func TestGetStrFromMap(t *testing.T) {
	if got := getStrFromMap(nil, "k"); got != nil {
		t.Fatalf("nil map: %v", got)
	}
	if got := getStrFromMap(map[string]any{}, "missing"); got != nil {
		t.Fatalf("missing key: %v", got)
	}
	if got := getStrFromMap(map[string]any{"k": nil}, "k"); got != nil {
		t.Fatalf("nil value: %v", got)
	}
	got := getStrFromMap(map[string]any{"k": "WR"}, "k")
	if got == nil || *got != "WR" {
		t.Fatalf("string value: %v", got)
	}
}

func TestGetRankingStr(t *testing.T) {
	if got := getRankingStr(map[string]any{}, "k"); got != "" {
		t.Fatalf("missing: %q", got)
	}
	if got := getRankingStr(map[string]any{"k": nil}, "k"); got != "" {
		t.Fatalf("nil: %q", got)
	}
	if got := getRankingStr(map[string]any{"k": 123}, "k"); got != "123" {
		t.Fatalf("numeric: %q", got)
	}
	if got := getRankingStr(map[string]any{"k": float64(1234567)}, "k"); got != "1234567" {
		t.Fatalf("large float64 must not use scientific notation: %q", got)
	}
}

func TestFormatID(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"nil", nil, ""},
		{"nil sentinel", "<nil>", ""},
		{"string", "4046", "4046"},
		{"int", 4046, "4046"},
		{"int64", int64(9876543210), "9876543210"},
		{"json.Number", json.Number("1234567"), "1234567"},
		{"large float64 integral", float64(1234567), "1234567"},
		{"million float64", float64(1000000), "1000000"},
		{"fractional float64", float64(12.5), "12.5"},
		{"NaN", math.NaN(), ""},
		{"Inf", math.Inf(1), ""},
		{"unsupported", map[string]any{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatID(tc.in); got != tc.want {
				t.Errorf("formatID(%#v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNormalizeRankingsTarget(t *testing.T) {
	cases := []struct {
		inMarket   int
		inSource   string
		wantMarket int
		wantSource string
	}{
		{0, "", 14, "Dynasty Daddy"},
		{0, "Dynasty Daddy", 14, "Dynasty Daddy"},
		{14, "", 14, "Dynasty Daddy"},
		{14, "Dynasty Daddy", 14, "Dynasty Daddy"},
		{0, "KeepTradeCut", 0, "KeepTradeCut"},
		{2, "FantasyCalc", 2, "FantasyCalc"},
	}
	for _, tc := range cases {
		m, s := normalizeRankingsTarget(tc.inMarket, tc.inSource)
		if m != tc.wantMarket || s != tc.wantSource {
			t.Errorf("normalizeRankingsTarget(%d, %q) = (%d, %q), want (%d, %q)",
				tc.inMarket, tc.inSource, m, s, tc.wantMarket, tc.wantSource)
		}
	}
}

func rankingParamIndex(t *testing.T, name string) int {
	t.Helper()
	for i, c := range rankingDataCols {
		if c.name == name {
			return i + 3
		}
	}
	t.Fatalf("unknown ranking column %s", name)
	return -1
}

func TestBuildRankingParamsCoercion(t *testing.T) {
	pid := uuid.MustParse("00000000-0000-0000-0000-000000000010")
	rec := map[string]any{
		"name_id":         "joshallenqb",
		"position":        "QB",
		"team":            "BUF",
		"overall_rank":    float64(3),
		"trade_value":     "9500",
		"avg_adp":         float64(14.5), // TEXT column arriving as float64
		"avg_ros":         float64(2.1),  // TEXT column arriving as float64
		"percent_owned":   float64(99.8), // TEXT column arriving as float64
		"percent_started": float64(95),   // TEXT column arriving as float64
		"fantasypro_adp":  "12.6",        // INTEGER column arriving as decimal string
		"date":            "2026-08-03T12:00:00Z",
	}
	params := buildRankingParams(pid, "Dynasty Daddy", 14, rec)
	if len(params) != len(rankingDataCols)+4 {
		t.Fatalf("params len = %d, want %d", len(params), len(rankingDataCols)+4)
	}
	for i, col := range rankingDataCols {
		val := params[i+3]
		if col.typ == colTypeText {
			if _, ok := val.(*string); !ok {
				t.Errorf("col %s (TEXT): got %T (%#v), want *string", col.name, val, val)
			}
			continue
		}
		if _, ok := val.(*int); !ok {
			t.Errorf("col %s (INTEGER): got %T (%#v), want *int", col.name, val, val)
		}
	}

	strPtrAt(t, params, rankingParamIndex(t, "avg_adp"), "14.5")
	strPtrAt(t, params, rankingParamIndex(t, "percent_started"), "95")
	intPtrAt(t, params, rankingParamIndex(t, "overall_rank"), 3)
	intPtrAt(t, params, rankingParamIndex(t, "trade_value"), 9500)
	intPtrAt(t, params, rankingParamIndex(t, "fantasypro_adp"), 13)

	wantDate := time.Date(2026, time.August, 3, 12, 0, 0, 0, time.UTC)
	ts, ok := params[len(params)-1].(*time.Time)
	if !ok || ts == nil || !ts.Equal(wantDate) {
		t.Errorf("data_date: got %#v, want %v", params[len(params)-1], wantDate)
	}

	// Empty or invalid date must coerce to (*time.Time)(nil).
	paramsBadDate := buildRankingParams(pid, "Dynasty Daddy", 14, map[string]any{"date": ""})
	if ts2, ok := paramsBadDate[len(paramsBadDate)-1].(*time.Time); !ok || ts2 != nil {
		t.Errorf("empty data_date: got %#v, want nil *time.Time", paramsBadDate[len(paramsBadDate)-1])
	}
}

func TestGetNested(t *testing.T) {
	m := map[string]any{"ok": map[string]any{"a": 1}, "bad": "str"}
	if v, ok := getNested(m, "ok"); !ok || v == nil {
		t.Fatalf("nested map must resolve: %v %v", v, ok)
	}
	if v, ok := getNested(m, "bad"); ok || v != nil {
		t.Fatalf("non-map must not resolve: %v %v", v, ok)
	}
	if _, ok := getNested(m, "missing"); ok {
		t.Fatal("missing key must not resolve")
	}
}

func TestBuildUpsertParts(t *testing.T) {
	up := buildUpsertParts([]string{"a", "b"}, 4)
	if up.colNames != "a, b" {
		t.Fatalf("colNames: %q", up.colNames)
	}
	if up.placeholders != "$4, $5" {
		t.Fatalf("placeholders: %q", up.placeholders)
	}
	if up.updates != "a = EXCLUDED.a, b = EXCLUDED.b" {
		t.Fatalf("updates: %q", up.updates)
	}
}

// --- httptest fetch paths ---

// stubJSONServer serves body with status for every request and records the
// last request it saw.
func stubJSONServer(t *testing.T, status int, body string, seen **http.Request) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestFetchRankingsData(t *testing.T) {
	s := NewRankingsSyncer(nil)
	var req *http.Request
	srv := stubJSONServer(t, http.StatusOK, `[{"name_id":"x"},{"name_id":"y"}]`, &req)
	defer srv.Close()
	ddURL = srv.URL
	defer func() { ddURL = "https://dynasty-daddy.com/api/v1/player/all/today" }()

	data, err := s.fetchRankingsData(t.Context(), 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(data) != 2 {
		t.Fatalf("want 2 records, got %d", len(data))
	}
	if got := req.URL.Query().Get("market"); got != "2" {
		t.Fatalf("market param missing: %q", got)
	}

	// Non-200 yields the sentinel-wrapped error.
	srv2 := stubJSONServer(t, http.StatusInternalServerError, "boom", nil)
	defer srv2.Close()
	ddURL = srv2.URL
	if _, err := s.fetchRankingsData(t.Context(), 1); !errors.Is(err, errRankingsHTTP) {
		t.Fatalf("want errRankingsHTTP, got %v", err)
	}

	// Malformed JSON yields a decode error.
	srv3 := stubJSONServer(t, http.StatusOK, `{`, nil)
	defer srv3.Close()
	ddURL = srv3.URL
	if _, err := s.fetchRankingsData(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "decode rankings") {
		t.Fatalf("want decode error, got %v", err)
	}
}

func TestFetchFantasyCalcData(t *testing.T) {
	s := NewFantasyCalcSyncer(nil)
	var req *http.Request
	srv := stubJSONServer(t, http.StatusOK, `[]`, &req)
	defer srv.Close()
	fcBase = srv.URL
	defer func() { fcBase = "https://api.fantasycalc.com/values/current" }()

	combo := models.FormatCombos[0]
	data, err := s.fetchFantasyCalcData(t.Context(), combo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("want empty slice, got %d", len(data))
	}
	q := req.URL.Query()
	if q.Get("isDynasty") != "true" || q.Get("numTeams") != "12" || q.Get("ppr") != "1" {
		t.Fatalf("full-PPR format params wrong: %s", req.URL.RawQuery)
	}
	if q.Get("includeRosterPercent") != "true" {
		t.Fatalf("includeRosterPercent must be true, got %q", q.Get("includeRosterPercent"))
	}

	// Half-PPR combo (market 3) must send ppr=0.5, not ppr=0.
	halfPPR := models.FormatCombos[2]
	if _, err := s.fetchFantasyCalcData(t.Context(), halfPPR); err != nil {
		t.Fatalf("unexpected error for half-PPR: %v", err)
	}
	if got := req.URL.Query().Get("ppr"); got != "0.5" {
		t.Fatalf("half-PPR ppr param = %q, want %q", got, "0.5")
	}

	srv2 := stubJSONServer(t, http.StatusForbidden, "denied", nil)
	defer srv2.Close()
	fcBase = srv2.URL
	if _, err := s.fetchFantasyCalcData(t.Context(), combo); !errors.Is(err, errFantasyCalcHTTP) {
		t.Fatalf("want errFantasyCalcHTTP, got %v", err)
	}
}

// FantasyCalc sends maybeRosterPercent on the record, not inside "player".
func TestRosterPercent(t *testing.T) {
	rec := map[string]any{
		"player":             map[string]any{"sleeperId": "4046"},
		"maybeRosterPercent": 0.9985,
	}
	if got := rosterPercent(rec); got == nil || *got != "99.85" {
		t.Fatalf("rosterPercent = %v, want 99.85", got)
	}
	for name, rec := range map[string]map[string]any{
		"null":    {"maybeRosterPercent": nil},
		"missing": {"player": map[string]any{}},
	} {
		if got := rosterPercent(rec); got != nil {
			t.Errorf("%s: rosterPercent = %q, want nil", name, *got)
		}
	}
}

// deleteStaleRankings removes every row that is not fresh, so a ranked player
// whose write failed has to stay fresh or it loses the row it already had.
func TestFailedRankingUpsertKeepsPlayerFresh(t *testing.T) {
	pid := uuid.New()
	conn := &fakeBatchConn{bad: pid} // rejects every statement for this player

	var batch pgx.Batch
	got, fresh := queueRankingRecord(&batch, map[string]any{"sleeper_id": "1"}, defaultRankingsMarket,
		defaultRankingsSource, map[string]uuid.UUID{"1": pid}, &RankingsSyncResult{})
	if stored := sendBatchExec(t.Context(), conn, &batch, "test"); got != pid || !fresh || stored != 0 {
		t.Errorf("Dynasty Daddy: pid=%v fresh=%v stored=%d, want %v, fresh and not stored", got, fresh, stored, pid)
	}

	batch = pgx.Batch{}
	got, fresh = queueFantasyCalcRecord(&batch, map[string]any{"player": map[string]any{"sleeperId": "1"}},
		models.FormatCombos[0], map[string]uuid.UUID{"1": pid}, fantasyCalcSource, &FantasyCalcResult{})
	if stored := flushFantasyCalcBatch(t.Context(), conn, &batch); got != pid || !fresh || stored != 0 {
		t.Errorf("FantasyCalc: pid=%v fresh=%v stored=%d, want %v, fresh and not stored", got, fresh, stored, pid)
	}

	batch = pgx.Batch{}
	out := queueFPRankingRecord(&batch, map[string]any{
		"player_name": "A Player",
		"team_id":     "KC",
		"rank":        map[string]any{"ECR": map[string]any{"DYN": map[string]any{"ALL": float64(1)}}},
	}, map[string]uuid.UUID{"a player|KC": pid})
	if stored := sendBatchExec(t.Context(), conn, &batch, "test"); out.pid != pid || !out.matched || stored != 0 {
		t.Errorf("FantasyPros: %+v stored=%d, want pid %v, matched and not stored", out, stored, pid)
	}
}

// Each player has a ranking and a history statement; only rankings count.
func TestFlushFantasyCalcBatchCountsStoredRankings(t *testing.T) {
	if got := flushFantasyCalcBatch(t.Context(), &fakeBatchConn{}, queueIDs(1, 1, 2, 2, 3, 3)); got != 3 {
		t.Errorf("stored = %d, want 3", got)
	}
	if got := flushFantasyCalcBatch(t.Context(), &fakeBatchConn{bad: 2}, queueIDs(1, 1, 2, 2, 3, 3)); got != 2 {
		t.Errorf("stored = %d with one player rejected, want 2", got)
	}
}

// fpTestConfig builds a config whose FP secret resolves from a temp secrets
// dir, so fetchFPJSON can run against a stub server.
func fpTestConfig(t *testing.T, secret string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fantasypros-api"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FF_SECRETS_DIR", dir)
	// Mirror the yaml default tag, which zero-value configs don't apply.
	return &config.Config{FantasyPros: config.FantasyProsConfig{APIKeySecret: "fantasypros-api"}}
}

func TestFetchFPRankingsData(t *testing.T) {
	cfg := fpTestConfig(t, "test-key")
	s := NewFPRankingsSyncer(nil, cfg)
	var req *http.Request
	srv := stubJSONServer(t, http.StatusOK, `{"players":[{"player_name":"A"}]}`, &req)
	defer srv.Close()
	origFmt := fpRankingsURLFmt
	fpRankingsURLFmt = srv.URL + "/nfl/%s/rankings"
	defer func() { fpRankingsURLFmt = origFmt }()

	players, err := s.fetchFPRankingsData(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(players) != 1 {
		t.Fatalf("want 1 player, got %d", len(players))
	}
	wantPath := "/nfl/" + strconv.Itoa(fpRankingsSeason(time.Now())) + "/rankings"
	if req.URL.Path != wantPath {
		t.Fatalf("dynamic season path = %q, want %q", req.URL.Path, wantPath)
	}
	if got := req.Header.Get("X-Api-Key"); got != "test-key" {
		t.Fatalf("api key header missing: %q", got)
	}
	if got := req.URL.Query().Get("limit"); got != "500" {
		t.Fatalf("limit param missing: %q", got)
	}

	srv2 := stubJSONServer(t, http.StatusUnauthorized, "no key", nil)
	defer srv2.Close()
	fpRankingsURLFmt = srv2.URL
	if _, err := s.fetchFPRankingsData(t.Context()); !errors.Is(err, errFPRankingsHTTP) {
		t.Fatalf("want errFPRankingsHTTP, got %v", err)
	}
}

func TestBuildFPRankingsURL(t *testing.T) {
	// January still belongs to the season that started the year before.
	for _, tc := range []struct {
		now    time.Time
		season string
	}{
		{time.Date(2028, time.September, 1, 0, 0, 0, 0, time.UTC), "2028"},
		{time.Date(2028, time.December, 31, 0, 0, 0, 0, time.UTC), "2028"},
		{time.Date(2029, time.January, 1, 0, 0, 0, 0, time.UTC), "2028"},
		{time.Date(2029, time.January, 31, 0, 0, 0, 0, time.UTC), "2028"},
		{time.Date(2029, time.February, 1, 0, 0, 0, 0, time.UTC), "2029"},
	} {
		got := buildFPRankingsURL("https://api.fantasypros.com/public/v2/json/nfl/%s/rankings", tc.now)
		want := "https://api.fantasypros.com/public/v2/json/nfl/" + tc.season + "/rankings"
		if got != want {
			t.Errorf("%s: got %q, want %q", tc.now.Format(time.DateOnly), got, want)
		}
	}
	literal := "http://127.0.0.1:9999/test"
	if got := buildFPRankingsURL(literal, time.Now()); got != literal {
		t.Fatalf("literal URL altered: got %q, want %q", got, literal)
	}
}

func TestParseFPRankingRecord(t *testing.T) {
	// Missing rank / ECR / DYN / ALL must all return ok=false so they are not
	// counted as PlayersWithDyn or Unmatched.
	missingCases := []map[string]any{
		{},
		{"rank": map[string]any{}},
		{"rank": map[string]any{"ECR": map[string]any{}}},
		{"rank": map[string]any{"ECR": map[string]any{"DYN": map[string]any{}}}},
	}
	for i, rec := range missingCases {
		if _, ok := parseFPRankingRecord(rec); ok {
			t.Errorf("case %d: expected ok=false for missing DYN rank", i)
		}
	}

	// Valid DYN record with nil team_id produces empty team (not "<nil>") and falls back posRank to ALL.
	parsed, ok := parseFPRankingRecord(map[string]any{
		"player_name": "Ja'Marr Chase",
		"position_id": "WR",
		"team_id":     nil,
		"rank": map[string]any{
			"ECR": map[string]any{
				"DYN": map[string]any{
					"ALL": float64(2),
				},
			},
		},
	})
	if !ok {
		t.Fatal("expected valid DYN record to parse")
	}
	if parsed.team != "" {
		t.Errorf("nil team_id must be empty, got %q", parsed.team)
	}
	if parsed.overall != 2 || parsed.posRank == nil || *parsed.posRank != 2 {
		t.Errorf("ranks wrong: overall=%d posRank=%v", parsed.overall, parsed.posRank)
	}

	// FantasyPros writes JAC where the player table has Sleeper's JAX.
	parsed, ok = parseFPRankingRecord(map[string]any{
		"player_name": "Trevor Lawrence",
		"team_id":     "JAC",
		"rank":        map[string]any{"ECR": map[string]any{"DYN": map[string]any{"ALL": float64(49)}}},
	})
	if !ok || parsed.nameKey != "trevor lawrence|JAX" || parsed.team != "JAX" {
		t.Errorf("Jaguars key = %q team = %q, want Sleeper's JAX", parsed.nameKey, parsed.team)
	}
}

func TestMatchNameKey(t *testing.T) {
	mahomes, pitts, namesake := uuid.New(), uuid.New(), uuid.New()
	byNameTeam := map[string]uuid.UUID{
		"patrick mahomes|KC": mahomes,
		"kyle pitts sr.|ATL": pitts,
		"kyle pitts|ATL":     namesake,
	}
	for key, want := range map[string]uuid.UUID{
		"patrick mahomes|KC":     mahomes,
		"patrick mahomes ii|KC":  mahomes,
		"patrick mahomes jr.|KC": mahomes,
		"kyle pitts sr.|ATL":     pitts, // an exact match comes first
		"patrick mahomes ii|LV":  uuid.Nil,
		"patrick mahomes i|KC":   uuid.Nil,
	} {
		if got, ok := matchNameKey(byNameTeam, key); got != want || ok != (want != uuid.Nil) {
			t.Errorf("matchNameKey(%q) = %v, %v, want %v", key, got, ok, want)
		}
	}
}

func TestQueueFPRankingRecordMatchesNameWithSuffix(t *testing.T) {
	pid := uuid.New()
	out := queueFPRankingRecord(&pgx.Batch{}, map[string]any{
		"player_name": "Patrick Mahomes II",
		"team_id":     "KC",
		"rank":        map[string]any{"ECR": map[string]any{"DYN": map[string]any{"ALL": float64(63)}}},
	}, map[string]uuid.UUID{"patrick mahomes|KC": pid})
	if out.pid != pid || out.unmatched {
		t.Errorf("got %+v, want a match with %v", out, pid)
	}
}

func TestFetchFPInjuriesData(t *testing.T) {
	cfg := fpTestConfig(t, "test-key")
	s := NewFPInjuriesSyncer(nil, cfg)
	srv := stubJSONServer(t, http.StatusOK, `{"injuries":[{"name":"A"}]}`, nil)
	defer srv.Close()
	fpInjuriesURL = srv.URL
	defer func() { fpInjuriesURL = "https://api.fantasypros.com/public/v2/json/nfl/injuries" }()

	items, err := s.fetchFPInjuriesData(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("want 1 injury, got %d", len(items))
	}

	srv2 := stubJSONServer(t, http.StatusBadGateway, "down", nil)
	defer srv2.Close()
	fpInjuriesURL = srv2.URL
	if _, err := s.fetchFPInjuriesData(t.Context()); !errors.Is(err, errFPInjuriesHTTP) {
		t.Fatalf("want errFPInjuriesHTTP, got %v", err)
	}
}

func TestFetchFPJSONMissingSecret(t *testing.T) {
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	cfg := &config.Config{}
	var out map[string]any
	err := fetchFPJSON(t.Context(), http.DefaultClient, cfg, "http://unused", errFPRankingsHTTP, "req", "dec", &out)
	if err == nil || !strings.Contains(err.Error(), "get FP API key") {
		t.Fatalf("want secret error, got %v", err)
	}
}

func TestSyncFetchers_OversizedBodyRejected(t *testing.T) {
	origCap := maxSyncResponseBytes
	origDD := ddURL
	origFC := fcBase
	origFP := fpRankingsURLFmt
	t.Cleanup(func() {
		maxSyncResponseBytes = origCap
		ddURL = origDD
		fcBase = origFC
		fpRankingsURLFmt = origFP
	})

	maxSyncResponseBytes = 32
	oversized := `[{"name":"` + strings.Repeat("x", 200) + `"}]`
	srv := stubJSONServer(t, http.StatusOK, oversized, nil)
	defer srv.Close()

	ddURL = srv.URL
	if _, err := NewRankingsSyncer(nil).fetchRankingsData(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "decode rankings") {
		t.Fatalf("oversized rankings error = %v, want decode error", err)
	}

	fcBase = srv.URL
	if _, err := NewFantasyCalcSyncer(nil).fetchFantasyCalcData(t.Context(), models.FormatCombos[0]); err == nil ||
		!strings.Contains(err.Error(), "decode FantasyCalc") {
		t.Fatalf("oversized FantasyCalc error = %v, want decode error", err)
	}

	fpOversized := `{"players":[{"player_name":"` + strings.Repeat("y", 200) + `"}]}`
	fpSrv := stubJSONServer(t, http.StatusOK, fpOversized, nil)
	defer fpSrv.Close()
	fpRankingsURLFmt = fpSrv.URL
	cfg := fpTestConfig(t, "test-key")
	if _, err := NewFPRankingsSyncer(nil, cfg).fetchFPRankingsData(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "decode FP rankings") {
		t.Fatalf("oversized FP rankings error = %v, want decode error", err)
	}
}

func TestFetchFPRankingsData_CrossHostRedirectStripsAPIKey(t *testing.T) {
	origFP := fpRankingsURLFmt
	t.Cleanup(func() { fpRankingsURLFmt = origFP })

	var gotKey string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"players":[{"player_name":"A"}]}`))
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/rankings", http.StatusFound)
	}))
	defer origin.Close()

	fpRankingsURLFmt = origin.URL
	cfg := fpTestConfig(t, "fp-secret-key")
	players, err := NewFPRankingsSyncer(nil, cfg).fetchFPRankingsData(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(players) != 1 {
		t.Fatalf("want 1 player, got %d", len(players))
	}
	if gotKey != "" {
		t.Fatalf("X-Api-Key leaked across redirect hosts: %q", gotKey)
	}
}
