package sync

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/sleeper"
)

// newBatchingDumpSyncer returns a syncer whose Sleeper API answers the player dump with
// body, and its database. The database holds three WR and two players without a
// position, and rejects the player with the id rejected.
func newBatchingDumpSyncer(t *testing.T, body, rejected string) (*PlayerSyncer, *batchingWireDB) {
	t.Helper()
	var url string
	batchingPointAtJSON(t, &url, func(r *http.Request) (int, string) {
		if r.URL.Path != "/players/nfl" {
			t.Errorf("unexpected request %s", r.URL)
		}
		return http.StatusOK, body
	})
	wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		switch {
		case strings.Contains(s.sql, "GROUP BY position"):
			return batchingWireReply{
				types: []uint32{pgtype.TextOID, pgtype.Int8OID, pgtype.Int8OID},
				rows:  [][]string{{"WR", "3", "1"}, {batchingWireNull, "2", "0"}},
			}
		case strings.Contains(s.sql, "INSERT INTO player") && s.args[0] == rejected:
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})
	return NewPlayerSyncer(wire.pool, sleeper.New(url)), wire
}

// batchingPlayerDump returns a dump of the players 0 to n-1 without the closing brace.
func batchingPlayerDump(n int) string {
	players := make([]string, n)
	for i := range players {
		id := strconv.Itoa(i)
		players[i] = `"` + id + `":{"player_id":"` + id + `","first_name":"First` + id + `","active":true}`
	}
	return "{" + strings.Join(players, ",")
}

func TestBatchingPlayerSyncStoresDumpInBatches(t *testing.T) {
	const n = pgxFlushBatchSize + 1
	syncer, wire := newBatchingDumpSyncer(t, batchingPlayerDump(n)+"}", "7")

	got, err := syncer.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"WR": 3, "?": 2}; got.Status != "ok" || !maps.Equal(got.ByPosition, want) {
		t.Errorf("result = %+v, want the positions %v", *got, want)
	}

	// The first batch fails because of player 7 and is run again row by row.
	stored := make(map[string]int)
	for _, s := range wire.applied("INSERT INTO player") {
		stored[s.args[0]]++
		if s.args[1] != "First"+s.args[0] {
			t.Fatalf("player %s is stored as %q", s.args[0], s.args[1])
		}
	}
	for i := range n {
		id, want := strconv.Itoa(i), 1
		if id == "7" {
			want = 0
		}
		if stored[id] != want {
			t.Errorf("player %s was stored %d times, want %d", id, stored[id], want)
		}
	}
	perTrip := make(map[int]int)
	for _, s := range wire.statements("INSERT INTO player") {
		perTrip[s.roundTrip]++
	}
	for _, size := range perTrip {
		if size > pgxFlushBatchSize {
			t.Errorf("a batch holds %d players, want at most %d", size, pgxFlushBatchSize)
		}
	}
}

// A dump that breaks off is an error, but the players read until then in full
// batches are stored.
func TestBatchingPlayerSyncReportsBrokenDump(t *testing.T) {
	syncer, wire := newBatchingDumpSyncer(t, batchingPlayerDump(pgxFlushBatchSize+5), "")
	if got, err := syncer.Sync(context.Background()); err == nil {
		t.Fatalf("result = %+v without an error for a dump that breaks off", got)
	}
	batchingCheckRoundTrips(t, wire.applied("INSERT INTO player"), pgxFlushBatchSize)
}

func TestBatchingPlayerSyncEmptyDumpStoresNothing(t *testing.T) {
	syncer, wire := newBatchingDumpSyncer(t, `{}`, "")
	got, err := syncer.Sync(context.Background())
	if err != nil || got.Synced != 0 {
		t.Fatalf("result = %+v, %v, want nothing synced", got, err)
	}
	if n := len(wire.statements("INSERT INTO player")); n != 0 {
		t.Errorf("sent %d upserts for an empty dump", n)
	}
}

func TestBatchingProjectPlayerNewsUpdatedNumber(t *testing.T) {
	want := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	row := projectPlayer("1", &sleeper.Player{NewsUpdated: json.Number("1700000000000")})
	if got, ok := row[len(row)-1].(time.Time); !ok || !got.Equal(want) {
		t.Errorf("news_updated = %v, want %v", row[len(row)-1], want)
	}
}
