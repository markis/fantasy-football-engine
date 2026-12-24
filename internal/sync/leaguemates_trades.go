package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

// LeaguemateTradesSyncer stores completed trades from mapped leagues.
type LeaguemateTradesSyncer struct {
	pool    *db.Pool
	sleeper *sleeper.Client
}

// NewLeaguemateTradesSyncer creates a new trades syncer.
func NewLeaguemateTradesSyncer(pool *db.Pool, sleeperClient *sleeper.Client) *LeaguemateTradesSyncer {
	return &LeaguemateTradesSyncer{pool: pool, sleeper: sleeperClient}
}

// TradesSyncResult is the result of a trades sync.
type TradesSyncResult struct {
	TradesStored   int    `json:"tradesStored"`
	LeaguesScanned int    `json:"leaguesScanned"`
	WeeksFailed    int    `json:"weeksFailed"`  // weeks of a league that could not be read
	TradesFailed   int    `json:"tradesFailed"` // trades that were read but not stored
	Status         string `json:"status"`
}

// leagueInfo is a mapped league fetched for the trades sync.
type leagueInfo struct {
	id             string
	status         string
	isMarkisLeague bool
}

// tradeTx is the subset of pgx.Tx used by storeTradeInTx so transactional
// trade storage can be unit-tested without a live database.
type tradeTx interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// tradeOutcomes tells how the requests to Sleeper and the writes went.
type tradeOutcomes struct {
	reads, writes util.BatchErrors
}

// Sync stores completed trades from mapped leagues for the current season. It
// returns an error if no week could be read, no trade could be stored or ctx ends;
// the result counts single failures.
func (s *LeaguemateTradesSyncer) Sync(ctx context.Context, maxWeeks int) (*TradesSyncResult, error) {
	if maxWeeks <= 0 {
		maxWeeks = 3
	}
	result := &TradesSyncResult{Status: "ok"}

	// Get watch set (players on Markis's rosters).
	watchSet, err := s.loadWatchSet(ctx)
	if err != nil {
		return nil, err
	}

	season := s.sleeper.CurrentSeason(ctx)
	leagues, err := s.fetchLeagues(ctx, season)
	if err != nil {
		return nil, err
	}

	currentWeek := s.sleeper.CurrentWeek(ctx)

	var outcomes tradeOutcomes
	for _, lg := range leagues {
		if ctx.Err() != nil {
			break
		}
		// Skip drafting/pre_draft leagues.
		if lg.status == "drafting" || lg.status == "pre_draft" {
			continue
		}

		scanWeeks := scanWeeksFor(currentWeek, maxWeeks)
		result.TradesStored += s.processLeagueTrades(ctx, lg, scanWeeks, watchSet, &outcomes)
		result.LeaguesScanned++
	}

	result.WeeksFailed, result.TradesFailed = outcomes.reads.Failed(), outcomes.writes.Failed()
	slog.Info("trades sync complete", "trades", result.TradesStored, "leagues", result.LeaguesScanned,
		"weeks_failed", result.WeeksFailed, "trades_failed", result.TradesFailed)
	if err := outcomes.reads.Err(ctx, "read transactions"); err != nil {
		return result, err
	}
	return result, outcomes.writes.Err(ctx, "store trades")
}

// fetchLeagues loads mapped leagues for the given season used as candidates
// for trade scanning.
func (s *LeaguemateTradesSyncer) fetchLeagues(ctx context.Context, season string) ([]leagueInfo, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT league_id, status, is_markis_league FROM league WHERE season = $1",
		season)
	if err != nil {
		return nil, fmt.Errorf("query leagues for season %s: %w", season, err)
	}
	defer rows.Close()

	var leagues []leagueInfo
	for rows.Next() {
		var li leagueInfo
		var status *string
		if err := rows.Scan(&li.id, &status, &li.isMarkisLeague); err != nil {
			continue
		}
		if status != nil {
			li.status = *status
		}
		leagues = append(leagues, li)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate leagues for season %s: %w", season, err)
	}
	return leagues, nil
}

// lastRegularSeasonWeek is what sleeper.Client.CurrentWeek reports from the
// final regular-season week until the next season starts.
const lastRegularSeasonWeek = 18

// scanWeeksFor computes which weeks to scan for transactions, preferring the
// most recent maxWeeks weeks up to the current week, or weeks 1..maxWeeks
// when the current week is unknown.
//
// Once the regular season is over it also scans week 1. Sleeper moves on to
// the next season during the off-season, and books every trade made before that
// season starts under week 1 of its leagues.
func scanWeeksFor(currentWeek, maxWeeks int) []int {
	var weeks []int
	if currentWeek > 0 {
		lo := max(currentWeek-maxWeeks+1, 1)
		for w := currentWeek; w >= lo; w-- {
			weeks = append(weeks, w)
		}
		if currentWeek >= lastRegularSeasonWeek && lo > 1 {
			weeks = append(weeks, 1)
		}
	} else {
		for w := 1; w <= maxWeeks; w++ {
			weeks = append(weeks, w)
		}
	}
	return weeks
}

// processLeagueTrades scans the given weeks for one league's completed trades
// and stores them, returning the number of trades stored.
func (s *LeaguemateTradesSyncer) processLeagueTrades(
	ctx context.Context, lg leagueInfo, weeks []int, watchSet map[string]bool, outcomes *tradeOutcomes,
) int {
	stored := 0
	for _, week := range weeks {
		if ctx.Err() != nil {
			break
		}
		txns, err := s.sleeper.GetLeagueTransactions(ctx, lg.id, week)
		outcomes.reads.Record(err)
		if err != nil {
			slog.Warn("get transactions", "league", lg.id, "week", week, "err", err)
			continue
		}
		for i := range txns {
			t := &txns[i]
			if t.Type != "trade" || t.Status != "complete" || t.TxnID == "" {
				continue
			}
			err := s.storeTrade(ctx, t, lg.id, lg.isMarkisLeague, watchSet)
			outcomes.writes.Record(err)
			if err != nil {
				slog.Warn("store trade", "id", t.TxnID, "err", err)
				continue
			}
			stored++
		}
	}
	return stored
}

func (s *LeaguemateTradesSyncer) storeTrade(
	ctx context.Context,
	t *sleeper.Transaction,
	leagueID string,
	isMarkisLeague bool,
	watchSet map[string]bool,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin trade tx: %w", err)
	}
	return storeTradeInTx(ctx, tx, t, leagueID, isMarkisLeague, watchSet)
}

// storeTradeInTx atomically upserts a completed trade and its assets within
// tx. Completed trades are immutable, so when all of a trade's assets are
// already stored only last_synced_at and the watch-set flags are updated. A
// stored set of the wrong size (runs before trades were stored atomically could
// leave one incomplete or duplicated) is replaced. Any error rolls back the
// transaction so no partial trades are persisted.
func storeTradeInTx(
	ctx context.Context,
	tx tradeTx,
	t *sleeper.Transaction,
	leagueID string,
	isMarkisLeague bool,
	watchSet map[string]bool,
) error {
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.Warn("rollback trade tx", "id", t.TxnID, "err", rbErr)
		}
	}()

	raw, marshalErr := json.Marshal(t)
	if marshalErr != nil {
		slog.Warn("failed to marshal transaction", "txn_id", t.TxnID, "err", marshalErr)
		raw = []byte("{}")
	}

	adds := t.Adds
	if adds == nil {
		adds = map[string]any{}
	}
	drops := t.Drops
	if drops == nil {
		drops = map[string]any{}
	}

	txnID := string(t.TxnID)
	involvesWatchSet := tradeInvolvesWatchSet(adds, drops, watchSet)

	if err := insertTradeTransaction(ctx, tx, txnID, leagueID, t, isMarkisLeague, involvesWatchSet, raw); err != nil {
		return err
	}

	if err := storeTradeAssets(ctx, tx, txnID, leagueID, adds, drops, t.DraftPicks, watchSet); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit trade %s: %w", txnID, err)
	}
	return nil
}

// storeTradeAssets makes the stored assets of a trade match Sleeper's: it
// leaves a complete set in place and only refreshes its watch-set flags, and
// otherwise writes the whole set.
func storeTradeAssets(
	ctx context.Context,
	tx tradeTx,
	txnID, leagueID string,
	adds, drops map[string]any,
	picks []sleeper.TradeDraftPick,
	watchSet map[string]bool,
) error {
	stored, err := countTradeAssets(ctx, tx, txnID)
	if err != nil {
		return err
	}
	if stored == expectedTradeAssets(adds, drops, picks) {
		return refreshAssetWatchFlags(ctx, tx, txnID, watchedTradePlayers(adds, drops, watchSet))
	}
	if stored > 0 {
		if err := deleteTradeAssets(ctx, tx, txnID); err != nil {
			return err
		}
	}
	if err := insertPlayerTradeAssets(ctx, tx, txnID, leagueID, adds, drops, watchSet); err != nil {
		return err
	}
	return insertPickTradeAssets(ctx, tx, txnID, leagueID, picks)
}

// expectedTradeAssets returns how many rows insertPlayerTradeAssets and
// insertPickTradeAssets write for a trade: one per distinct player and pick.
func expectedTradeAssets(adds, drops map[string]any, picks []sleeper.TradeDraftPick) int {
	n := len(adds) + len(picks)
	for pid := range drops {
		if _, ok := adds[pid]; !ok {
			n++
		}
	}
	return n
}

// watchedTradePlayers returns the trade's players that are in the watch set.
func watchedTradePlayers(adds, drops map[string]any, watchSet map[string]bool) []string {
	watched := []string{}
	for pid := range adds {
		if watchSet[pid] {
			watched = append(watched, pid)
		}
	}
	for pid := range drops {
		if _, ok := adds[pid]; !ok && watchSet[pid] {
			watched = append(watched, pid)
		}
	}
	return watched
}

// tradeInvolvesWatchSet reports whether any added or dropped player is in
// the watch set (players on Markis's rosters).
func tradeInvolvesWatchSet(adds, drops map[string]any, watchSet map[string]bool) bool {
	for pid := range adds {
		if watchSet[pid] {
			return true
		}
	}
	for pid := range drops {
		if watchSet[pid] {
			return true
		}
	}
	return false
}

// insertTradeTransaction upserts the leaguemate_transaction row for a trade
// inside tx, acquiring the row lock on transaction_id to serialize concurrent
// writers.
func insertTradeTransaction(
	ctx context.Context,
	tx tradeTx,
	txnID, leagueID string,
	t *sleeper.Transaction,
	isMarkisLeague, involvesWatchSet bool,
	raw []byte,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO leaguemate_transaction (transaction_id, league_id, type, status, creator,
			week, roster_ids, consenter_ids, created_at, status_updated_at,
			is_markis_league, involves_watch_set, raw, last_synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, now())
		ON CONFLICT (transaction_id) DO UPDATE SET
			involves_watch_set = EXCLUDED.involves_watch_set,
			last_synced_at = now()
	`, txnID, leagueID, "trade", string(t.Status),
		nilIfEmpty(string(t.Creator)), int(t.Leg),
		[]int(t.RosterIDs), []int(t.ConsenterIDs),
		(*time.Time)(t.Created), (*time.Time)(t.StatusUpdated),
		isMarkisLeague, involvesWatchSet, raw)
	if err != nil {
		return fmt.Errorf("upsert trade transaction %s: %w", txnID, err)
	}
	return nil
}

// countTradeAssets returns how many leaguemate_trade_asset rows are stored for
// txnID.
func countTradeAssets(ctx context.Context, tx tradeTx, txnID string) (int, error) {
	var n int
	if err := tx.QueryRow(ctx,
		"SELECT count(*) FROM leaguemate_trade_asset WHERE transaction_id = $1",
		txnID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count trade assets for %s: %w", txnID, err)
	}
	return n, nil
}

// deleteTradeAssets removes a trade's stored assets so the full set can be
// written again in the same transaction.
func deleteTradeAssets(ctx context.Context, tx tradeTx, txnID string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM leaguemate_trade_asset WHERE transaction_id = $1", txnID); err != nil {
		return fmt.Errorf("delete trade assets for %s: %w", txnID, err)
	}
	return nil
}

// refreshAssetWatchFlags brings is_watch_set in line with the current watch
// set, so a trade's asset flags agree with its involves_watch_set.
func refreshAssetWatchFlags(ctx context.Context, tx tradeTx, txnID string, watched []string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE leaguemate_trade_asset SET is_watch_set = (sleeper_player_id = ANY($2))
		WHERE transaction_id = $1 AND asset_type = 'player'
			AND is_watch_set IS DISTINCT FROM (sleeper_player_id = ANY($2))
	`, txnID, watched); err != nil {
		return fmt.Errorf("refresh watch flags for %s: %w", txnID, err)
	}
	return nil
}

// insertPlayerTradeAssets stores the player assets moved in a trade, derived
// from the transaction's adds/drops maps.
func insertPlayerTradeAssets(
	ctx context.Context,
	tx tradeTx,
	txnID, leagueID string,
	adds, drops map[string]any,
	watchSet map[string]bool,
) error {
	for pid, toRoster := range adds {
		fromRoster := drops[pid]
		isWatch := watchSet[pid]
		if _, err := tx.Exec(ctx, `
			INSERT INTO leaguemate_trade_asset (id, transaction_id, league_id, asset_type,
				sleeper_player_id, from_roster_id, to_roster_id, is_watch_set)
			VALUES ($1, $2, $3, 'player', $4, $5, $6, $7)
		`, uuid.New(), txnID, leagueID, pid, toInt(fromRoster), toInt(toRoster), isWatch); err != nil {
			return fmt.Errorf("insert trade asset (add) for %s player %s: %w", txnID, pid, err)
		}
	}
	for pid, fromRoster := range drops {
		if _, ok := adds[pid]; ok {
			continue // already handled
		}
		isWatch := watchSet[pid]
		if _, err := tx.Exec(ctx, `
			INSERT INTO leaguemate_trade_asset (id, transaction_id, league_id, asset_type,
				sleeper_player_id, from_roster_id, to_roster_id, is_watch_set)
			VALUES ($1, $2, $3, 'player', $4, $5, NULL, $6)
		`, uuid.New(), txnID, leagueID, pid, toInt(fromRoster), isWatch); err != nil {
			return fmt.Errorf("insert trade asset (drop) for %s player %s: %w", txnID, pid, err)
		}
	}
	return nil
}

// insertPickTradeAssets stores the draft pick assets moved in a trade.
func insertPickTradeAssets(ctx context.Context, tx tradeTx, txnID, leagueID string, picks []sleeper.TradeDraftPick) error {
	for _, pick := range picks {
		if _, err := tx.Exec(ctx, `
			INSERT INTO leaguemate_trade_asset (id, transaction_id, league_id, asset_type,
				pick_season, pick_round, pick_roster_id, from_roster_id, to_roster_id)
			VALUES ($1, $2, $3, 'pick', $4, $5, $6, $7, $8)
		`, uuid.New(), txnID, leagueID,
			nilIfEmpty(string(pick.Season)), int(pick.Round), int(pick.RosterID), int(pick.PreviousOwnerID), int(pick.OwnerID)); err != nil {
			return fmt.Errorf("insert trade asset (pick) for %s: %w", txnID, err)
		}
	}
	return nil
}

// loadWatchSet returns the set of Sleeper player IDs currently on Markis's
// own rosters across Markis's leagues. A league that was renewed for a new
// season keeps its old row and final rosters, so replaced leagues are left out.
func (s *LeaguemateTradesSyncer) loadWatchSet(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT lrp.sleeper_player_id
		FROM leaguemate_roster_player lrp
		JOIN league l ON l.league_id = lrp.league_id
		JOIN league_manager m ON m.league_id = lrp.league_id AND m.roster_id = lrp.roster_id
		WHERE l.is_markis_league AND m.is_markis AND lrp.sleeper_player_id IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = l.league_id)
	`)
	if err != nil {
		return nil, fmt.Errorf("load watch set: %w", err)
	}
	defer rows.Close()

	result := make(map[string]bool)
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			continue
		}
		result[pid] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate watch set: %w", err)
	}
	return result, nil
}
