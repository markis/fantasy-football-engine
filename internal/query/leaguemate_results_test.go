package query

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

func leaguemateTestRow(types []uint32, row ...string) fakeResult {
	return fakeResult{types: types, rows: [][]string{row}}
}

func TestLeaguemateOverlapResults(t *testing.T) {
	text3 := []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID}
	owners := stagedReply{"GROUP BY m.user_id", fakeResult{
		types: []uint32{
			pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
			pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.TextOID,
		},
		rows: [][]string{{"u1", "bob", "Bob", "t", "1", "2", "3", "A, B, C"}, {"u2", "NULL", "NULL", "f", "0", "1", "1", "NULL"}},
	}}
	db := newStagedDB(t, "",
		stagedReply{"FROM player WHERE sleeper_player_id = '4984'", leaguemateTestRow(text3, "Josh Allen", "QB", "BUF")},
		stagedReply{"SELECT EXISTS", leaguemateTestRow([]uint32{pgtype.BoolOID}, "t")},
		owners,
	)
	got, err := db.svc.LeaguemateOverlap(t.Context(), "4984", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "LeaguemateOverlap", got, map[string]any{
		"player":      map[string]any{"player_id": "4984", "name": "Josh Allen", "position": "QB", "team": "BUF"},
		"owner_owns":  true,
		"owner_count": 2,
		"truncated":   false,
		"owners": []map[string]any{
			{
				"user_id": "u1", "username": "bob", "display_name": "Bob", "in_my_leagues": true,
				"in_my_leagues_count": 1, "in_other_leagues_count": 2, "total_leagues": 3, "leagues": "A, B, C",
			},
			{
				"user_id": "u2", "username": "", "display_name": "", "in_my_leagues": false,
				"in_my_leagues_count": 0, "in_other_leagues_count": 1, "total_leagues": 1, "leagues": "",
			},
		},
	})
	db.assertLastStatement(t, []string{"r.sleeper_player_id = '4984'", "AND NOT m.is_owner"}, nil)
	if _, err := db.svc.LeaguemateOverlap(t.Context(), "4984", true, 0); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, nil, []string{"AND NOT m.is_owner"})
}

// A popular player has 150+ owners: the tool keeps the list to the top ones and
// still reports how many there are.
func TestLeaguemateOverlapLimitsOwners(t *testing.T) {
	owners := stagedReply{"GROUP BY m.user_id", fakeResult{
		types: []uint32{
			pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
			pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.TextOID,
		},
		rows: [][]string{
			{"u1", "bob", "Bob", "t", "1", "2", "3", "A, B, C"},
			{"u2", "amy", "Amy", "f", "0", "1", "1", "D"},
		},
	}}
	db := newStagedDB(t, "",
		stagedReply{"FROM player WHERE", fakeResult{}},
		stagedReply{"SELECT EXISTS", leaguemateTestRow([]uint32{pgtype.BoolOID}, "f")},
		owners,
	)
	got, err := db.svc.LeaguemateOverlap(t.Context(), "4984", false, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got["owner_count"] != 2 || got["truncated"] != true {
		t.Errorf("two owners with limit 1: got count=%v truncated=%v", got["owner_count"], got["truncated"])
	}
	if kept, _ := got["owners"].([]map[string]any); len(kept) != 1 {
		t.Errorf("limit 1 kept %d owners", len(kept))
	}
	got, err = db.svc.LeaguemateOverlap(t.Context(), "4984", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got["truncated"] != false {
		t.Errorf("limit 0 must keep every owner, got truncated=%v", got["truncated"])
	}
	if kept, _ := got["owners"].([]map[string]any); len(kept) != 2 {
		t.Errorf("limit 0 kept %d owners, want 2", len(kept))
	}
}

// The owners in your own leagues are the ones to trade with, so the limit must not
// hide them behind managers you share no league with.
func TestLeaguemateOverlapLimitKeepsOwnersInYourLeagues(t *testing.T) {
	stranger := []string{"u1", "bob", "Bob", "f", "0", "3", "3", "A, B, C"}
	other := []string{"u2", "amy", "Amy", "f", "0", "2", "2", "D, E"}
	mate := []string{"u3", "joe", "Joe", "t", "1", "0", "1", "Home"}
	for _, tt := range []struct {
		rows      [][]string
		want      []string
		truncated bool
	}{
		{[][]string{stranger, other, mate}, []string{"u1", "u3"}, true},
		{[][]string{stranger, mate}, []string{"u1", "u3"}, false},
	} {
		db := newStagedDB(t, "",
			stagedReply{"FROM player WHERE", fakeResult{}},
			stagedReply{"SELECT EXISTS", leaguemateTestRow([]uint32{pgtype.BoolOID}, "f")},
			stagedReply{"GROUP BY m.user_id", fakeResult{
				types: []uint32{
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
					pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.TextOID,
				},
				rows: tt.rows,
			}},
		)
		got, err := db.svc.LeaguemateOverlap(t.Context(), "4984", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		owners, _ := got["owners"].([]map[string]any)
		if ids := values(owners, "user_id"); !slices.Equal(ids, tt.want) {
			t.Errorf("limit 1 of %d owners kept %q, want %q", len(tt.rows), ids, tt.want)
		}
		if got["owner_count"] != len(tt.rows) || got["truncated"] != tt.truncated {
			t.Errorf("%d owners: got count=%v truncated=%v", len(tt.rows), got["owner_count"], got["truncated"])
		}
	}
}

// A player who is missing from the player table can still be on rosters.
func TestLeaguemateOverlapUnknownPlayerWithoutOwners(t *testing.T) {
	db := newStagedDB(t, "",
		stagedReply{"FROM player WHERE", fakeResult{}},
		stagedReply{"SELECT EXISTS", leaguemateTestRow([]uint32{pgtype.BoolOID}, "f")},
		stagedReply{"GROUP BY m.user_id", fakeResult{}},
	)
	got, err := db.svc.LeaguemateOverlap(t.Context(), "0", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "LeaguemateOverlap", got, map[string]any{
		"player":      map[string]any{"player_id": "0", "name": nil, "position": nil, "team": nil},
		"owner_owns":  false,
		"owner_count": 0,
		"truncated":   false,
		"owners":      []any{},
	})
}

// After a failed lookup, owner_owns: false would claim that the owner does not
// have the player.
func TestLeaguemateOverlapReportsFailures(t *testing.T) {
	for _, failing := range []string{"FROM player WHERE", "SELECT EXISTS", "GROUP BY m.user_id"} {
		db := newStagedDB(t, "",
			stagedReply{failing, fakeResult{fails: true}},
			stagedReply{"FROM player WHERE", fakeResult{}},
			stagedReply{"SELECT EXISTS", leaguemateTestRow([]uint32{pgtype.BoolOID}, "t")},
			stagedReply{"GROUP BY m.user_id", fakeResult{}},
		)
		if got, err := db.svc.LeaguemateOverlap(t.Context(), "4984", false, 0); err == nil {
			t.Errorf("%q failed: got %v, want an error", failing, got)
		}
	}
}

// managerProfileReplies answers the statements of ManagerProfile for user u1.
// The first reply for a statement wins, so overrides go in front.
func managerProfileReplies(overrides ...stagedReply) []stagedReply {
	text3 := []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID}
	return append(overrides,
		stagedReply{"FROM sleeper_user WHERE username = 'Bob'", leaguemateTestRow(text3, "u1", "bob", "Bob")},
		stagedReply{"FROM league_manager lm JOIN league l", fakeResult{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID, pgtype.TextOID, pgtype.BoolOID, pgtype.BoolOID,
				pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"Dynasty", "lg1", "t", "in_season", "f", "t", "Bob's Team", "8", "5", "1", "4"},
				{"NULL", "lg2", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL"},
			},
		}},
		stagedReply{"FROM league_manager WHERE user_id= 'u1'", leaguemateTestRow(
			[]uint32{pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.Int8OID, pgtype.Float8OID},
			"2", "8", "5", "1", "1", "0.5")},
		stagedReply{"HAVING count(*) >= 2", fakeResult{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.Int8OID, pgtype.Int8OID, pgtype.BoolOID,
			},
			rows: [][]string{{"4984", "Josh Allen", "QB", "BUF", "Out", "3", "1", "t"}, {"17", "NULL", "NULL", "NULL", "NULL", "2", "0", "f"}},
		}},
		stagedReply{"FROM leaguemate_signal WHERE user_id = 'u1'", leaguemateTestRow(
			[]uint32{pgtype.TextOID, pgtype.TimestamptzOID}, "Overpays for youth.", "2026-12-20 23:30:00-05")},
	)
}

func TestManagerProfileResults(t *testing.T) {
	db := newStagedDB(t, "", managerProfileReplies()...)
	got, err := db.svc.ManagerProfile(t.Context(), "@Bob")
	if err != nil {
		t.Fatal(err)
	}
	// An unknown record or flag is null: 0 wins or "no superflex" would be a claim.
	assertSameJSON(t, "ManagerProfile", got, map[string]any{
		"username": "bob", "display_name": "Bob", "user_id": "u1",
		"leagues": []map[string]any{
			{
				"name": "Dynasty", "league_id": "lg1", "is_owner_league": true, "status": "in_season",
				"has_superflex": false, "is_best_ball": true, "team_name": "Bob's Team",
				"wins": 8, "losses": 5, "ties": 1, "roster_id": 4,
			},
			{
				"name": "", "league_id": "lg2", "is_owner_league": nil, "status": "",
				"has_superflex": nil, "is_best_ball": nil, "team_name": "",
				"wins": nil, "losses": nil, "ties": nil, "roster_id": nil,
			},
		},
		"standings": map[string]any{
			"leagues": 2, "wins": 8, "losses": 5, "ties": 1, "leagues_with_standings": 1, "avg_win_pct": 0.5,
		},
		"most_held": []map[string]any{
			{
				"player_id": "4984", "name": "Josh Allen", "position": "QB", "team": "BUF", "injury_status": "Out",
				"leagues_owned": 3, "in_my_leagues": 1, "starting_somewhere": true,
			},
			{
				"player_id": "17", "name": "", "position": "", "team": "", "injury_status": "",
				"leagues_owned": 2, "in_my_leagues": 0, "starting_somewhere": false,
			},
		},
		"dossier": "Overpays for youth.", "dossier_date": "2026-12-21", // in UTC
	})
}

// assess_leaguemates writes no dossier about the owner, or before its first run.
func TestManagerProfileWithoutDossier(t *testing.T) {
	db := newStagedDB(t, "", managerProfileReplies(stagedReply{"FROM leaguemate_signal", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TimestamptzOID},
	}})...)
	got, err := db.svc.ManagerProfile(t.Context(), "Bob")
	if err != nil {
		t.Fatal(err)
	}
	assertFields(t, "profile", got, map[string]any{"user_id": "u1", "dossier": nil, "dossier_date": nil})
}

func TestManagerProfileFallsBackToOtherCase(t *testing.T) {
	text3 := []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID}
	db := newStagedDB(t, "", managerProfileReplies(
		stagedReply{"WHERE username = 'BOB'", fakeResult{types: text3}},
		stagedReply{"WHERE username ILIKE 'BOB'", leaguemateTestRow(text3, "u1", "bob", "Bob")},
	)...)
	got, err := db.svc.ManagerProfile(t.Context(), "BOB")
	if err != nil {
		t.Fatal(err)
	}
	if got["user_id"] != "u1" {
		t.Errorf("got %v, want user u1", got)
	}
}

func TestManagerProfilePartialFailures(t *testing.T) {
	// The standings are an extra: the rest of the profile stands without them.
	db := newStagedDB(t, "", managerProfileReplies(stagedReply{"FROM league_manager WHERE user_id=", fakeResult{fails: true}})...)
	got, err := db.svc.ManagerProfile(t.Context(), "Bob")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "standings", got["standings"], map[string]any{
		"leagues": nil, "wins": nil, "losses": nil, "ties": nil, "leagues_with_standings": nil, "avg_win_pct": nil,
	})

	// The leagues and players are what the profile is about, and a missing dossier
	// says that there is none.
	for _, failing := range []string{"FROM league_manager lm JOIN league l", "HAVING count(*) >= 2", "FROM leaguemate_signal"} {
		db := newStagedDB(t, "", managerProfileReplies(stagedReply{failing, fakeResult{fails: true}})...)
		if got, err := db.svc.ManagerProfile(t.Context(), "Bob"); err == nil {
			t.Errorf("%q failed: got %v, want an error", failing, got)
		}
	}

	if _, err := newStagedDB(t, "").svc.ManagerProfile(t.Context(), " @ "); !errors.Is(err, errUsernameRequired) {
		t.Errorf("no name: got %v, want errUsernameRequired", err)
	}
}

const (
	playerTradesMatch   = "WHERE a.sleeper_player_id= 'P1'"
	tradeAssetsMatch    = "WHERE a.transaction_id = ANY("
	leagueManagersMatch = "su ON su.user_id=lm.user_id"
)

func tradeValueReplies(overrides ...stagedReply) []stagedReply {
	return append(overrides,
		stagedReply{playerTradesMatch, fakeResult{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
				pgtype.TimestamptzOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"tx1", "Dynasty", "lg1", "t", "2026-10-12 10:00:00-05", "1", "2", "2"},
				{"tx2", "Other", "lg2", "f", "NULL", "2", "1", "2"},
			},
		}},
		stagedReply{tradeAssetsMatch, fakeResult{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"tx1", "player", "P1", "Target", "WR", "MIN", "NULL", "NULL", "1", "2"},
				{"tx1", "pick", "NULL", "NULL", "NULL", "", "2027", "2", "1", "2"},
				{"tx1", "player", "P2", "Return", "RB", "DET", "NULL", "NULL", "2", "1"},
				{"tx2", "player", "P1", "Target", "WR", "MIN", "NULL", "NULL", "2", "1"},
				{"tx2", "pick", "NULL", "NULL", "NULL", "", "2028", "1", "1", "2"},
			},
		}},
		stagedReply{leagueManagersMatch, fakeResult{
			types: []uint32{pgtype.TextOID, pgtype.Int4OID, pgtype.TextOID, pgtype.TextOID},
			rows: [][]string{
				{"lg1", "1", "alice", "Alice"},
				{"lg1", "2", "bob", ""}, // no display name: the username has to do
				{"lg2", "1", "carol", "Carol"},
				{"lg2", "2", "dave", "NULL"},
			},
		}},
	)
}

// Roster ids repeat in every league, so a trade must get the managers and the
// assets of its own.
func TestPlayerTradeValueResults(t *testing.T) {
	db := newStagedDB(t, "", tradeValueReplies()...)
	got, err := db.svc.PlayerTradeValue(t.Context(), "P1", 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "PlayerTradeValue", got, []map[string]any{
		{
			"league": "Dynasty", "is_owner_league": true, "traded_at": "2026-10-12T15:00:00Z",
			"from_manager": "Alice", "to_manager": "bob",
			"traded_for":    []map[string]any{{"type": "player", "player_id": "P2", "name": "Return", "position": "RB", "team": "DET"}},
			"packaged_with": []map[string]any{{"type": "pick", "desc": "2027 R2", "season": "2027", "round": 2}},
		},
		{
			"league": "Other", "is_owner_league": false, "traded_at": "",
			"from_manager": "dave", "to_manager": "Carol",
			"traded_for": []map[string]any{{"type": "pick", "desc": "2028 R1", "season": "2028", "round": 1}},
		},
	})
	if len(db.statements) != 3 {
		t.Fatalf("got %d statements, want 3: %q", len(db.statements), db.statements)
	}
	if !strings.Contains(db.statements[0], "LIMIT '12'") || !strings.Contains(db.statements[1], `'{tx1,tx2}'`) {
		t.Errorf("wrong default limit or transactions: %q", db.statements[:2])
	}
	if !slices.ContainsFunc([]string{`'{lg1,lg2}'`, `'{lg2,lg1}'`}, func(ids string) bool {
		return strings.Contains(db.statements[2], ids)
	}) {
		t.Errorf("managers of the wrong leagues: %s", db.statements[2])
	}
}

// A trade without its assets would read as "given away for nothing", and one
// without managers as a trade between nobody.
func TestPlayerTradeValueReportsFailures(t *testing.T) {
	for _, failing := range []string{playerTradesMatch, tradeAssetsMatch, leagueManagersMatch} {
		db := newStagedDB(t, "", tradeValueReplies(stagedReply{failing, fakeResult{fails: true}})...)
		if got, err := db.svc.PlayerTradeValue(t.Context(), "P1", 5); err == nil {
			t.Errorf("%q failed: got %v, want an error", failing, got)
		}
	}
}

// Without any roster id nothing tells the two sides apart: everything else that
// moved is reported as the return.
func TestTradeWithoutRosterIDs(t *testing.T) {
	asset := buildTradeAsset(colPlayer, new("P2"), nil, nil, nil, nil, nil, new(1), nil)
	if got := classifyTradeAsset(&tradeRow{}, &asset); got != tradeSideTradedFor {
		t.Errorf("got side %v, want traded_for", got)
	}
	unrelated := buildTradeAsset(colPlayer, new("P3"), nil, nil, nil, nil, nil, new(3), new(4))
	if got := classifyTradeAsset(&tradeRow{toR: new(2)}, &unrelated); got != tradeSideOther {
		t.Errorf("got side %v, want the asset of two other teams left out", got)
	}
}
