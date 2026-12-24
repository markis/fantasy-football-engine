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
