package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

type fakeLeagueRow struct {
	leagueID       string
	name           string
	isMarkisLeague bool
	discoveredVia  any
}

type fakeUserRow struct {
	userID      string
	username    string
	displayName string
	isMarkis    bool
}

type managerKey struct {
	leagueID string
	rosterID int
	userID   string
}

type fakeManagerRow struct {
	leagueID string
	userID   string
	rosterID int
	teamName string
	coOwner  bool
	isMarkis bool
	wins     *int
	losses   *int
	ties     *int
	fpts     *float32
}

type playerKey struct {
	leagueID string
	rosterID int
	playerID string
}

type fakePlayerRow struct {
	leagueID string
	rosterID int
	playerID string
	slot     string
}

// fakeLeaguemateDB simulates Postgres tables and transactions for unit tests,
// including FK checks against league and sleeper_user, the rejection of NUL in
// text, and atomic commit/rollback.
type fakeLeaguemateDB struct {
	mu            sync.Mutex
	leagues       map[string]fakeLeagueRow
	users         map[string]fakeUserRow
	managers      map[managerKey]fakeManagerRow
	rosterPlayers map[playerKey]fakePlayerRow
	commits       int
	rollbacks     int
	failOnSQL     string // "COMMIT" fails the commit itself
	onCommit      func() // called after each successful commit
}

func newFakeLeaguemateDB() *fakeLeaguemateDB {
	return &fakeLeaguemateDB{
		leagues:       make(map[string]fakeLeagueRow),
		users:         make(map[string]fakeUserRow),
		managers:      make(map[managerKey]fakeManagerRow),
		rosterPlayers: make(map[playerKey]fakePlayerRow),
	}
}

var (
	errFakeInjected = errors.New("injected fake DB error")
	errFakeMissing  = errors.New("foreign key violation: missing sleeper_user")
	errFakeNoLeague = errors.New("foreign key violation: missing league")
	errFakeBadSQL   = errors.New("statement not known to the fake")
	errFakeNUL      = errors.New("invalid byte sequence for encoding UTF8: 0x00")
)

// snapshotSQL lists the statements of a league snapshot with whitespace
// collapsed. The fake does not interpret SQL, so it accepts only these texts.
var snapshotSQL = []string{
	"DELETE FROM league_manager WHERE league_id = $1",
	"INSERT INTO league_manager ( league_id, user_id, roster_id, team_name, co_owner, is_markis," +
		" wins, losses, ties, fpts, last_synced_at )" +
		" VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, now())" +
		" ON CONFLICT (league_id, roster_id, user_id) DO UPDATE SET" +
		" team_name = EXCLUDED.team_name, co_owner = EXCLUDED.co_owner, is_markis = EXCLUDED.is_markis," +
		" wins = EXCLUDED.wins, losses = EXCLUDED.losses, ties = EXCLUDED.ties, fpts = EXCLUDED.fpts," +
		" last_synced_at = now()",
	"DELETE FROM leaguemate_roster_player WHERE league_id = $1",
	"INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id, slot, snapshot_at)" +
		" VALUES ($1, $2, $3, $4, now())" +
		" ON CONFLICT (league_id, roster_id, sleeper_player_id) DO UPDATE SET slot = EXCLUDED.slot, snapshot_at = now()",
}

// reject returns the error that sql must fail with before it changes anything.
func (db *fakeLeaguemateDB) reject(ctx context.Context, sql string, args []any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if db.failOnSQL != "" && strings.Contains(sql, db.failOnSQL) {
		return errFakeInjected
	}
	for _, arg := range args {
		if ptr, ok := arg.(*string); ok && ptr != nil {
			arg = *ptr
		}
		if text, ok := arg.(string); ok && strings.Contains(text, "\x00") {
			return errFakeNUL
		}
	}
	return nil
}

func (db *fakeLeaguemateDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.reject(ctx, sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	switch {
	case strings.Contains(sql, "INSERT INTO league ("):
		id := args[0].(string)
		name := ""
		if ptr := args[1].(*string); ptr != nil {
			name = *ptr
		}
		isMarkis := args[12].(bool)
		prev, ok := db.leagues[id]
		if ok {
			isMarkis = prev.isMarkisLeague || isMarkis
		}
		db.leagues[id] = fakeLeagueRow{
			leagueID:       id,
			name:           name,
			isMarkisLeague: isMarkis,
			discoveredVia:  args[13],
		}
	case strings.Contains(sql, "INSERT INTO sleeper_user"):
		uid := args[0].(string)
		uname := args[1].(string)
		dname := args[2].(string)
		isMarkis := args[4].(bool)
		if prev, ok := db.users[uid]; ok {
			if uname == "" {
				uname = prev.username
			}
			if dname == "" {
				dname = prev.displayName
			}
			isMarkis = prev.isMarkis || isMarkis
		}
		db.users[uid] = fakeUserRow{
			userID:      uid,
			username:    uname,
			displayName: dname,
			isMarkis:    isMarkis,
		}
	}
	return pgconn.CommandTag{}, nil
}

func (db *fakeLeaguemateDB) Begin(_ context.Context) (sqlTx, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return &fakeLeaguemateTx{
		db:            db,
		managers:      maps.Clone(db.managers),
		rosterPlayers: maps.Clone(db.rosterPlayers),
	}, nil
}

type fakeLeaguemateTx struct {
	db            *fakeLeaguemateDB
	managers      map[managerKey]fakeManagerRow
	rosterPlayers map[playerKey]fakePlayerRow
}

func (tx *fakeLeaguemateTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	if err := tx.db.reject(ctx, sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	if !slices.Contains(snapshotSQL, strings.Join(strings.Fields(sql), " ")) {
		return pgconn.CommandTag{}, fmt.Errorf("%w: %s", errFakeBadSQL, sql)
	}
	if _, ok := tx.db.leagues[args[0].(string)]; !ok && strings.Contains(sql, "INSERT") {
		return pgconn.CommandTag{}, fmt.Errorf("%w: %v", errFakeNoLeague, args[0])
	}
	switch {
	case strings.Contains(sql, "DELETE FROM league_manager"):
		leagueID := args[0].(string)
		for k := range tx.managers {
			if k.leagueID == leagueID {
				delete(tx.managers, k)
			}
		}
	case strings.Contains(sql, "INSERT INTO league_manager"):
		uid := args[1].(string)
		if _, ok := tx.db.users[uid]; !ok {
			return pgconn.CommandTag{}, fmt.Errorf("%w: %s", errFakeMissing, uid)
		}
		row := fakeManagerRow{
			leagueID: args[0].(string),
			userID:   uid,
			rosterID: args[2].(int),
			teamName: args[3].(string),
			coOwner:  args[4].(bool),
			isMarkis: args[5].(bool),
			wins:     args[6].(*int),
			losses:   args[7].(*int),
			ties:     args[8].(*int),
			fpts:     args[9].(*float32),
		}
		tx.managers[managerKey{leagueID: row.leagueID, rosterID: row.rosterID, userID: row.userID}] = row
	case strings.Contains(sql, "DELETE FROM leaguemate_roster_player"):
		leagueID := args[0].(string)
		for k := range tx.rosterPlayers {
			if k.leagueID == leagueID {
				delete(tx.rosterPlayers, k)
			}
		}
	case strings.Contains(sql, "INSERT INTO leaguemate_roster_player"):
		row := fakePlayerRow{
			leagueID: args[0].(string),
			rosterID: args[1].(int),
			playerID: args[2].(string),
			slot:     args[3].(string),
		}
		tx.rosterPlayers[playerKey{leagueID: row.leagueID, rosterID: row.rosterID, playerID: row.playerID}] = row
	}
	return pgconn.CommandTag{}, nil
}

func (tx *fakeLeaguemateTx) Commit(_ context.Context) error {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	if tx.db.failOnSQL == "COMMIT" {
		return errFakeInjected
	}
	tx.db.managers = tx.managers
	tx.db.rosterPlayers = tx.rosterPlayers
	tx.db.commits++
	if tx.db.onCommit != nil {
		tx.db.onCommit()
	}
	return nil
}

func (tx *fakeLeaguemateTx) Rollback(_ context.Context) error {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	tx.db.rollbacks++
	return nil
}

func assertIntPtr(t *testing.T, label string, got *int, want int) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %d", label, want)
	}
	if *got != want {
		t.Fatalf("%s: got %d, want %d", label, *got, want)
	}
}

func assertFloat32Ptr(t *testing.T, label string, got *float32, want float32) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %.2f", label, want)
	}
	if math.Abs(float64(*got-want)) > 0.01 {
		t.Fatalf("%s: got %.2f, want %.2f", label, *got, want)
	}
}

func TestExtractRosterStandings(t *testing.T) {
	t.Run("full settings with fpts_decimal", func(t *testing.T) {
		st := extractRosterStandings(map[string]any{
			"wins":         float64(5),
			"losses":       float64(9),
			"ties":         float64(1),
			"fpts":         float64(1617),
			"fpts_decimal": float64(78),
		})
		assertIntPtr(t, "wins", st.wins, 5)
		assertIntPtr(t, "losses", st.losses, 9)
		assertIntPtr(t, "ties", st.ties, 1)
		assertFloat32Ptr(t, "fpts", st.fpts, 1617.78)
	})

	t.Run("integer fpts without decimal", func(t *testing.T) {
		st := extractRosterStandings(map[string]any{
			"wins":   10,
			"losses": 4,
			"ties":   0,
			"fpts":   1420,
		})
		assertIntPtr(t, "wins", st.wins, 10)
		assertIntPtr(t, "losses", st.losses, 4)
		assertIntPtr(t, "ties", st.ties, 0)
		assertFloat32Ptr(t, "fpts", st.fpts, 1420.0)
	})

	t.Run("zero preseason standings stay non-nil", func(t *testing.T) {
		st := extractRosterStandings(map[string]any{
			"wins":   float64(0),
			"losses": float64(0),
			"ties":   float64(0),
			"fpts":   float64(0),
		})
		assertIntPtr(t, "wins", st.wins, 0)
		assertIntPtr(t, "losses", st.losses, 0)
		assertIntPtr(t, "ties", st.ties, 0)
		assertFloat32Ptr(t, "fpts", st.fpts, 0)
	})

	t.Run("string and json.Number values", func(t *testing.T) {
		st := extractRosterStandings(map[string]any{
			"wins":         json.Number("7"),
			"losses":       "6",
			"ties":         "0",
			"fpts":         json.Number("1500"),
			"fpts_decimal": "25",
		})
		assertIntPtr(t, "wins", st.wins, 7)
		assertIntPtr(t, "losses", st.losses, 6)
		assertIntPtr(t, "ties", st.ties, 0)
		assertFloat32Ptr(t, "fpts", st.fpts, 1500.25)
	})

	t.Run("nil or empty settings yield nil pointers", func(t *testing.T) {
		for _, in := range []map[string]any{nil, {}} {
			st := extractRosterStandings(in)
			if st.wins != nil || st.losses != nil || st.ties != nil || st.fpts != nil {
				t.Fatalf("expected all nil standings for %#v, got %+v", in, st)
			}
		}
	})
}

func TestRosterCoOwnerIDs(t *testing.T) {
	coLegacy := sleeper.FlexString("u4")
	coDup := sleeper.FlexString("u2")
	coSameAsOwner := sleeper.FlexString("owner1")

	r := &sleeper.Roster{
		CoOwners:  sleeper.FlexStringSlice{"owner1", "u2", "", nilStr, "u3", "u2"},
		CoOwnerID: &coLegacy,
	}
	got := rosterCoOwnerIDs(r, "owner1")
	want := []string{"u2", "u3", "u4"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Legacy co_owner_id duplicated with co_owners or ownerID is skipped.
	r2 := &sleeper.Roster{CoOwners: sleeper.FlexStringSlice{"u2"}, CoOwnerID: &coDup}
	if g := rosterCoOwnerIDs(r2, "owner1"); len(g) != 1 || g[0] != "u2" {
		t.Fatalf("dup co_owner_id: got %v, want [u2]", g)
	}
	r3 := &sleeper.Roster{CoOwnerID: &coSameAsOwner}
	if g := rosterCoOwnerIDs(r3, "owner1"); len(g) != 0 {
		t.Fatalf("co_owner_id == owner: got %v, want []", g)
	}
}

func TestBuildUserMapFiltersEmptyUserID(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, nil)

	empty := sleeper.FlexString("")
	sentinel := sleeper.FlexString(nilStr)
	valid := sleeper.FlexString("u123")
	dname := sleeper.FlexString("Alice")

	users := []sleeper.User{
		{UserID: nil, DisplayName: &dname},
		{UserID: &empty, DisplayName: &dname},
		{UserID: &sentinel, DisplayName: &dname},
		{UserID: &valid, DisplayName: &dname},
	}

	got := syncer.buildUserMap(context.Background(), users)
	if len(got) != 1 {
		t.Fatalf("userMap len: got %d, want 1 (%v)", len(got), got)
	}
	if _, ok := got["u123"]; !ok {
		t.Fatalf("expected u123 in userMap, got %v", got)
	}
	if len(fakeDB.users) != 1 {
		t.Fatalf("sleeper_user count: got %d, want 1 (%v)", len(fakeDB.users), fakeDB.users)
	}
	if _, ok := fakeDB.users[""]; ok {
		t.Fatal("empty user_id must never be inserted into sleeper_user")
	}
}

func newMockSleeperServer(t *testing.T, routes map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		val, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if raw, isRaw := val.(string); isRaw {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(raw))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(val); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func buildMultiLeagueTestRoutes() map[string]any {
	routes := make(map[string]any)
	markisLeagues := make([]map[string]any, 0, 5)
	for i := 1; i <= 5; i++ {
		lid := fmt.Sprintf("m%d", i)
		markisLeagues = append(markisLeagues, map[string]any{
			"league_id":     lid,
			"name":          fmt.Sprintf("Markis League %d", i),
			"season":        "2026",
			"status":        "in_season",
			"total_rosters": 4,
		})
		rosters := []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  models.MarkisUserID,
				"players":   []string{"p_markis"},
				"starters":  []string{"p_markis"},
				"settings":  map[string]any{"wins": 8, "losses": 2, "ties": 0, "fpts": 1200},
			},
		}
		users := []map[string]any{
			{"user_id": models.MarkisUserID, "display_name": "Markis"},
		}
		for j := 1; j <= 3; j++ {
			uid := fmt.Sprintf("u%d_%d", i, j)
			if uid == "u2_1" {
				uid = "u1_1" // shared by m1 and m2
			}
			rosters = append(rosters, map[string]any{
				"roster_id": j + 1,
				"owner_id":  uid,
				"players":   []string{"p_" + uid},
				"starters":  []string{"p_" + uid},
				"settings":  map[string]any{"wins": j, "losses": 10 - j, "ties": 0, "fpts": 1000 + j*10},
			})
			users = append(users, map[string]any{"user_id": uid, "display_name": "Mgr " + uid})
			addDiscoveredRoutesForManager(routes, uid, uid == "u1_1")
		}
		routes["/league/"+lid+"/rosters"] = rosters
		routes["/league/"+lid+"/users"] = users
	}
	routes["/user/"+models.MarkisUserID+"/leagues/nfl/2026"] = markisLeagues
	return routes
}

func addDiscoveredRoutesForManager(routes map[string]any, uid string, includeSharedMarkisLeague bool) {
	others := make([]map[string]any, 0, 6)
	if includeSharedMarkisLeague {
		others = append(others, map[string]any{"league_id": "m2", "name": "Markis League 2", "season": "2026"})
	}
	for k := 1; k <= 5; k++ {
		dlid := fmt.Sprintf("d_%s_%d", uid, k)
		others = append(others, map[string]any{
			"league_id": dlid,
			"name":      "Discovered " + dlid,
			"season":    "2026",
		})
		routes["/league/"+dlid+"/rosters"] = []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  uid,
				"players":   []string{"dp_" + dlid},
				"settings":  map[string]any{"wins": 4, "losses": 6, "ties": 0, "fpts": 950},
			},
		}
		routes["/league/"+dlid+"/users"] = []map[string]any{
			{"user_id": uid, "display_name": "Mgr " + uid},
		}
	}
	routes["/user/"+uid+"/leagues/nfl/2026"] = others
}

func assertAllMarkisLeaguesSynced(t *testing.T, fakeDB *fakeLeaguemateDB, count int) {
	t.Helper()
	for i := 1; i <= count; i++ {
		lid := fmt.Sprintf("m%d", i)
		lg, ok := fakeDB.leagues[lid]
		if !ok {
			t.Fatalf("Markis league %s was skipped!", lid)
		}
		if !lg.isMarkisLeague {
			t.Fatalf("Markis league %s has is_markis_league=false", lid)
		}
	}
	for lid, lg := range fakeDB.leagues {
		if lg.isMarkisLeague && lg.discoveredVia != nil {
			t.Fatalf("league %s discovered via %v has is_markis_league=true", lid, lg.discoveredVia)
		}
	}
}

func TestLeaguemateSyncMultiLeagueNoQuadraticExplosion(t *testing.T) {
	// Markis has 5 leagues (m1..m5), each with 3 leaguemates (u1_1..u5_3, with
	// u1_1 taking u2_1's place in m2), and each leaguemate has 5 other leagues.
	// Previously, discoveredLeagues += len(seenLeagues) exploded past
	// maxLeagues (15) on m1 and broke out of the outer loop before m2..m5.
	srv := newMockSleeperServer(t, buildMultiLeagueTestRoutes())

	t.Run("default maxLeagues=15 syncs all 5 Markis leagues plus 15 discovered", func(t *testing.T) {
		fakeDB := newFakeLeaguemateDB()
		syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv.URL))

		res, err := syncer.Sync(context.Background(), 15, "2026")
		if err != nil {
			t.Fatalf("Sync error: %v", err)
		}
		if res.LeaguesSeen != 20 || res.Status != "ok" {
			t.Fatalf("got %+v, want 20 leagues (5 Markis + 15 discovered) and status ok", res)
		}
		assertAllMarkisLeaguesSynced(t, fakeDB, 5)

		// Per-manager cap of 3 means u1_1 can contribute at most 3 discovered leagues.
		u1Discovered := 0
		for lid, lg := range fakeDB.leagues {
			if strings.HasPrefix(lid, "d_u1_1_") && lg.discoveredVia == "u1_1" {
				u1Discovered++
			}
		}
		if u1Discovered != maxOtherLeaguesPerManager {
			t.Fatalf("u1_1 discovered leagues: got %d, want %d", u1Discovered, maxOtherLeaguesPerManager)
		}
	})

	t.Run("small maxLeagues=2 never skips Markis own leagues", func(t *testing.T) {
		fakeDB := newFakeLeaguemateDB()
		syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv.URL))

		res, err := syncer.Sync(context.Background(), 2, "2026")
		if err != nil {
			t.Fatalf("Sync error: %v", err)
		}
		if res.LeaguesSeen != 7 {
			t.Fatalf("LeaguesSeen: got %d, want 7 (5 Markis + 2 discovered)", res.LeaguesSeen)
		}
		assertAllMarkisLeaguesSynced(t, fakeDB, 5)
	})

	for _, tc := range []struct {
		name, brokenRoute string
		wantLeagues       int
	}{
		{"failed discovered league uses its slot but is not counted", "/league/d_u1_1_1/rosters", 19},
		{"failed league list leaves its slots to the next leaguemate", "/user/u1_1/leagues/nfl/2026", 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := buildMultiLeagueTestRoutes()
			routes[tc.brokenRoute] = "{invalid-json"
			syncer := newLeaguemateSyncerWithDB(newFakeLeaguemateDB(), sleeper.New(newMockSleeperServer(t, routes).URL))

			res, err := syncer.Sync(context.Background(), 15, "2026")
			if err != nil {
				t.Fatalf("Sync error: %v", err)
			}
			if res.LeaguesSeen != tc.wantLeagues || res.Status != statusPartial {
				t.Fatalf("got %+v, want %d leagues and status partial", res, tc.wantLeagues)
			}
		})
	}
}

func TestLeaguemateSyncStopsWhenContextEnds(t *testing.T) {
	// Markis's leagues m1 and m2 have one leaguemate each, u1 and u2.
	routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{{"league_id": "m1"}, {"league_id": "m2"}},
	}
	for _, n := range []string{"1", "2"} {
		routes["/league/m"+n+"/rosters"] = []map[string]any{{"roster_id": 1, "owner_id": "u" + n}}
		routes["/league/m"+n+"/users"] = []map[string]any{{"user_id": "u" + n}}
		addDiscoveredRoutesForManager(routes, "u"+n, false)
	}
	srv := newMockSleeperServer(t, routes)

	for _, commits := range []int{
		1, // among Markis's leagues
		2, // before the first leaguemate is looked up
		3, // among a leaguemate's leagues
	} {
		t.Run(fmt.Sprintf("after %d leagues", commits), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fakeDB := newFakeLeaguemateDB()
			fakeDB.onCommit = func() {
				if fakeDB.commits == commits {
					cancel()
				}
			}
			syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv.URL))

			start := time.Now()
			if _, err := syncer.Sync(ctx, 15, "2026"); !errors.Is(err, context.Canceled) {
				t.Fatalf("got error %v, want context.Canceled", err)
			}
			if fakeDB.commits != commits {
				t.Fatalf("got %d leagues stored, want %d", fakeDB.commits, commits)
			}
			// Neither the loops nor the client's retries may go on with a dead ctx.
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("Sync went on for %v", took)
			}
		})
	}
}

func TestLeaguemateSyncDiscoversViaOpponentsOnly(t *testing.T) {
	routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{{"league_id": "m1"}},
		"/league/m1/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": models.MarkisUserID, "co_owners": []string{"u_partner"}},
			{"roster_id": 2, "owner_id": "u_boss", "co_owners": []string{models.MarkisUserID}},
			{"roster_id": 3, "owner_id": "u_rival", "co_owners": []string{"u_rival_co"}},
		},
		"/league/m1/users": []map[string]any{{"user_id": models.MarkisUserID}},
	}
	for _, uid := range []string{"u_partner", "u_boss", "u_rival", "u_rival_co"} {
		addDiscoveredRoutesForManager(routes, uid, false)
	}
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(newMockSleeperServer(t, routes).URL))
	if _, err := syncer.Sync(context.Background(), 15, "2026"); err != nil {
		t.Fatalf("Sync error: %v", err)
	}

	got := make(map[any]int)
	for _, lg := range fakeDB.leagues {
		got[lg.discoveredVia]++
	}
	want := map[any]int{nil: 1, "u_rival": 3, "u_rival_co": 3}
	if !maps.Equal(got, want) {
		t.Fatalf("leagues per discovering manager: got %v, want %v", got, want)
	}
}

func TestLeaguemateSyncStripsNULFromNames(t *testing.T) {
	routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{
			{"league_id": "m1", "name": "My\x00 League"},
		},
		"/league/m1/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": models.MarkisUserID, "players": []string{"p1"}},
			{"roster_id": 2, "owner_id": "u_alice", "metadata": map[string]any{"team_name": "Alice\x00 Squad"}},
		},
		"/league/m1/users": []map[string]any{
			{
				"user_id":      models.MarkisUserID,
				"username":     "mar\x00kis",
				"display_name": "Mar\x00kis",
				"avatar":       "a1\x00b2",
				"metadata":     map[string]any{"team_name": "Markis\x00 Squad"},
			},
		},
		"/user/u_alice/leagues/nfl/2026": []map[string]any{},
	}
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(newMockSleeperServer(t, routes).URL))
	if _, err := syncer.Sync(context.Background(), 15, "2026"); err != nil {
		t.Fatalf("Sync error: %v", err)
	}

	got := []string{
		fakeDB.leagues["m1"].name,
		fakeDB.users[models.MarkisUserID].username,
		fakeDB.users[models.MarkisUserID].displayName,
		fakeDB.managers[managerKey{"m1", 1, models.MarkisUserID}].teamName,
		fakeDB.managers[managerKey{"m1", 2, "u_alice"}].teamName,
	}
	want := []string{"My League", "markis", "Markis", "Markis Squad", "Alice Squad"}
	if !slices.Equal(got, want) {
		t.Fatalf("stored names: got %q, want %q", got, want)
	}
}

func TestBuildLeagueSnapshotKeepsPlayersOfOwnerlessRoster(t *testing.T) {
	managers, players := buildLeagueSnapshot("m1", models.MarkisUserID, []sleeper.Roster{
		{RosterID: 3, Players: sleeper.FlexStringSlice{"p1", "p2"}, Reserve: sleeper.FlexStringSlice{"p2"}},
	}, nil)
	if len(managers) != 0 {
		t.Fatalf("managers: got %+v, want none", managers)
	}
	want := []rosterPlayerRow{
		{leagueID: "m1", rosterID: 3, sleeperPlayerID: "p1", slot: "bench"},
		{leagueID: "m1", rosterID: 3, sleeperPlayerID: "p2", slot: "reserve"},
	}
	if !slices.Equal(players, want) {
		t.Fatalf("players: got %+v, want %+v", players, want)
	}
}

func TestLeaguemateSyncReplacesStaleRosterPlayersAndDepartedManagers(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()

	// Run 1: Markis league m1 + discovered league d1.
	run1Routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{
			{"league_id": "m1", "name": "My League", "season": "2026"},
		},
		"/league/m1/rosters": []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  models.MarkisUserID,
				"players":   []string{"p1", "p2"},
				"starters":  []string{"p1"},
				"settings":  map[string]any{"wins": 3, "losses": 1, "ties": 0, "fpts": 500, "fpts_decimal": 50},
			},
			{
				"roster_id": 2,
				"owner_id":  "u_alice",
				"players":   []string{"p10"},
				"settings":  map[string]any{"wins": 2, "losses": 2, "ties": 0, "fpts": 450},
			},
			{
				"roster_id": 3,
				"owner_id":  "u_departed",
				"players":   []string{"p_gone"},
				"settings":  map[string]any{"wins": 1, "losses": 3, "ties": 0, "fpts": 400},
			},
		},
		"/league/m1/users": []map[string]any{
			{"user_id": models.MarkisUserID, "display_name": "Markis"},
			{"user_id": "u_alice", "display_name": "Alice"},
			{"user_id": "u_departed", "display_name": "Departed"},
		},
		"/user/u_alice/leagues/nfl/2026": []map[string]any{
			{"league_id": "d1", "name": "Alice Other", "season": "2026"},
		},
		"/user/u_departed/leagues/nfl/2026": []map[string]any{},
		"/league/d1/rosters": []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  "u_alice",
				"players":   []string{"dp1", "dp_dropped"},
				"settings":  map[string]any{"wins": 4, "losses": 0, "ties": 0, "fpts": 600},
			},
			{
				"roster_id": 2,
				"owner_id":  "u_d1_gone",
				"players":   []string{"dp_old"},
				"settings":  map[string]any{"wins": 0, "losses": 4, "ties": 0, "fpts": 300},
			},
		},
		"/league/d1/users": []map[string]any{
			{"user_id": "u_alice", "display_name": "Alice"},
			{"user_id": "u_d1_gone", "display_name": "Old D1 Owner"},
		},
	}

	srv1 := newMockSleeperServer(t, run1Routes)
	syncer1 := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv1.URL))
	if _, err := syncer1.Sync(context.Background(), 15, "2026"); err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}

	// Verify Run 1 state populated.
	if _, ok := fakeDB.rosterPlayers[playerKey{"m1", 1, "p2"}]; !ok {
		t.Fatal("Run 1 missing m1/1/p2")
	}
	if _, ok := fakeDB.rosterPlayers[playerKey{"d1", 1, "dp_dropped"}]; !ok {
		t.Fatal("Run 1 missing d1/1/dp_dropped")
	}
	if _, ok := fakeDB.managers[managerKey{"m1", 3, "u_departed"}]; !ok {
		t.Fatal("Run 1 missing m1/3/u_departed")
	}

	// Run 2: p2 traded from Markis (roster 1) to Alice (roster 2), u_departed
	// leaves m1, dp_dropped dropped in d1, u_d1_gone replaced by u_new in d1.
	run2Routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{
			{"league_id": "m1", "name": "My League", "season": "2026"},
		},
		"/league/m1/rosters": []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  models.MarkisUserID,
				"players":   []string{"p1", "p3"},
				"starters":  []string{"p1"},
				"settings":  map[string]any{"wins": 4, "losses": 1, "ties": 0, "fpts": 620, "fpts_decimal": 25},
			},
			{
				"roster_id": 2,
				"owner_id":  "u_alice",
				"players":   []string{"p10", "p2"},
				"settings":  map[string]any{"wins": 3, "losses": 2, "ties": 0, "fpts": 570},
			},
			{
				"roster_id": 3,
				"owner_id":  nil,
				"players":   []string{},
			},
		},
		"/league/m1/users": []map[string]any{
			{"user_id": models.MarkisUserID, "display_name": "Markis"},
			{"user_id": "u_alice", "display_name": "Alice"},
		},
		"/user/u_alice/leagues/nfl/2026": []map[string]any{
			{"league_id": "d1", "name": "Alice Other", "season": "2026"},
		},
		"/league/d1/rosters": []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  "u_alice",
				"players":   []string{"dp1"},
				"settings":  map[string]any{"wins": 5, "losses": 0, "ties": 0, "fpts": 740},
			},
			{
				"roster_id": 2,
				"owner_id":  "u_new",
				"players":   []string{"dp_new"},
				"settings":  map[string]any{"wins": 1, "losses": 4, "ties": 0, "fpts": 410},
			},
		},
		"/league/d1/users": []map[string]any{
			{"user_id": "u_alice", "display_name": "Alice"},
			{"user_id": "u_new", "display_name": "New Owner"},
		},
	}

	srv2 := newMockSleeperServer(t, run2Routes)
	syncer2 := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv2.URL))
	res2, err := syncer2.Sync(context.Background(), 15, "2026")
	if err != nil {
		t.Fatalf("Run 2 error: %v", err)
	}
	if res2.RosterRows != 6 {
		t.Fatalf("Run 2 RosterRows: got %d, want 6", res2.RosterRows)
	}

	// Traded/dropped players removed in BOTH Markis league and discovered league.
	if _, ok := fakeDB.rosterPlayers[playerKey{"m1", 1, "p2"}]; ok {
		t.Fatal("stale player m1/1/p2 must be deleted after trade")
	}
	if _, ok := fakeDB.rosterPlayers[playerKey{"m1", 2, "p2"}]; !ok {
		t.Fatal("traded player m1/2/p2 must exist on new roster")
	}
	if _, ok := fakeDB.rosterPlayers[playerKey{"m1", 3, "p_gone"}]; ok {
		t.Fatal("orphan roster player m1/3/p_gone must be deleted")
	}
	if _, ok := fakeDB.rosterPlayers[playerKey{"d1", 1, "dp_dropped"}]; ok {
		t.Fatal("stale discovered-league player d1/1/dp_dropped must be deleted")
	}
	if _, ok := fakeDB.rosterPlayers[playerKey{"d1", 2, "dp_old"}]; ok {
		t.Fatal("stale discovered-league player d1/2/dp_old must be deleted")
	}

	// Departed managers removed in BOTH Markis league and discovered league.
	if _, ok := fakeDB.managers[managerKey{"m1", 3, "u_departed"}]; ok {
		t.Fatal("departed manager u_departed must be removed from m1")
	}
	if _, ok := fakeDB.managers[managerKey{"d1", 2, "u_d1_gone"}]; ok {
		t.Fatal("departed manager u_d1_gone must be removed from d1")
	}
	if _, ok := fakeDB.managers[managerKey{"d1", 2, "u_new"}]; !ok {
		t.Fatal("replacement manager u_new must exist in d1")
	}

	// Updated standings reflected.
	markisMgr := fakeDB.managers[managerKey{"m1", 1, models.MarkisUserID}]
	assertIntPtr(t, "Markis wins", markisMgr.wins, 4)
	assertFloat32Ptr(t, "Markis fpts", markisMgr.fpts, 620.25)
}

// assertBadResponsesKeepSnapshot syncs the seeded league m1 once per bad Sleeper
// response and requires its two players and one manager to survive.
func assertBadResponsesKeepSnapshot(t *testing.T, fakeDB *fakeLeaguemateDB, goodRoutes map[string]any) {
	t.Helper()
	commitsBefore := fakeDB.commits
	for _, bad := range []struct{ path, body string }{
		{"/league/m1/rosters", "{invalid-json"}, // malformed JSON is not retried
		{"/league/m1/rosters", "null"},
		{"/league/m1/rosters", "[]"},
		{"/league/m1/rosters", "[null]"},
		{"/league/m1/users", "{invalid-json"},
		{"/league/m1/users", "null"},
		{"/league/m1/users", "[]"},
	} {
		routes := maps.Clone(goodRoutes)
		routes[bad.path] = bad.body
		syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(newMockSleeperServer(t, routes).URL))
		res, err := syncer.Sync(context.Background(), 15, "2026")
		if !errors.Is(err, errNothingStored) {
			t.Fatalf("%s = %s: Sync returned error %v, want errNothingStored", bad.path, bad.body, err)
		}
		if res.LeaguesSeen != 0 || res.Status != statusPartial {
			t.Fatalf("%s = %s: got %+v, want 0 leagues and status partial", bad.path, bad.body, res)
		}
		if fakeDB.commits != commitsBefore {
			t.Fatalf("%s = %s: snapshot was replaced", bad.path, bad.body)
		}
		if len(fakeDB.rosterPlayers) != 2 || len(fakeDB.managers) != 1 {
			t.Fatalf("%s = %s: existing snapshot wiped: players=%d managers=%d",
				bad.path, bad.body, len(fakeDB.rosterPlayers), len(fakeDB.managers))
		}
	}
}

func TestLeaguemateSyncPreservesDataOnFetchOrTxFailure(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()
	goodRoutes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{
			{"league_id": "m1", "name": "My League", "season": "2026"},
		},
		"/league/m1/rosters": []map[string]any{
			{
				"roster_id": 1,
				"owner_id":  models.MarkisUserID,
				"players":   []string{"p1", "p2"},
				"settings":  map[string]any{"wins": 6, "losses": 2, "ties": 0, "fpts": 900},
			},
		},
		"/league/m1/users": []map[string]any{
			{"user_id": models.MarkisUserID, "display_name": "Markis"},
		},
	}

	srv1 := newMockSleeperServer(t, goodRoutes)
	syncer1 := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv1.URL))
	if _, err := syncer1.Sync(context.Background(), 15, "2026"); err != nil {
		t.Fatalf("seed Sync error: %v", err)
	}

	// Case A: a Sleeper fetch fails or answers 200 without data -> no
	// transaction started, existing managers & roster players preserved.
	assertBadResponsesKeepSnapshot(t, fakeDB, goodRoutes)

	// Case B: DB fails mid-transaction while inserting roster players ->
	// transaction rolls back and Run 1's snapshot remains intact.
	fakeDB.failOnSQL = "INSERT INTO leaguemate_roster_player"
	srv3 := newMockSleeperServer(t, goodRoutes)
	syncer3 := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv3.URL))
	res3, err := syncer3.Sync(context.Background(), 15, "2026")
	if !errors.Is(err, errNothingStored) {
		t.Fatalf("Sync with tx error returned %v, want errNothingStored", err)
	}
	if res3.RosterRows != 0 {
		t.Fatalf("failed tx should report 0 committed roster rows, got %d", res3.RosterRows)
	}
	if fakeDB.rollbacks != 1 {
		t.Fatalf("expected 1 rollback, got %d", fakeDB.rollbacks)
	}
	if len(fakeDB.rosterPlayers) != 2 || len(fakeDB.managers) != 1 {
		t.Fatalf("rollback failed to preserve snapshot: players=%d managers=%d",
			len(fakeDB.rosterPlayers), len(fakeDB.managers))
	}

	// Case C: the commit itself fails -> its league and rows are not counted.
	fakeDB.failOnSQL = "COMMIT"
	res4, err := syncer3.Sync(context.Background(), 15, "2026")
	if !errors.Is(err, errNothingStored) {
		t.Fatalf("Sync with commit error returned %v, want errNothingStored", err)
	}
	if res4.RosterRows != 0 || res4.LeaguesSeen != 0 || res4.Status != statusPartial {
		t.Fatalf("failed commit: got %+v, want no leagues, no rows and status partial", res4)
	}
}

func assertManagerRow(
	t *testing.T,
	row *fakeManagerRow,
	wantCoOwner, wantIsMarkis bool,
	wantTeam string,
	wins, losses, ties int,
	fpts float32,
) {
	t.Helper()
	if row.coOwner != wantCoOwner || row.isMarkis != wantIsMarkis {
		t.Fatalf("manager %s flags: coOwner=%v isMarkis=%v, want %v/%v",
			row.userID, row.coOwner, row.isMarkis, wantCoOwner, wantIsMarkis)
	}
	if row.teamName != wantTeam {
		t.Fatalf("manager %s teamName: got %q, want %q", row.userID, row.teamName, wantTeam)
	}
	assertIntPtr(t, row.userID+" wins", row.wins, wins)
	assertIntPtr(t, row.userID+" losses", row.losses, losses)
	assertIntPtr(t, row.userID+" ties", row.ties, ties)
	assertFloat32Ptr(t, row.userID+" fpts", row.fpts, fpts)
}

func TestLeaguemateSyncStandingsAndCoOwnersEndToEnd(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()
	routes := map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/2026": []map[string]any{
			{"league_id": "m1", "name": "Dynasty 1", "season": "2026"},
		},
		"/league/m1/rosters": []map[string]any{
			{
				"roster_id":   1,
				"owner_id":    models.MarkisUserID,
				"co_owners":   []string{"u_co1", "u_co_unlisted"},
				"co_owner_id": "u_co_legacy",
				"players":     []string{"p1", "p2", "p3", "p4"},
				"starters":    []string{"p1"},
				"taxi":        []string{"p2"},
				"reserve":     []string{"p3"},
				"settings": map[string]any{
					"wins":         9,
					"losses":       4,
					"ties":         1,
					"fpts":         1812,
					"fpts_decimal": 34,
				},
				"metadata": map[string]any{"team_name": "Roster Fallback"},
			},
		},
		"/league/m1/users": []map[string]any{
			{
				"user_id":      models.MarkisUserID,
				"username":     "markis",
				"display_name": "Markis",
				"metadata":     map[string]any{"team_name": "Markis Squad"},
			},
			{
				"user_id":      "u_co1",
				"display_name": "Co-Owner 1",
			},
			{
				"user_id":      "",
				"display_name": "Blank User",
			},
		},
		"/user/u_co1/leagues/nfl/2026":         []map[string]any{},
		"/user/u_co_unlisted/leagues/nfl/2026": []map[string]any{},
		"/user/u_co_legacy/leagues/nfl/2026":   []map[string]any{},
	}

	srv := newMockSleeperServer(t, routes)
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv.URL))
	if _, err := syncer.Sync(context.Background(), 15, "2026"); err != nil {
		t.Fatalf("Sync error: %v", err)
	}

	// Blank user was skipped.
	if _, ok := fakeDB.users[""]; ok {
		t.Fatal("blank user_id must not be inserted")
	}
	// Unlisted co-owners had minimal sleeper_user rows ensured so FK succeeded.
	for _, uid := range []string{models.MarkisUserID, "u_co1", "u_co_unlisted", "u_co_legacy"} {
		if _, ok := fakeDB.users[uid]; !ok {
			t.Fatalf("missing sleeper_user row for %s", uid)
		}
	}

	owner := fakeDB.managers[managerKey{"m1", 1, models.MarkisUserID}]
	assertManagerRow(t, &owner, false, true, "Markis Squad", 9, 4, 1, 1812.34)

	for _, coID := range []string{"u_co1", "u_co_unlisted", "u_co_legacy"} {
		co, ok := fakeDB.managers[managerKey{"m1", 1, coID}]
		if !ok {
			t.Fatalf("missing league_manager row for co-owner %s", coID)
		}
		assertManagerRow(t, &co, true, false, "Roster Fallback", 9, 4, 1, 1812.34)
	}

	wantSlots := map[string]string{"p1": "starter", "p2": "taxi", "p3": "reserve", "p4": "bench"}
	for pid, wantSlot := range wantSlots {
		row, ok := fakeDB.rosterPlayers[playerKey{"m1", 1, pid}]
		if !ok || row.slot != wantSlot {
			t.Fatalf("player %s: got %+v, want slot %q", pid, row, wantSlot)
		}
	}
}
