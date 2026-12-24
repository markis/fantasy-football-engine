package sync

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// batchingTablePlayer is a row of the player table as the syncers match against it.
type batchingTablePlayer struct{ id, sleeperID, yahooID, name, team string }

// batchingTablePlayers returns n players with the Sleeper ids 0 to n-1.
func batchingTablePlayers(n int) []batchingTablePlayer {
	players := make([]batchingTablePlayer, n)
	for i := range players {
		num := strconv.Itoa(i)
		players[i] = batchingTablePlayer{
			id: uuid.NewString(), sleeperID: num, yahooID: "y" + num, name: "player " + num, team: "KC",
		}
	}
	return players
}

// newBatchingPlayerTable returns a database with the given players. Every statement but
// the player lookups is answered by reply, or succeeds when reply is nil.
func newBatchingPlayerTable(t *testing.T, players []batchingTablePlayer, reply func(batchingWireStmt) batchingWireReply) *batchingWireDB {
	t.Helper()
	return newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		var columns func(p batchingTablePlayer) []string
		switch {
		case strings.Contains(s.sql, "SELECT id, sleeper_player_id FROM player"):
			columns = func(p batchingTablePlayer) []string { return []string{p.id, p.sleeperID} }
		case strings.Contains(s.sql, "SELECT id, lower(full_name), team"):
			columns = func(p batchingTablePlayer) []string { return []string{p.id, p.name, p.team} }
		case strings.Contains(s.sql, "SELECT id, sleeper_player_id, yahoo_id, lower(full_name), team"):
			columns = func(p batchingTablePlayer) []string { return []string{p.id, p.sleeperID, p.yahooID, p.name, p.team} }
		case reply != nil:
			return reply(s)
		default:
			return batchingWireReply{}
		}
		lookup := batchingWireReply{types: []uint32{pgtype.UUIDOID}}
		for range columns(batchingTablePlayer{})[1:] {
			lookup.types = append(lookup.types, pgtype.TextOID)
		}
		for _, p := range players {
			lookup.rows = append(lookup.rows, columns(p))
		}
		return lookup
	})
}

// batchingPointAtJSON makes *endpoint, one of the source URLs, a server that answers with
// body for the rest of the test.
func batchingPointAtJSON(t *testing.T, endpoint *string, body func(r *http.Request) (int, string)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, text := body(r)
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, text)
	}))
	original := *endpoint
	*endpoint = srv.URL
	t.Cleanup(func() {
		*endpoint = original
		srv.Close()
	})
}

// batchingJSONList joins JSON values into an array.
func batchingJSONList(values []string) string { return "[" + strings.Join(values, ",") + "]" }

// batchingCheckRoundTrips asserts how many statements arrived in each round trip.
func batchingCheckRoundTrips(t *testing.T, stmts []batchingWireStmt, want ...int) {
	t.Helper()
	var got []int
	last := 0
	for _, s := range stmts {
		if s.roundTrip != last {
			got = append(got, 0)
			last = s.roundTrip
		}
		got[len(got)-1]++
	}
	if len(got) != len(want) {
		t.Fatalf("statements per round trip = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("statements per round trip = %v, want %v", got, want)
		}
	}
}

// batchingCheckStaleDelete asserts that rankings of source and market were cleaned up
// once, keeping exactly the players in keep.
func batchingCheckStaleDelete(t *testing.T, wire *batchingWireDB, source, market string, keep []batchingTablePlayer) {
	t.Helper()
	var deletes []batchingWireStmt
	for _, s := range wire.applied("DELETE FROM player_ranking") {
		if s.args[0] == source && s.args[1] == market {
			deletes = append(deletes, s)
		}
	}
	if len(deletes) != 1 {
		t.Fatalf("%d cleanups of %s/%s, want 1", len(deletes), source, market)
	}
	kept := strings.Split(strings.Trim(deletes[0].args[2], "{}"), ",")
	if len(kept) != len(keep) {
		t.Errorf("cleanup of %s/%s keeps %d players, want %d", source, market, len(kept), len(keep))
	}
	for _, p := range keep {
		if !strings.Contains(deletes[0].args[2], p.id) {
			t.Errorf("cleanup of %s/%s removes player %s, whom the source still ranks", source, market, p.sleeperID)
		}
	}
}
