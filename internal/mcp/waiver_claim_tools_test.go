package mcp

import (
	"strings"
	"testing"

	"ff-engine/internal/query"
)

// A claim that is not what the caller meant must not be sent.
func TestWaiverClaimToolsAreGuarded(t *testing.T) {
	// No GraphQL client is wired: nothing can leave the process in this test.
	s := New(query.New(nil, nil, nil), &Config{HasSleeperToken: true})
	const submit, cancel = "sleeper_submit_waiver_claim", "sleeper_cancel_waiver_claim"
	for _, tc := range []struct{ tool, args, want string }{
		{submit, `{"league_id":"1","add":"12502"}`, "missing required argument(s): confirm"},
		{submit, `{"league_id":"1","drop":"5022","confirm":true}`, "missing required argument(s): add"},
		{submit, `{"league_id":"1","add":"12502","confirm":false}`, "confirm must be true"},
		{submit, `{"league_id":"1","add":"Josh Allen","confirm":true}`, "not names"},
		{submit, `{"league_id":"1","add":["12502"],"confirm":true}`, "invalid argument(s): add must match "},
		{submit, `{"league_id":"1","add":"12502","waiver_bid":-1,"confirm":true}`, "invalid argument(s): waiver_bid must match "},
		{submit, `{"league_id":"1","add":"12502","waiver_bid":1.5,"confirm":true}`, "invalid argument(s): waiver_bid must match "},
		// The model may have failed to look the player up: a claim without the drop is another one.
		{submit, `{"league_id":"1","add":"12502","drop":"","confirm":true}`, "invalid argument(s): drop must match "},
		{submit, `{"league_id":"1","add":"12502","drop":"  ","confirm":true}`, "invalid argument(s): drop must match "},
		{submit, `{"league_id":"1","add":"12502","bid":5,"confirm":true}`, "invalid argument(s): bid is unknown"},
		{submit, `{"league_id":"1","add":"12502","roster_id":7,"confirm":true}`, "invalid argument(s): roster_id is unknown"},
		{cancel, `{"league_id":"1","transaction_id":"9"}`, "missing required argument(s): confirm"},
		{cancel, `{"league_id":"1","confirm":true}`, "missing required argument(s): transaction_id"},
		{cancel, `{"league_id":"1","transaction_id":"9","confirm":false}`, "confirm must be true"},
	} {
		resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tc.tool+`","arguments":`+tc.args+`}}`)
		if text := toolErrorText(t, resp); !strings.Contains(text, tc.want) {
			t.Errorf("%s %s: got %q, want an error with %q", tc.tool, tc.args, text, tc.want)
		}
	}
}
