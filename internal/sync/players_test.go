package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// boolAt asserts row[i] is the bool want.
func boolAt(t *testing.T, row []any, i int, want bool) {
	t.Helper()
	if got, ok := row[i].(bool); !ok || got != want {
		t.Fatalf("row[%d]: got %#v, want %v", i, row[i], want)
	}
}

func intPtrAt(t *testing.T, row []any, i, want int) {
	t.Helper()
	if got, ok := row[i].(*int); !ok || got == nil || *got != want {
		t.Fatalf("row[%d]: got %#v, want %d", i, row[i], want)
	}
}

func strPtrAt(t *testing.T, row []any, i int, want string) {
	t.Helper()
	if got, ok := row[i].(*string); !ok || got == nil || *got != want {
		t.Fatalf("row[%d]: got %#v, want %q", i, row[i], want)
	}
}

// nullAt asserts row[i] is null-equivalent: untyped nil or a typed-nil
// pointer (pgx encodes both to SQL NULL).
func nullAt(t *testing.T, row []any, i int) {
	t.Helper()
	switch v := row[i].(type) {
	case nil:
		// untyped nil
	case *string:
		if v != nil {
			t.Fatalf("row[%d]: want null-equivalent, got %q", i, *v)
		}
	default:
		t.Fatalf("row[%d]: unexpected type %T", i, v)
	}
}

// TestProjectPlayerCoercion verifies the ingest pipeline: a decoded
// sleeper.Player with mixed/edge-case field types projects to the exact
// []any the player upsert expects (active -> bool, external IDs -> *string,
// news_updated -> time.Time, depth_chart_position -> *string, empty dates -> nil).
func TestProjectPlayerCoercion(t *testing.T) {
	epoch := float64(1700000000000) // 2023-11-14T22:13:20Z
	wantTS := time.UnixMilli(int64(epoch)).UTC()
	p := &sleeper.Player{
		FirstName:          new("Tom"),
		LastName:           new("Brady"),
		Position:           new("QB"),
		Team:               new("NE"),
		Weight:             new("220"),
		FantasyPositions:   []string{"QB"},
		Age:                new(40),
		Number:             new(12),
		BirthDate:          new("1977-08-03"),
		InjuryStartDate:    new(""), // empty date string must coerce to nil
		DepthChartOrder:    new(1),
		DepthChartPosition: float64(1),                      // int in API; coerced to *string for TEXT column
		Active:             "true",                          // string form, coerced to bool
		EspnID:             new(sleeper.FlexString("8356")), // arrived as a number
		RotoworldID:        new(sleeper.FlexString("8356")),
		NewsUpdated:        epoch,
	}

	row := projectPlayer("3086", p)

	if got, ok := row[0].(string); !ok || got != "3086" {
		t.Fatalf("sleeper_player_id: got %#v", row[0])
	}
	boolAt(t, row, 10, true)           // active string "true" -> bool true
	nullAt(t, row, 14)                 // injury_start_date "" -> nil
	intPtrAt(t, row, 15, 40)           // age *int
	strPtrAt(t, row, 17, "1977-08-03") // birth_date valid date -> *string
	strPtrAt(t, row, 22, "1")          // depth_chart_position float64(1) -> *string("1")
	strPtrAt(t, row, 27, "8356")       // espn_id number -> *string "8356"
	nullAt(t, row, 28)                 // rotowire_id null -> *string(nil) -> SQL NULL
	if got, ok := row[33].(time.Time); !ok || !got.Equal(wantTS) {
		t.Fatalf("news_updated: got %#v, want %v", row[33], wantTS)
	}
}

// TestProjectPlayerDepthChartPositionVariants verifies numeric and string
// depth_chart_position values never pass raw float64/int to pgx.
func TestProjectPlayerDepthChartPositionVariants(t *testing.T) {
	cases := []struct {
		name    string
		in      any
		want    string
		wantNil bool
	}{
		{"float64 int", float64(2), "2", false},
		{"int", 3, "3", false},
		{"json.Number", json.Number("1"), "1", false},
		{"string", "WR", "WR", false},
		{"empty string", "", "", true},
		{"nil", nil, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := projectPlayer("1", &sleeper.Player{DepthChartPosition: tc.in})
			if tc.wantNil {
				nullAt(t, row, 22)
				return
			}
			strPtrAt(t, row, 22, tc.want)
		})
	}
}

// TestProjectPlayerDatesAndNewsUpdated verifies empty date strings coerce to
// nil and unsupported news_updated types coerce to nil instead of raw any.
func TestProjectPlayerDatesAndNewsUpdated(t *testing.T) {
	row := projectPlayer("1", &sleeper.Player{
		BirthDate:       new("  "),
		InjuryStartDate: new(""),
		NewsUpdated:     "not-a-timestamp",
	})
	nullAt(t, row, 14)
	nullAt(t, row, 17)
	nullAt(t, row, 33)

	// Invalid json.Number must also yield nil rather than passing json.Number to pgx.
	row2 := projectPlayer("2", &sleeper.Player{
		NewsUpdated: json.Number("bad"),
	})
	nullAt(t, row2, 33)

	// Valid json.Number converts to UTC time.Time.
	wantTS := time.UnixMilli(1700000000000).UTC()
	row3 := projectPlayer("3", &sleeper.Player{
		NewsUpdated: json.Number("1700000000000"),
	})
	if got, ok := row3[33].(time.Time); !ok || !got.Equal(wantTS) {
		t.Fatalf("news_updated json.Number: got %#v, want %v", row3[33], wantTS)
	}
}

// TestProjectPlayerActiveVariants covers every active-coercion branch.
func TestProjectPlayerActiveVariants(t *testing.T) {
	cases := []struct {
		active any
		want   bool
	}{
		{true, true},
		{false, false},
		{float64(1), true},
		{float64(0), false},
		{"true", true},
		{"True", true},
		{"false", false},
		{nil, false},
	}
	for _, c := range cases {
		row := projectPlayer("1", &sleeper.Player{Active: c.active})
		boolAt(t, row, 10, c.want)
	}
}

func TestPlayerUpsertSQLAndBatchQueuing(t *testing.T) {
	if !strings.Contains(playerUpsertSQL, "INSERT INTO player (sleeper_player_id, first_name") {
		t.Fatalf("unexpected playerUpsertSQL: %s", playerUpsertSQL)
	}
	if !strings.Contains(playerUpsertSQL, "$34") {
		t.Fatalf("playerUpsertSQL missing $34 placeholder for 34 columns: %s", playerUpsertSQL)
	}

	b := &pgxBatch{}
	b.add(projectPlayer("1", &sleeper.Player{FirstName: new("A")}))
	b.add(projectPlayer("2", &sleeper.Player{FirstName: new("B")}))
	if b.batch.Len() != 2 {
		t.Fatalf("pgxBatch queued len = %d, want 2", b.batch.Len())
	}
}

var placeholderRe = regexp.MustCompile(`\$\d+`)

// wantArgs asserts the arguments of statement i in batch, and that the statement
// has one placeholder for each of them. The order matters: nothing else notices
// two swapped arguments of the same type.
func wantArgs(t *testing.T, batch *pgx.Batch, i int, want ...any) {
	t.Helper()
	q := batch.QueuedQueries[i]
	gotJSON, gotErr := json.Marshal(q.Arguments)
	wantJSON, wantErr := json.Marshal(want)
	if err := errors.Join(gotErr, wantErr); err != nil {
		t.Fatalf("marshal arguments of statement %d: %v", i, err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Errorf("arguments of statement %d:\n got %s\nwant %s", i, gotJSON, wantJSON)
	}

	placeholders := make(map[string]bool)
	for _, p := range placeholderRe.FindAllString(q.SQL, -1) {
		placeholders[p] = true
	}
	if len(placeholders) != len(q.Arguments) {
		t.Errorf("statement %d uses %d placeholders for %d arguments:\n%s", i, len(placeholders), len(q.Arguments), q.SQL)
	}
}

func TestRankingAndInjuryBatchQueuing(t *testing.T) {
	pid := uuid.New()
	sid2pid := map[string]uuid.UUID{"100": pid}

	ddRecord := map[string]any{"sleeper_id": "100", "date": "2026-12-23T00:00:00Z"}
	ddArgs := make([]any, 0, len(rankingDataCols)+4)
	ddArgs = append(ddArgs, pid, "Dynasty Daddy", 14)
	for i, col := range rankingDataCols {
		ddRecord[col.name] = i
		if col.typ == colTypeText {
			ddRecord[col.name] = "value of " + col.name
		}
		ddArgs = append(ddArgs, ddRecord[col.name])
	}
	var ddBatch pgx.Batch
	ddRes := &RankingsSyncResult{}
	gotPID, matched := queueRankingRecord(&ddBatch, ddRecord, 14, "Dynasty Daddy", sid2pid, ddRes)
	if !matched || gotPID != pid || ddBatch.Len() != 1 {
		t.Fatalf("queueRankingRecord: matched=%v pid=%v len=%d res=%+v", matched, gotPID, ddBatch.Len(), ddRes)
	}
	wantArgs(t, &ddBatch, 0, append(ddArgs, ddRecord["date"])...)

	var fcBatch pgx.Batch
	fcRes := &FantasyCalcResult{}
	gotPID, matched = queueFantasyCalcRecord(&fcBatch, map[string]any{
		"player": map[string]any{"sleeperId": "100", "position": "WR", "maybeTeam": "KC"},
		"value":  float64(6500), "maybeRosterPercent": 0.455, "trend30Day": float64(100), "redraftValue": float64(300),
		"overallRank": float64(5), "positionRank": float64(2),
	}, models.FormatCombos[0], sid2pid, "FantasyCalc", fcRes)
	// FantasyCalc queues both player_ranking and player_ranking_history per matched player.
	if !matched || gotPID != pid || fcBatch.Len() != 2 {
		t.Fatalf("queueFantasyCalcRecord: matched=%v pid=%v len=%d res=%+v", matched, gotPID, fcBatch.Len(), fcRes)
	}
	market := models.FormatCombos[0].Market
	wantArgs(t, &fcBatch, 0, pid, "FantasyCalc", market, "WR", "KC", 5, 2, 6500, 6400, 300, "45.50")
	wantArgs(t, &fcBatch, 1, pid, "FantasyCalc", market, 6500, 5, 2, 300)

	var injBatch pgx.Batch
	queuePlayerInjury(&injBatch, map[string]any{
		"status": "Questionable", "injury_type": "Knee", "comment": "Expected to play",
		"practice_1": "DNP", "practice_3": "LP", "practice_report_injury_type": "Knee soreness",
	}, pid)
	if injBatch.Len() != 1 {
		t.Fatalf("queuePlayerInjury len = %d, want 1", injBatch.Len())
	}
	wantArgs(t, &injBatch, 0, "Questionable", "Knee", "Expected to play", "LP", "Knee soreness", pid)

	var fpBatch pgx.Batch
	out := queueFPRankingRecord(&fpBatch, map[string]any{
		"player_name": "Test Player", "team_id": "KC", "position_id": "WR",
		"rank": map[string]any{"ECR": map[string]any{"DYN": map[string]any{"ALL": float64(10), "WR": float64(4)}}},
	}, map[string]uuid.UUID{"test player|KC": pid})
	if !out.matched || out.pid != pid || fpBatch.Len() != 1 {
		t.Fatalf("queueFPRankingRecord: out=%+v len=%d", out, fpBatch.Len())
	}
	wantArgs(t, &fpBatch, 0, pid, fpRankingsSource, fpRankingsMarket, "WR", "KC", 10, 4)
}

var errRejected = errors.New("rejected by the database")

// fakeBatchConn stands in for Postgres in batch tests. It rejects every
// statement whose first argument equals bad and, like Postgres, applies none of
// a batch's statements when it rejects one of them.
type fakeBatchConn struct {
	bad     any
	batches int
	applied []any // first argument of every applied statement
	onBatch func()
}

type okBatchResults struct{ pgx.BatchResults }

func (okBatchResults) Close() error { return nil }

func (f *fakeBatchConn) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	f.batches++
	if f.onBatch != nil {
		f.onBatch()
	}
	ids := make([]any, 0, b.Len())
	for _, q := range b.QueuedQueries {
		if q.Arguments[0] == f.bad {
			return pgx.FailedBatchResults(b, errRejected)
		}
		ids = append(ids, q.Arguments[0])
	}
	f.applied = append(f.applied, ids...)
	return okBatchResults{}
}

func (f *fakeBatchConn) Exec(_ context.Context, _ string, arguments ...any) (pgconn.CommandTag, error) {
	if arguments[0] == f.bad {
		return pgconn.CommandTag{}, errRejected
	}
	f.applied = append(f.applied, arguments[0])
	return pgconn.CommandTag{}, nil
}

func queueIDs(ids ...any) *pgx.Batch {
	batch := &pgx.Batch{}
	for _, id := range ids {
		batch.Queue("UPDATE player SET active = true WHERE id = $1", id)
	}
	return batch
}

func TestExecBatchSendsHealthyBatchOnce(t *testing.T) {
	conn := &fakeBatchConn{}
	errs := execBatch(context.Background(), conn, queueIDs(1, 2, 3))
	if len(errs) != 3 || errors.Join(errs...) != nil {
		t.Fatalf("errs = %v, want three nil errors", errs)
	}
	if conn.batches != 1 || !slices.Equal(conn.applied, []any{1, 2, 3}) {
		t.Fatalf("batches = %d, applied = %v, want one batch applying 1, 2, 3", conn.batches, conn.applied)
	}

	if errs := execBatch(context.Background(), conn, &pgx.Batch{}); len(errs) != 0 || conn.batches != 1 {
		t.Fatalf("empty batch: errs = %v, batches = %d, want nothing sent", errs, conn.batches)
	}
}

func TestExecBatchBadStatementOnlyLosesItself(t *testing.T) {
	conn := &fakeBatchConn{bad: 3}
	errs := execBatch(context.Background(), conn, queueIDs(1, 2, 3, 4, 5))
	for i, err := range errs {
		if wantErr := i == 2; errors.Is(err, errRejected) != wantErr {
			t.Errorf("errs[%d] = %v, want rejected = %v", i, err, wantErr)
		}
	}
	if !slices.Equal(conn.applied, []any{1, 2, 4, 5}) {
		t.Fatalf("applied = %v, want every statement except 3", conn.applied)
	}

	conn = &fakeBatchConn{bad: 3}
	if got := sendBatchExec(context.Background(), conn, queueIDs(1, 2, 3, 4, 5), "test"); got != len(conn.applied) || got != 4 {
		t.Fatalf("sendBatchExec = %d with %d applied, want 4", got, len(conn.applied))
	}
}

func TestExecBatchStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	conn := &fakeBatchConn{bad: 1, onBatch: cancel}
	for i, err := range execBatch(ctx, conn, queueIDs(1, 2)) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("errs[%d] = %v, want context.Canceled", i, err)
		}
	}
	if len(conn.applied) != 0 {
		t.Fatalf("applied = %v after the context ended, want none", conn.applied)
	}
}

func TestFlushInjuryBatchCountsUpdatedPlayers(t *testing.T) {
	got := flushInjuryBatch(context.Background(), &fakeBatchConn{bad: 2}, queueIDs(1, 2, 3), []any{1, 2, 3})
	if got != 2 {
		t.Fatalf("updated = %d, want 2 (one of the three updates is rejected)", got)
	}
}
