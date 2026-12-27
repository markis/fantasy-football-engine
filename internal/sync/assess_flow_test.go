package sync

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/db"
	"ff-engine/internal/llm"
	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// dossierLLM is a chat stub that records the prompts and has nothing to say
// about managers whose prompt contains "Silent".
type dossierLLM struct {
	client  *llm.Client
	mu      gosync.Mutex
	prompts []string
}

const (
	dueManagersSQL  = "SELECT DISTINCT lm.user_id"
	managerNameSQL  = "FROM sleeper_user WHERE user_id"
	leagueCountSQL  = "SELECT count(DISTINCT lm.league_id)"
	standingsSQL    = "SELECT COALESCE(sum(lm.wins)"
	tradeCountSQL   = "count(DISTINCT t.transaction_id) FILTER"
	pickCountSQL    = "a.asset_type = 'pick'"
	positionsSQL    = "GROUP BY p.position"
	signalUpsertSQL = "INSERT INTO leaguemate_signal"
	valuePlayersSQL = "SELECT p.sleeper_player_id, p.full_name, p.position, p.age"
)

var testLeagueFormats = map[string]models.LeagueFormat{
	"lg-redraft": {Name: "Redraft", NumQbs: 2, Type: models.LeagueTypeRedraft},
	"lg-1":       {Name: "1QB", NumQbs: 1, Market: new(1), Type: models.LeagueTypeDynasty},
	"lg-2a":      {Name: "SF A", NumQbs: 2, Market: new(2), Type: models.LeagueTypeDynasty},
	"lg-2b":      {Name: "SF B", NumQbs: 2, Market: new(2), Type: models.LeagueTypeDynasty},
	"lg-3":       {Name: "10T SF", NumQbs: 2, Market: new(3), Type: models.LeagueTypeDynasty},
}

func newTestTeamAssessor(pool *db.Pool, sleeperClient *sleeper.Client) *TeamAssessor {
	a := NewTeamAssessor(pool, sleeperClient)
	a.SetOwner(testOwnerID, testLeagueFormats)
	return a
}

func newDossierLLM(t *testing.T) *dossierLLM {
	t.Helper()
	d := &dossierLLM{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.prompts = append(d.prompts, string(body))
		d.mu.Unlock()
		reply := "Sell them youth."
		if strings.Contains(string(body), "Silent") {
			reply = " "
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+reply+`"}}]}`)
	}))
	t.Cleanup(server.Close)
	d.client = llm.New(llm.ProviderAgentgateway, server.URL, "test", "", 5*time.Second)
	return d
}

// signalScript scripts the assessor's reads for the given managers, all with a
// 6-3-1 record except "rookie", who has not played. Statements in overrides win.
func signalScript(managers []string, overrides ...wireStmt) []wireStmt {
	perUser := []uint32{pgtype.TextOID}
	counts := func(n int) []uint32 { return slices.Repeat([]uint32{pgtype.Int8OID}, n) }
	return append(overrides,
		wireStmt{
			match: dueManagersSQL, params: []uint32{pgtype.TextOID, pgtype.DateOID, pgtype.Int8OID}, cols: perUser,
			reply: func(wireCall) wireReply {
				var reply wireReply
				for _, id := range managers {
					reply.rows = append(reply.rows, []any{id})
				}
				return reply
			},
		},
		wireStmt{
			match: managerNameSQL, params: perUser, cols: []uint32{pgtype.TextOID, pgtype.TextOID},
			reply: func(call wireCall) wireReply {
				id, _ := call.args[0].(string)
				return wireReply{rows: [][]any{{id, "Name " + id}}}
			},
		},
		wireStmt{match: leagueCountSQL, params: perUser, cols: counts(1), reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{3}}}
		}},
		wireStmt{match: standingsSQL, params: perUser, cols: counts(3), reply: func(call wireCall) wireReply {
			if call.args[0] == "rookie" {
				return wireReply{rows: [][]any{{0, 0, 0}}}
			}
			return wireReply{rows: [][]any{{6, 3, 1}}}
		}},
		wireStmt{match: tradeCountSQL, params: perUser, cols: counts(2), reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{9, 2}}}
		}},
		wireStmt{match: pickCountSQL, params: perUser, cols: counts(3), reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{4, 5, -1}}}
		}},
		wireStmt{
			match: positionsSQL, params: []uint32{pgtype.TextOID, pgtype.TextArrayOID},
			cols:  []uint32{pgtype.TextOID, pgtype.Int8OID, pgtype.Float8OID},
			reply: func(wireCall) wireReply { return wireReply{rows: [][]any{{"RB", 14, 9.5}}} },
		},
		wireStmt{match: signalUpsertSQL},
	)
}

func TestLeaguemateAssessSnapshotsSignals(t *testing.T) {
	database := newWireDB(t, signalScript([]string{"alex", "Silent", "unsaved", "rookie"},
		wireStmt{match: signalUpsertSQL, reply: func(call wireCall) wireReply {
			return wireReply{fails: call.byCol["user_id"] == "unsaved"}
		}})...)
	chat := newDossierLLM(t)
	assessor := NewLeaguemateAssessor(database.pool, chat.client)
	assessor.SetUserID(testOwnerID)

	before := isoWeekStart(time.Now(), assessor.loc)
	result, err := assessor.Assess(t.Context(), -1)
	after := isoWeekStart(time.Now(), assessor.loc)
	if err != nil {
		t.Fatal(err)
	}
	// No dossier and no stored row both leave the manager for the next run.
	if want := (AssessResult{Assessed: 2, Status: "ok"}); *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}

	due := database.calls(dueManagersSQL)[0].args
	if due[0] != testOwnerID || due[2] != int64(12) {
		t.Errorf("read managers with %v, want owner left out and the default batch of 12", due)
	}
	if due[1] != before && due[1] != after {
		t.Errorf("looked for snapshots of %v, want this week's Monday %v", due[1], after)
	}

	saved := map[any]map[string]any{}
	for _, call := range database.calls(signalUpsertSQL) {
		saved[call.byCol["user_id"]] = call.byCol
	}
	if _, ok := saved["Silent"]; ok {
		t.Error("stored a snapshot without a dossier")
	}
	for column, want := range map[string]any{
		"snapshot_date": due[1], "username": "alex", "display_name": "Name alex",
		"leagues_count": int32(3), "win_pct": float32(0.6), "contender_score": int32(60),
		"trade_count": int32(9), "trade_count_30d": int32(2),
		"picks_acquired": int32(4), "picks_traded": int32(5), "net_firsts": int32(-1),
		"dossier": "Sell them youth.",
	} {
		if got := saved["alex"][column]; got != want {
			t.Errorf("alex: %s = %v (%T), want %v", column, got, got, want)
		}
	}
	// 0 would read as a winless team.
	if rookie := saved["rookie"]; rookie["win_pct"] != nil || rookie["contender_score"] != nil {
		t.Errorf("rookie: win_pct %v, contender_score %v, want NULL without games", rookie["win_pct"], rookie["contender_score"])
	}
}

// A dossier on half the signals would block the manager for the whole week.
func TestLeaguemateAssessSkipsManagerWithUnreadableSignals(t *testing.T) {
	for _, broken := range []string{managerNameSQL, leagueCountSQL, standingsSQL, tradeCountSQL, pickCountSQL, positionsSQL} {
		t.Run(broken, func(t *testing.T) {
			script := signalScript([]string{"alex", "blair"})
			for i := range script {
				if script[i].match != broken {
					continue
				}
				healthy := script[i].reply
				script[i].reply = func(call wireCall) wireReply {
					if call.args[0] == "alex" {
						return wireReply{fails: true}
					}
					return healthy(call)
				}
			}
			database := newWireDB(t, script...)
			chat := newDossierLLM(t)

			result, err := NewLeaguemateAssessor(database.pool, chat.client).Assess(t.Context(), 5)
			if err != nil {
				t.Fatal(err)
			}
			saved := database.calls(signalUpsertSQL)
			if result.Assessed != 1 || len(saved) != 1 || saved[0].byCol["user_id"] != "blair" {
				t.Errorf("assessed %d, saved %v, want only blair", result.Assessed, saved)
			}
			if len(chat.prompts) != 1 {
				t.Errorf("asked the LLM %d times, want once", len(chat.prompts))
			}
		})
	}
}

func TestLeaguemateAssessReportsCutOffManagerList(t *testing.T) {
	database := newWireDB(t, signalScript(nil, wireStmt{
		match: dueManagersSQL, params: []uint32{pgtype.TextOID, pgtype.DateOID, pgtype.Int8OID}, cols: []uint32{pgtype.TextOID},
		reply: func(wireCall) wireReply { return wireReply{rows: [][]any{{"alex"}}, fails: true} },
	})...)
	_, err := NewLeaguemateAssessor(database.pool, newDossierLLM(t).client).Assess(t.Context(), 5)
	wantWireError(t, err)
	if saved := database.calls(signalUpsertSQL); len(saved) != 0 {
		t.Errorf("saved %d snapshots after the failure", len(saved))
	}
}

func TestLeaguemateAssessorTimezoneSettings(t *testing.T) {
	a := NewLeaguemateAssessor(nil, nil)
	check := func(step, want string) {
		t.Helper()
		if got := a.loc.String(); got != want {
			t.Errorf("%s: timezone %s, want %s", step, got, want)
		}
	}
	check("default", "America/New_York")
	a.SetTimezone("Europe/Berlin")
	check("SetTimezone", "Europe/Berlin")
	a.SetTimezone("Not/AZone")
	check("invalid name", "Europe/Berlin")
	a.SetTimezone("")
	check("empty name", "Europe/Berlin")
	a.SetLocation(nil)
	check("nil location", "Europe/Berlin")
	a.SetLocation(time.UTC)
	check("SetLocation", "UTC")
}

func valuationStmt(rows ...[]any) wireStmt {
	return wireStmt{
		match:  valuePlayersSQL,
		params: []uint32{pgtype.TextOID, pgtype.Int4OID, pgtype.TextArrayOID},
		cols: []uint32{
			pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID,
			pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
		},
		reply: func(wireCall) wireReply { return wireReply{rows: rows} },
	}
}

func TestTeamAssessValuesEveryRosterPerLeagueFormat(t *testing.T) {
	routes := map[string]string{}
	wantMarkets := []int32{}
	var skipped string
	for _, id := range slices.Sorted(maps.Keys(testLeagueFormats)) {
		format := testLeagueFormats[id]
		path := "/league/" + id + "/rosters"
		switch {
		case format.Type == "redraft":
		case skipped == "":
			skipped = id
			routes[path] = `[{"roster_id":1,"owner_id":"someone-else","players":["9"]}]`
		case format.Market != nil:
			routes[path] = `[{"roster_id":1,"owner_id":"someone-else","players":["9"]},
				{"roster_id":2,"owner_id":"` + testOwnerID + `","players":["4046","6794"]}]`
			wantMarkets = append(wantMarkets, int32(*format.Market))
		}
	}
	database := newWireDB(t, valuationStmt())
	api := newWireSleeper(t, routes)

	result, err := newTestTeamAssessor(database.pool, api.client).Assess(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := (TeamAssessResult{LeaguesAssessed: len(wantMarkets), Status: "ok"}); *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}
	valued := database.calls(valuePlayersSQL)
	markets := make([]int32, 0, len(valued))
	for _, call := range valued {
		if call.args[0] != "FantasyCalc" || !slices.Equal(call.args[2].([]any), []any{"9", "4046", "6794"}) {
			t.Errorf("valued %v, want the players of the whole league on FantasyCalc", call.args)
		}
		markets = append(markets, call.args[1].(int32))
	}
	slices.Sort(markets)
	slices.Sort(wantMarkets)
	if !slices.Equal(markets, wantMarkets) {
		t.Errorf("valued on markets %v, want each league's own: %v", markets, wantMarkets)
	}
	if got, want := len(api.requested("/rosters")), len(wantMarkets)+1; got != want {
		t.Errorf("read rosters of %d leagues, want %d (no redraft leagues)", got, want)
	}
}

// The same players make a contender in one league and a weak team in another.
func TestTeamAssessComparesWithTheLeague(t *testing.T) {
	database := newWireDB(t, valuationStmt(
		[]any{"mine", "Mine", "RB", 28, 6000, nil, nil}, // half of the value is left with age
		[]any{"better", "Better", "WR", 24, 9000, nil, nil},
		[]any{"best", "Best", "WR", 25, 9500, nil, nil},
		[]any{"worse", "Worse", "WR", 24, 2000, nil, nil},
		[]any{"worst", "Worst", "TE", 24, 1000, nil, nil},
	))
	const mine = `{"roster_id":1,"owner_id":"` + testOwnerID + `","players":["mine"]}`
	api := newWireSleeper(t, map[string]string{
		"/league/weak/rosters":   `[` + mine + `,{"roster_id":2,"players":["worse"]},{"roster_id":3,"players":["worst"]}]`,
		"/league/strong/rosters": `[` + mine + `,{"roster_id":2,"players":["better"]},{"roster_id":3,"players":["best"]}]`,
	})
	assessor := NewTeamAssessor(database.pool, api.client)
	assessor.SetOwner(testOwnerID, map[string]models.LeagueFormat{"weak": {Market: new(1)}, "strong": {Market: new(1)}})
	logs := captureLogs(t)
	if _, err := assessor.Assess(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"league_id=weak source=FantasyCalc market=1 sf=false win_now=6000 win_now_rank=1 future=3000 future_rank=1 teams=3 zone=CONTENDER",
		"league_id=strong source=FantasyCalc market=1 sf=false win_now=6000 win_now_rank=3 future=3000 future_rank=3 teams=3 zone=TANKING",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in:\n%s", want, logs)
		}
	}
}

func TestTeamAssessFailsWithoutReadableRosters(t *testing.T) {
	routes := map[string]string{}
	for id := range testLeagueFormats {
		routes["/league/"+id+"/rosters"] = `not json`
	}
	result, err := newTestTeamAssessor(newWireDB(t).pool, newWireSleeper(t, routes).client).Assess(t.Context())
	if err == nil || result.LeaguesAssessed != 0 {
		t.Errorf("got %+v, %v, want no league assessed and an error", result, err)
	}
}

func TestValuePlayersPicksColumnOfFormat(t *testing.T) {
	database := newWireDB(t, valuationStmt(
		[]any{"4046", "Patrick Mahomes", "QB", 31, 5000, 9000, 4000},
		[]any{"1", nil, nil, nil, nil, nil, nil},
	))
	a := NewTeamAssessor(database.pool, nil)
	for _, tt := range []struct {
		useSF bool
		want  float64
	}{{false, 5000}, {true, 9000}} {
		got, err := a.valuePlayers(t.Context(), []string{"4046", "1"}, "Dynasty Daddy", 14, tt.useSF)
		if err != nil || len(got) != 2 {
			t.Fatalf("useSF %v: valued %d players, %v; want 2", tt.useSF, len(got), err)
		}
		qb := got["4046"]
		if qb.tradeValue != tt.want || qb.position != "QB" || qb.fullName != "Patrick Mahomes" || qb.age == nil || *qb.age != 31 {
			t.Errorf("useSF %v: got %+v, want value %v", tt.useSF, *qb, tt.want)
		}
		if unranked := got["1"]; unranked.tradeValue != 0 || unranked.age != nil || unranked.position != "" {
			t.Errorf("useSF %v: unranked player = %+v, want no value", tt.useSF, *unranked)
		}
	}
	if got, err := a.valuePlayers(t.Context(), nil, "Dynasty Daddy", 14, false); err != nil || len(got) != 0 {
		t.Errorf("no players: got %v, %v", got, err)
	}
	if n := len(database.calls(valuePlayersSQL)); n != 2 {
		t.Errorf("%d queries, want none for an empty roster", n)
	}
}
