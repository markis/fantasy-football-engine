package sync

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

func TestLeaguemateSyncer_RequiresUserID(t *testing.T) {
	syncer := newLeaguemateSyncerWithDB(newFakeLeaguemateDB(), nil)
	if _, err := syncer.Sync(t.Context(), 15, "2026"); !errors.Is(err, errUserIDRequired) {
		t.Errorf("Sync without user id: got %v, want %v", err, errUserIDRequired)
	}
}

// Sleeper answers with an empty list for an id that it does not know, too.
func TestLeaguemateSyncer_WarnsWithoutLeagues(t *testing.T) {
	srv := newMockSleeperServer(t, map[string]any{"/user/42/leagues/nfl/2026": []map[string]any{}})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	syncer := newLeaguemateSyncerWithDB(newFakeLeaguemateDB(), sleeper.New(srv.URL))
	syncer.SetUserID("42")
	if result, err := syncer.Sync(t.Context(), 15, "2026"); err != nil || result.Status != "ok" {
		t.Fatalf("Sync = %+v, %v, want ok: a new season starts without leagues", result, err)
	}
	if want := `level=WARN msg="the user has no leagues in this season" user=42 season=2026`; !strings.Contains(logs.String(), want) {
		t.Errorf("no %q in:\n%s", want, logs.String())
	}
}

func TestLeaguemateSyncer_SetUserID(t *testing.T) {
	srv := newMockSleeperServer(t, map[string]any{
		"/user/42/leagues/nfl/2026": []map[string]any{{"league_id": "m1"}},
		"/league/m1/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": "42", "co_owners": []string{"partner"}},
			{"roster_id": 2, "owner_id": "99"},
			{"roster_id": 3, "owner_id": "friend", "co_owners": []string{"42"}},
		},
		"/league/m1/users":               []map[string]any{{"user_id": "42"}, {"user_id": "99"}},
		"/user/99/leagues/nfl/2026":      []map[string]any{},
		"/user/partner/leagues/nfl/2026": []map[string]any{{"league_id": "x1"}},
	})
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(srv.URL))
	syncer.SetUserID("42")

	if _, err := syncer.Sync(t.Context(), 15, "2026"); err != nil {
		t.Fatal(err)
	}
	for uid, want := range map[string]bool{"42": true, "99": false} {
		if got := fakeDB.users[uid].isOwner; got != want {
			t.Errorf("sleeper_user %s: owner flag = %v, want %v", uid, got, want)
		}
	}
	if !fakeDB.managers[managerKey{"m1", 1, "42"}].isOwner ||
		!fakeDB.managers[managerKey{"m1", 3, "42"}].isOwner ||
		fakeDB.managers[managerKey{"m1", 2, "99"}].isOwner {
		t.Errorf("league_manager owner flags are wrong: %+v", fakeDB.managers)
	}
	if _, ok := fakeDB.leagues["x1"]; ok {
		t.Error("the user's co-owner was treated as a leaguemate")
	}
}

func TestTeamAssessor_SetOwner(t *testing.T) {
	srv := newMockSleeperServer(t, map[string]any{
		"/league/7/rosters": []map[string]any{{"roster_id": 1, "owner_id": "42"}},
	})
	assessor := NewTeamAssessor(nil, sleeper.New(srv.URL))
	assessor.SetOwner("42", map[string]models.LeagueFormat{
		"7": {Name: "Dynasty", Type: "dynasty"},
		"8": {Name: "Redraft", Type: "redraft"},
	})

	result, err := assessor.Assess(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.LeaguesAssessed != 1 {
		t.Errorf("LeaguesAssessed = %d, want 1", result.LeaguesAssessed)
	}
}

// Sleeper names the co-managers of a team in co_owners or in co_owner_id.
func TestTeamAssessor_AssessesCoManagedTeams(t *testing.T) {
	srv := newMockSleeperServer(t, map[string]any{
		"/league/7/rosters": []map[string]any{{"roster_id": 1, "owner_id": "43", "co_owners": []string{"42"}}},
		"/league/8/rosters": []map[string]any{{"roster_id": 1, "owner_id": "43", "co_owner_id": "42"}},
		"/league/9/rosters": []map[string]any{{"roster_id": 1, "owner_id": "43", "co_owners": []string{"44"}}},
	})
	assessor := NewTeamAssessor(nil, sleeper.New(srv.URL))
	assessor.SetOwner("42", map[string]models.LeagueFormat{"7": {}, "8": {}, "9": {}})
	result, err := assessor.Assess(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.LeaguesAssessed != 2 {
		t.Errorf("LeaguesAssessed = %d, want 2, without the league where the user has no team", result.LeaguesAssessed)
	}

	both := []sleeper.Roster{
		{RosterID: 1, CoOwners: sleeper.FlexStringSlice{"42"}},
		{RosterID: 2, OwnerID: new(sleeper.FlexString("42"))},
	}
	if got := findRoster(both, "42"); got == nil || got.RosterID != 2 {
		t.Errorf("findRoster = %+v, want roster 2, the user's own", got)
	}
}

// The job leaves nothing behind but its log, which has to tell the leagues
// apart, and name one that is in the config but not the user's.
func TestTeamAssessor_LogsLeagueIDs(t *testing.T) {
	srv := newMockSleeperServer(t, map[string]any{
		"/league/7/rosters": []map[string]any{{"roster_id": 1, "owner_id": "42"}},
		"/league/8/rosters": []map[string]any{{"roster_id": 1, "owner_id": "43"}},
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	assessor := NewTeamAssessor(nil, sleeper.New(srv.URL))
	assessor.SetOwner("42", map[string]models.LeagueFormat{"7": {}, "8": {}}) // the name is optional
	if _, err := assessor.Assess(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`level=INFO msg="team assessment" league="" league_id=7 `,
		`level=WARN msg="no roster of the user in league" league=8 user=42`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in:\n%s", want, logs.String())
		}
	}
}
