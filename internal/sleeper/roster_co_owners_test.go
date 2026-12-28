package sleeper

import (
	"encoding/json"
	"testing"
)

// The MCP tools pass rosters on, so co_owners must survive re-encoding.
func TestRosterCoOwnersRoundTrip(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"list", `{"co_owners":["200",300]}`, `["200","300"]`},
		{"null", `{"co_owners":null}`, `null`},
		{"absent", `{}`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var roster Roster
			if err := json.Unmarshal([]byte(tc.in), &roster); err != nil {
				t.Fatalf("decode: %v", err)
			}
			out, err := json.Marshal(roster)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(out, &fields); err != nil {
				t.Fatalf("decode output: %v", err)
			}
			if got := string(fields["co_owners"]); got != tc.want {
				t.Fatalf("co_owners: got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRosterOf(t *testing.T) {
	rosters := []Roster{
		{RosterID: 1, CoOwners: FlexStringSlice{"both", "co"}},
		{RosterID: 2, OwnerID: new(FlexString("both"))},
		{RosterID: 3, OwnerID: new(FlexString("other")), CoOwnerID: new(FlexString("co-id"))},
		{RosterID: 4},
		{RosterID: 5, OwnerID: new(FlexString("another")), CoOwners: FlexStringSlice{"co"}},
	}
	for userID, want := range map[string]int{
		"both":     1, // their own team goes before one that they co-manage
		"co":       0, // the first of two
		"co-id":    2,
		"stranger": -1,
		" ":        -1,
		"":         -1, // not the team without an owner
	} {
		if got := RosterOf(rosters, userID); got != want {
			t.Errorf("RosterOf(%q) = %d, want %d", userID, got, want)
		}
	}
}
