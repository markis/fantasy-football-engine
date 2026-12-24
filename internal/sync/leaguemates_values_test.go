package sync

import (
	"encoding/json"
	"slices"
	"testing"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

func TestLeaguemateToFloat64(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want float64
	}{
		{"float64", float64(12.5), 12.5},
		{"float32", float32(12.5), 12.5},
		{"int", int(-7), -7},
		{"int64", int64(1) << 40, 1 << 40},
		{"json number", json.Number("1617.78"), 1617.78},
		{"numeric string", "1617.78", 1617.78},
		{"zero", float64(0), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := toFloat64(tc.in)
			if got == nil {
				t.Fatalf("got nil, want %v", tc.want)
			}
			if *got != tc.want {
				t.Fatalf("got %v, want %v", *got, tc.want)
			}
		})
	}

	// An unreadable value is unknown, not zero points.
	for name, in := range map[string]any{
		"nil":              nil,
		"text":             "n/a",
		"empty string":     "",
		"json number text": json.Number("n/a"),
		"bool":             true,
		"nested object":    map[string]any{"fpts": 1.0},
	} {
		t.Run(name, func(t *testing.T) {
			if got := toFloat64(in); got != nil {
				t.Fatalf("got %v, want nil", *got)
			}
		})
	}
}

// Points without a whole part are unknown; the hundredths alone would rank the
// team last. An unreadable hundredths part must not cost the whole part.
func TestLeaguemateStandingsWithPartialPoints(t *testing.T) {
	if st := extractRosterStandings(map[string]any{"wins": 3.0, "fpts_decimal": 78.0}); st.fpts != nil {
		t.Errorf("only fpts_decimal: got %v, want nil", *st.fpts)
	}
	st := extractRosterStandings(map[string]any{"fpts": 1617.0, "fpts_decimal": "?"})
	assertFloat32Ptr(t, "fpts with unreadable decimal", st.fpts, 1617)
}

func TestLeaguemateTeamNameFor(t *testing.T) {
	userNamed := func(name any) *sleeper.User {
		return &sleeper.User{Metadata: map[string]any{"team_name": name}}
	}
	roster := &sleeper.Roster{Metadata: map[string]any{"team_name": "Roster Team"}}
	for _, tc := range []struct {
		name   string
		user   *sleeper.User
		roster *sleeper.Roster
		want   string
	}{
		{"user name wins", userNamed("User Team"), roster, "User Team"},
		{"numeric name", userNamed(49), roster, "49"},
		{"no user", nil, roster, "Roster Team"},
		{"user without metadata", &sleeper.User{}, roster, "Roster Team"},
		{"user without a team name", &sleeper.User{Metadata: map[string]any{"avatar": "x"}}, roster, "Roster Team"},
		{"null name", userNamed(nil), roster, "Roster Team"},
		{"empty name", userNamed(""), roster, "Roster Team"},
		{"formatted nil", userNamed(nilStr), roster, "Roster Team"},
		{"name of NUL only", userNamed("\x00"), roster, "Roster Team"},
		{"no roster", userNamed(""), nil, ""},
		{"nothing", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := teamNameFor(tc.user, tc.roster); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// One player listed twice would otherwise be counted twice in RosterRows.
func TestLeaguemateRosterPlayersSkipsBlankAndRepeatedIDs(t *testing.T) {
	earlier := rosterPlayerRow{leagueID: "m1", rosterID: 1, sleeperPlayerID: "p1", slot: "bench"}
	got := appendRosterPlayers([]rosterPlayerRow{earlier}, "m1", 2, &sleeper.Roster{
		Players:  sleeper.FlexStringSlice{"p1", "", nilStr, "p2", "p1"},
		Starters: sleeper.FlexStringSlice{"p1", "0"},
	})
	want := []rosterPlayerRow{
		earlier, // the same player on another roster is not a repeat
		{leagueID: "m1", rosterID: 2, sleeperPlayerID: "p1", slot: "starter"},
		{leagueID: "m1", rosterID: 2, sleeperPlayerID: "p2", slot: "bench"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A roster whose owner left is run by its co-owners.
func TestLeaguemateSnapshotOfRosterWithCoOwnersOnly(t *testing.T) {
	formattedNil := sleeper.FlexString(nilStr)
	for name, owner := range map[string]*sleeper.FlexString{"null owner": nil, "formatted nil owner": &formattedNil} {
		t.Run(name, func(t *testing.T) {
			managers, _ := buildLeagueSnapshot("m1", models.MarkisUserID, []sleeper.Roster{{
				RosterID: 4,
				OwnerID:  owner,
				CoOwners: sleeper.FlexStringSlice{"u_co", models.MarkisUserID},
				Metadata: map[string]any{"team_name": "Orphans"},
			}}, nil)
			want := []leagueManagerRow{
				{leagueID: "m1", userID: "u_co", rosterID: 4, teamName: "Orphans", coOwner: true, markisRoster: true},
				{
					leagueID: "m1", userID: models.MarkisUserID, rosterID: 4, teamName: "Orphans",
					coOwner: true, isMarkis: true, markisRoster: true,
				},
			}
			if !slices.Equal(managers, want) {
				t.Fatalf("got %+v, want %+v", managers, want)
			}
		})
	}
}
