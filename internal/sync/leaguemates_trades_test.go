package sync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/sleeper"
)

// TestScanWeeksForWholeSeason pins the window the `backfill-trades` command
// relies on: a span equal to the current week reaches back to week 1.
func TestScanWeeksForWholeSeason(t *testing.T) {
	for _, current := range []int{1, 2, 16, 18} {
		weeks := scanWeeksFor(current, current)
		if len(weeks) != current || weeks[0] != current || weeks[len(weeks)-1] != 1 {
			t.Errorf("current week %d: got %v, want %d down to 1", current, weeks, current)
		}
	}
}

type fakeRow struct {
	val int
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if n, ok := dest[0].(*int); ok {
		*n = r.val
	}
	return nil
}

type fakeTradeTx struct {
	storedAssets int
	countErr     error
	failOnSubstr string
	execErr      error
	commitErr    error

	execSQLs   []string
	execArgs   [][]any
	execsAtRow int // statements run before the asset count
	rowArgs    []any
	committed  bool
	rolledBack bool
}

func (f *fakeTradeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execSQLs = append(f.execSQLs, sql)
	f.execArgs = append(f.execArgs, args)
	if f.failOnSubstr != "" && strings.Contains(sql, f.failOnSubstr) {
		return pgconn.CommandTag{}, f.execErr
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (f *fakeTradeTx) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	f.execsAtRow = len(f.execSQLs)
	f.rowArgs = args
	return fakeRow{val: f.storedAssets, err: f.countErr}
}

func (f *fakeTradeTx) Commit(_ context.Context) error {
	if f.commitErr != nil {
		return f.commitErr
	}
	f.committed = true
	return nil
}

func (f *fakeTradeTx) Rollback(_ context.Context) error {
	if f.committed {
		return pgx.ErrTxClosed
	}
	f.rolledBack = true
	return nil
}

// sampleTradeAssets is how many asset rows sampleTrade stores: the added
// player, the drop-only player and the pick.
const sampleTradeAssets = 3

func sampleTrade() *sleeper.Transaction {
	return &sleeper.Transaction{
		TxnID:   "txn-1",
		Type:    "trade",
		Status:  "complete",
		Creator: "user-1",
		Leg:     5,
		Adds:    map[string]any{"p1": float64(2)},
		Drops:   map[string]any{"p1": float64(1), "p2": float64(2)},
		DraftPicks: []sleeper.TradeDraftPick{
			{Season: "2027", Round: 1, RosterID: 1, PreviousOwnerID: 1, OwnerID: 2},
		},
	}
}

func TestStoreTradeInTxNewTrade(t *testing.T) {
	tx := &fakeTradeTx{}
	watchSet := map[string]bool{"p1": true}

	if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", true, watchSet); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !tx.committed {
		t.Fatal("expected transaction to commit")
	}
	if tx.rolledBack {
		t.Fatal("expected no rollback after successful commit")
	}
	// Expect 1 transaction upsert + 1 add asset + 1 drop-only asset + 1 pick asset = 4 execs.
	if len(tx.execSQLs) != 4 {
		t.Fatalf("exec count = %d, want 4", len(tx.execSQLs))
	}
	// The upsert's row lock is what makes a concurrent run wait, so the assets
	// must be counted after it.
	if tx.execsAtRow != 1 {
		t.Fatalf("assets counted after %d statements, want 1 (the transaction upsert)", tx.execsAtRow)
	}
	if len(tx.rowArgs) != 1 || tx.rowArgs[0] != "txn-1" {
		t.Fatalf("asset count args = %v, want the transaction id", tx.rowArgs)
	}
	if !strings.Contains(tx.execSQLs[0], "involves_watch_set = EXCLUDED.involves_watch_set") {
		t.Fatalf("transaction upsert must update involves_watch_set on conflict: %s", tx.execSQLs[0])
	}
	// Arg index 11 is involvesWatchSet (must be true since p1 is in watchSet).
	if got, ok := tx.execArgs[0][11].(bool); !ok || !got {
		t.Fatalf("involves_watch_set arg = %#v, want true", tx.execArgs[0][11])
	}
}

// p1 leaves roster 1 (drops) for roster 2 (adds); args 4 and 5 of its insert
// are the from and to rosters.
func TestStoreTradeInTxAssetRosters(t *testing.T) {
	tx := &fakeTradeTx{}
	if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", true, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for i, want := range map[int]int{4: 1, 5: 2} {
		if got, ok := tx.execArgs[1][i].(*int); !ok || got == nil || *got != want {
			t.Errorf("p1 insert arg %d = %v, want roster %d", i, tx.execArgs[1][i], want)
		}
	}
}

func TestStoreTradeInTxSkipsReinsertingImmutableAssets(t *testing.T) {
	tx := &fakeTradeTx{storedAssets: sampleTradeAssets}
	watchSet := map[string]bool{"p2": true, "other": true}

	if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", true, watchSet); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !tx.committed {
		t.Fatal("expected transaction to commit")
	}
	// The complete asset set is neither deleted nor reinserted: after the
	// transaction upsert, only its watch-set flags are brought up to date.
	if len(tx.execSQLs) != 2 {
		t.Fatalf("exec count = %d, want 2 (skip asset delete/reinsert)", len(tx.execSQLs))
	}
	if !strings.Contains(tx.execSQLs[1], "UPDATE leaguemate_trade_asset SET is_watch_set") {
		t.Fatalf("second statement must refresh the asset watch flags: %s", tx.execSQLs[1])
	}
	if got, ok := tx.execArgs[1][1].([]string); !ok || len(got) != 1 || got[0] != "p2" {
		t.Fatalf("watched players arg = %#v, want [p2]", tx.execArgs[1][1])
	}
}

// A nil slice would reach Postgres as NULL, and "= ANY(NULL)" is NULL rather
// than false, so no stale flag would ever be cleared.
func TestStoreTradeInTxClearsWatchFlagsWithEmptyArray(t *testing.T) {
	tx := &fakeTradeTx{storedAssets: sampleTradeAssets}
	if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", true, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, ok := tx.execArgs[1][1].([]string); !ok || got == nil || len(got) != 0 {
		t.Fatalf("watched players arg = %#v, want a non-nil empty slice", tx.execArgs[1][1])
	}
}

// Trades stored before assets were written atomically can be missing assets or
// hold them twice. Scanning such a trade again must replace the whole set.
func TestStoreTradeInTxReplacesDamagedAssets(t *testing.T) {
	for name, stored := range map[string]int{
		"missing assets":    sampleTradeAssets - 1,
		"duplicated assets": 2 * sampleTradeAssets,
	} {
		t.Run(name, func(t *testing.T) {
			tx := &fakeTradeTx{storedAssets: stored}
			if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", true, nil); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tx.committed {
				t.Fatal("expected transaction to commit")
			}
			// Transaction upsert, asset delete, then every asset again.
			if len(tx.execSQLs) != 2+sampleTradeAssets {
				t.Fatalf("exec count = %d, want %d", len(tx.execSQLs), 2+sampleTradeAssets)
			}
			if !strings.Contains(tx.execSQLs[1], "DELETE FROM leaguemate_trade_asset") {
				t.Fatalf("second statement must clear the damaged assets: %s", tx.execSQLs[1])
			}
		})
	}
}

var (
	errTestDBConstraint = errors.New("db constraint error")
	errTestCommitFailed = errors.New("commit failed")
)

func TestStoreTradeInTxRollsBackOnAssetError(t *testing.T) {
	cases := []struct {
		name         string
		storedAssets int
		failOnSubstr string
	}{
		{"transaction upsert error", 0, "INSERT INTO leaguemate_transaction"},
		{"player add asset error", 0, "VALUES ($1, $2, $3, 'player', $4, $5, $6, $7)"},
		{"player drop asset error", 0, "VALUES ($1, $2, $3, 'player', $4, $5, NULL, $6)"},
		{"pick asset error", 0, "VALUES ($1, $2, $3, 'pick'"},
		{"damaged asset delete error", 1, "DELETE FROM leaguemate_trade_asset"},
		{"watch flag refresh error", sampleTradeAssets, "UPDATE leaguemate_trade_asset"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := &fakeTradeTx{
				storedAssets: tc.storedAssets,
				failOnSubstr: tc.failOnSubstr,
				execErr:      errTestDBConstraint,
			}
			err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", false, nil)
			if !errors.Is(err, errTestDBConstraint) {
				t.Fatalf("expected wrapped %v, got %v", errTestDBConstraint, err)
			}
			if tx.committed {
				t.Fatal("transaction must not commit on error")
			}
			if !tx.rolledBack {
				t.Fatal("transaction must roll back on error")
			}
		})
	}
}

func TestStoreTradeInTxRollsBackOnCountError(t *testing.T) {
	tx := &fakeTradeTx{countErr: errTestDBConstraint}
	if err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", false, nil); !errors.Is(err, errTestDBConstraint) {
		t.Fatalf("expected wrapped %v, got %v", errTestDBConstraint, err)
	}
	if tx.committed || !tx.rolledBack {
		t.Fatalf("committed=%v rolledBack=%v, want a rollback", tx.committed, tx.rolledBack)
	}
}

func TestStoreTradeInTxCommitError(t *testing.T) {
	tx := &fakeTradeTx{storedAssets: sampleTradeAssets, commitErr: errTestCommitFailed}

	err := storeTradeInTx(t.Context(), tx, sampleTrade(), "lg-1", false, nil)
	if !errors.Is(err, errTestCommitFailed) {
		t.Fatalf("expected wrapped %v, got %v", errTestCommitFailed, err)
	}
	if !tx.rolledBack {
		t.Fatal("deferred rollback should run when commit fails")
	}
}
