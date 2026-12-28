package query

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

// --- Leaguemate intelligence tools ---
//
// Sleeper gives a renewed league a new id, and last season's copy stays in the
// database. The queries leave it out, or it would count as a second league.

var (
	errUsernameRequired   = errors.New("username is required")
	errLeaguemateNotFound = errors.New("no leaguemate found")
	errUnknownTxnType     = errors.New("unknown transaction type: use trade, waiver, free_agent or commissioner")
)

var restTxnTypes = []string{"trade", "waiver", "free_agent", "commissioner"}

// LeaguemateOverlap shows which leaguemates own a player across all their leagues.
// limit caps the owner list (a popular player has 150+ owners) but never drops an
// owner in one of your leagues, the only ones you can trade with; limit <= 0 keeps
// every owner. owner_count is always the full count.
func (s *Service) LeaguemateOverlap(
	ctx context.Context,
	playerID string,
	includeOwner bool,
	limit int,
) (map[string]any, error) {
	player := map[string]any{colPlayerID: playerID, colName: nil, colPosition: nil, colTeam: nil}
	var name, pos, team *string
	err := s.pool.QueryRow(ctx,
		"SELECT full_name, position, team FROM player WHERE sleeper_player_id = $1", playerID,
	).Scan(&name, &pos, &team)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query player %s: %w", playerID, err)
	}
	if err == nil {
		player[colName] = util.StrOrEmpty(name)
		player[colPosition] = util.StrOrEmpty(pos)
		player[colTeam] = util.StrOrEmpty(team)
	}

	var ownerOwns bool
	if mErr := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM leaguemate_roster_player r
		JOIN league_manager m ON m.league_id=r.league_id AND m.roster_id=r.roster_id
		WHERE r.sleeper_player_id=$1 AND m.is_owner
		AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = m.league_id))
	`, playerID).Scan(&ownerOwns); mErr != nil && !errors.Is(mErr, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query whether the owner has player %s: %w", playerID, mErr)
	}

	excludeOwner := ""
	if !includeOwner {
		excludeOwner = "AND NOT m.is_owner "
	}
	rows, err := s.pool.Query(ctx, `
		SELECT m.user_id, su.username, su.display_name,
		  bool_or(l.is_owner_league) AS in_my_leagues,
		  count(*) FILTER (WHERE l.is_owner_league) AS in_my_leagues_count,
		  count(*) FILTER (WHERE NOT l.is_owner_league) AS in_other_leagues_count,
		  count(*) AS total_leagues,
		  string_agg(DISTINCT l.name, ', ' ORDER BY l.name) AS leagues
		FROM leaguemate_roster_player r
		JOIN league_manager m ON m.league_id=r.league_id AND m.roster_id=r.roster_id
		JOIN league l ON l.league_id=r.league_id
		JOIN sleeper_user su ON su.user_id=m.user_id
		WHERE r.sleeper_player_id = $1
		AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = l.league_id) `+excludeOwner+`
		GROUP BY m.user_id, su.username, su.display_name
		ORDER BY total_leagues DESC, in_my_leagues_count DESC, m.user_id
	`, playerID)
	if err != nil {
		return nil, fmt.Errorf("query leaguemate overlap owners: %w", err)
	}
	defer rows.Close()

	var owners []map[string]any
	ownerCount := 0
	for rows.Next() {
		var userID string
		var uname, dname *string
		var inMy bool
		var inMyCount, inOtherCount, total int
		var leagues *string
		if scanErr := rows.Scan(&userID, &uname, &dname, &inMy, &inMyCount, &inOtherCount, &total, &leagues); scanErr != nil {
			continue
		}
		ownerCount++
		if limit > 0 && ownerCount > limit && !inMy {
			continue
		}
		owners = append(owners, map[string]any{
			colUserID:                userID,
			"username":               util.StrOrEmpty(uname),
			"display_name":           util.StrOrEmpty(dname),
			"in_my_leagues":          inMy,
			"in_my_leagues_count":    inMyCount,
			"in_other_leagues_count": inOtherCount,
			"total_leagues":          total,
			colLeagues:               util.StrOrEmpty(leagues),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read leaguemate overlap owners: %w", err)
	}
	if owners == nil {
		owners = []map[string]any{}
	}
	return map[string]any{
		colPlayer:     player,
		"owner_owns":  ownerOwns,
		"owner_count": ownerCount,
		"truncated":   len(owners) < ownerCount,
		"owners":      owners,
	}, nil
}

// ManagerProfile returns a leaguemate's leagues, standings and repeated players, and
// the latest dossier about them.
func (s *Service) ManagerProfile(ctx context.Context, username string) (map[string]any, error) {
	handle := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if handle == "" {
		return nil, errUsernameRequired
	}

	var uid string
	var uname, dname *string
	err := s.pool.QueryRow(ctx,
		"SELECT user_id, username, display_name FROM sleeper_user WHERE username = $1 OR display_name = $1 LIMIT 1", handle,
	).Scan(&uid, &uname, &dname)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.pool.QueryRow(ctx,
			"SELECT user_id, username, display_name FROM sleeper_user WHERE username ILIKE $1 OR display_name ILIKE $1 LIMIT 1", handle,
		).Scan(&uid, &uname, &dname)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", errLeaguemateNotFound, handle)
	}
	if err != nil {
		return nil, fmt.Errorf("query leaguemate %q: %w", handle, err)
	}

	leagues, err := s.fetchManagerLeagues(ctx, uid)
	if err != nil {
		return nil, err
	}

	var lgCount, totalWins, totalLosses, totalTies, withStandings *int
	var avgWinPct *float64
	if aggErr := s.pool.QueryRow(ctx, `
		SELECT count(*), sum(wins), sum(losses), sum(ties),
		  count(*) FILTER (WHERE wins IS NOT NULL),
		  avg(wins*1.0/nullif(wins+losses+ties,0))
		FROM league_manager WHERE user_id=$1 AND NOT co_owner
		AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = league_manager.league_id)
	`, uid).Scan(&lgCount, &totalWins, &totalLosses, &totalTies, &withStandings, &avgWinPct); aggErr != nil {
		// best-effort aggregate; nil pointers yield null in response
		lgCount, totalWins, totalLosses, totalTies, withStandings = nil, nil, nil, nil, nil
		avgWinPct = nil
	}
	standings := map[string]any{
		colLeagues:               intPtrVal(lgCount),
		"wins":                   intPtrVal(totalWins),
		"losses":                 intPtrVal(totalLosses),
		"ties":                   intPtrVal(totalTies),
		"leagues_with_standings": intPtrVal(withStandings),
		"avg_win_pct":            floatPtrVal(avgWinPct),
	}

	mostHeld, err := s.fetchMostHeldPlayers(ctx, uid)
	if err != nil {
		return nil, err
	}

	profile := map[string]any{
		"username":     util.StrOrEmpty(uname),
		"display_name": util.StrOrEmpty(dname),
		colUserID:      uid,
		colLeagues:     leagues,
		"standings":    standings,
		"most_held":    mostHeld,
	}
	if err := s.addDossier(ctx, uid, profile); err != nil {
		return nil, err
	}
	return profile, nil
}

// addDossier adds the latest dossier that the assess_leaguemates job wrote about a
// manager and the day it did, if there is one.
func (s *Service) addDossier(ctx context.Context, uid string, profile map[string]any) error {
	var dossier string
	var written time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT dossier, created_at FROM leaguemate_signal
		WHERE user_id = $1 AND dossier <> ''
		ORDER BY snapshot_date DESC LIMIT 1
	`, uid).Scan(&dossier, &written)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query the dossier of %s: %w", uid, err)
	}
	profile["dossier"] = dossier
	profile["dossier_date"] = written.UTC().Format(time.DateOnly)
	return nil
}

// fetchManagerLeagues lists the leagues a user manages, the owner's leagues first.
func (s *Service) fetchManagerLeagues(ctx context.Context, uid string) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT l.name, l.league_id, l.is_owner_league, l.status,
		  l.has_superflex, l.is_best_ball, lm.team_name,
		  lm.wins, lm.losses, lm.ties, lm.roster_id
		FROM league_manager lm JOIN league l ON l.league_id=lm.league_id
		WHERE lm.user_id = $1 AND NOT lm.co_owner
		AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = l.league_id)
		ORDER BY l.is_owner_league DESC, l.name
	`, uid)
	if err != nil {
		return nil, fmt.Errorf("query manager leagues: %w", err)
	}
	defer rows.Close()
	leagues := []map[string]any{}
	for rows.Next() {
		var lName, status, teamName *string
		var leagueID string
		var isOwner, hasSF, isBB *bool
		var wins, losses, ties, rosterID *int
		if scanErr := rows.Scan(&lName, &leagueID, &isOwner, &status, &hasSF, &isBB,
			&teamName, &wins, &losses, &ties, &rosterID); scanErr != nil {
			continue
		}
		leagues = append(leagues, map[string]any{
			colName:           util.StrOrEmpty(lName),
			colLeagueID:       leagueID,
			"is_owner_league": boolPtrVal(isOwner),
			colStatus:         util.StrOrEmpty(status),
			"has_superflex":   boolPtrVal(hasSF),
			"is_best_ball":    boolPtrVal(isBB),
			colTeamName:       util.StrOrEmpty(teamName),
			"wins":            intPtrVal(wins),
			"losses":          intPtrVal(losses),
			"ties":            intPtrVal(ties),
			colRosterID:       intPtrVal(rosterID),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read manager leagues: %w", err)
	}
	return leagues, nil
}

// fetchMostHeldPlayers lists the players a user holds in two or more leagues.
func (s *Service) fetchMostHeldPlayers(ctx context.Context, uid string) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.sleeper_player_id, p.full_name, p.position, p.team, p.injury_status,
		  count(*) AS leagues_owned,
		  count(*) FILTER (WHERE l.is_owner_league) AS in_my_leagues,
		  bool_or(r.slot='starter') AS starting_somewhere
		FROM leaguemate_roster_player r
		JOIN league_manager lm ON lm.league_id=r.league_id AND lm.roster_id=r.roster_id
		JOIN league l ON l.league_id=lm.league_id
		LEFT JOIN player p ON p.sleeper_player_id=r.sleeper_player_id
		WHERE lm.user_id=$1 AND NOT lm.co_owner
		AND NOT EXISTS (SELECT 1 FROM league renewed WHERE renewed.previous_league_id = l.league_id)
		GROUP BY r.sleeper_player_id, p.full_name, p.position, p.team, p.injury_status
		HAVING count(*) >= 2
		ORDER BY leagues_owned DESC, in_my_leagues DESC, p.full_name
		LIMIT 25
	`, uid)
	if err != nil {
		return nil, fmt.Errorf("query manager most-held players: %w", err)
	}
	defer rows.Close()
	mostHeld := []map[string]any{}
	for rows.Next() {
		var pid, fName, pos, team, inj *string
		var leaguesOwned, inMy int
		var starting bool
		if scanErr := rows.Scan(&pid, &fName, &pos, &team, &inj, &leaguesOwned, &inMy, &starting); scanErr != nil {
			continue
		}
		mostHeld = append(mostHeld, map[string]any{
			colPlayerID:          util.StrOrEmpty(pid),
			colName:              util.StrOrEmpty(fName),
			colPosition:          util.StrOrEmpty(pos),
			colTeam:              util.StrOrEmpty(team),
			colInjuryStatus:      util.StrOrEmpty(inj),
			"leagues_owned":      leaguesOwned,
			"in_my_leagues":      inMy,
			"starting_somewhere": starting,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read manager most-held players: %w", err)
	}
	return mostHeld, nil
}

// tradeRow holds one completed trade involving the target player.
type tradeRow struct {
	txnID, lName, leagueID string
	isOwner                bool
	createdAt              *time.Time
	fromR, toR             *int
	teams                  int // rosters taking part in the trade
}

// PlayerTradeValue shows what a player has actually been traded for across tracked leagues.
func (s *Service) PlayerTradeValue(ctx context.Context, playerID string, limit int) ([]map[string]any, error) {
	limit = rowLimit(limit, 12)
	trades, err := s.fetchPlayerTrades(ctx, playerID, limit)
	if err != nil {
		return nil, err
	}
	if len(trades) == 0 {
		return []map[string]any{}, nil
	}

	txnIDs := make([]string, len(trades))
	leagueSet := make(map[string]bool, len(trades))
	for i, t := range trades {
		txnIDs[i] = t.txnID
		leagueSet[t.leagueID] = true
	}
	byTxn, err := s.fetchTradeAssets(ctx, txnIDs)
	if err != nil {
		return nil, err
	}

	leagueIDs := make([]string, 0, len(leagueSet))
	for l := range leagueSet {
		leagueIDs = append(leagueIDs, l)
	}
	mgr, err := s.fetchLeagueManagers(ctx, leagueIDs)
	if err != nil {
		return nil, err
	}
	return buildTradeValueOut(trades, byTxn, mgr, playerID), nil
}

// playerTradesQuery selects the completed trades a player changed teams in. A
// player who was only cut to make room in a trade has no receiving roster and
// no price, so that trade is left out before LIMIT applies.
const playerTradesQuery = `
	SELECT tx.transaction_id, COALESCE(l.name, ''), l.league_id, l.is_owner_league,
	  tx.created_at, a.from_roster_id, a.to_roster_id, cardinality(tx.roster_ids)
	FROM leaguemate_trade_asset a
	JOIN leaguemate_transaction tx ON tx.transaction_id=a.transaction_id
	JOIN league l ON l.league_id=tx.league_id
	WHERE a.sleeper_player_id=$1 AND a.asset_type='player' AND tx.status='complete'
	  AND a.to_roster_id IS NOT NULL
	ORDER BY tx.created_at DESC NULLS LAST LIMIT $2
`

func (s *Service) fetchPlayerTrades(ctx context.Context, playerID string, limit int) ([]tradeRow, error) {
	rows, err := s.pool.Query(ctx, playerTradesQuery, playerID, limit)
	if err != nil {
		return nil, fmt.Errorf("query player trades: %w", err)
	}
	defer rows.Close()
	var trades []tradeRow
	for rows.Next() {
		var t tradeRow
		if scanErr := rows.Scan(&t.txnID, &t.lName, &t.leagueID, &t.isOwner, &t.createdAt, &t.fromR, &t.toR, &t.teams); scanErr != nil {
			continue
		}
		trades = append(trades, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read player trades: %w", err)
	}
	return trades, nil
}

// tradeAsset holds one player or pick moved in a completed trade along with
// its directional roster IDs so buildTradeValueOut can distinguish return
// assets (traded_for) from co-sent assets (packaged_with).
type tradeAsset struct {
	assetType string
	rawPID    string
	fromR     *int
	toR       *int
	fields    map[string]any
}

type tradeSide int

const (
	tradeSideOther tradeSide = iota
	tradeSideTradedFor
	tradeSidePackagedWith
)

func (s *Service) fetchTradeAssets(ctx context.Context, txnIDs []string) (map[string][]tradeAsset, error) {
	aRows, err := s.pool.Query(ctx, `
		SELECT a.transaction_id, a.asset_type, a.sleeper_player_id,
		  p.full_name, p.position, COALESCE(NULLIF(p.team_abbr, ''), p.team, ''),
		  a.pick_season, a.pick_round, a.from_roster_id, a.to_roster_id
		FROM leaguemate_trade_asset a
		LEFT JOIN player p ON p.sleeper_player_id=a.sleeper_player_id
		WHERE a.transaction_id = ANY($1)
	`, txnIDs)
	if err != nil {
		return nil, fmt.Errorf("query trade assets: %w", err)
	}
	defer aRows.Close()
	byTxn := make(map[string][]tradeAsset)
	for aRows.Next() {
		var txnID, assetType string
		var pid, fName, pos, team, pickSeason *string
		var pickRound, fromR, toR *int
		if scanErr := aRows.Scan(&txnID, &assetType, &pid, &fName, &pos, &team, &pickSeason, &pickRound, &fromR, &toR); scanErr != nil {
			continue
		}
		byTxn[txnID] = append(byTxn[txnID], buildTradeAsset(assetType, pid, fName, pos, team, pickSeason, pickRound, fromR, toR))
	}
	if err := aRows.Err(); err != nil {
		return nil, fmt.Errorf("read trade assets: %w", err)
	}
	return byTxn, nil
}

func buildTradeAsset(
	assetType string,
	pid, fName, pos, team, pickSeason *string,
	pickRound, fromR, toR *int,
) tradeAsset {
	var fields map[string]any
	if assetType == colPlayer {
		fields = map[string]any{
			colType:     colPlayer,
			colPlayerID: util.StrOrEmpty(pid),
			colName:     util.StrOrEmpty(fName),
			colPosition: util.StrOrEmpty(pos),
			colTeam:     util.StrOrEmpty(team),
		}
	} else {
		fields = map[string]any{
			colType:  "pick",
			"desc":   fmt.Sprintf("%s R%d", util.StrOrEmpty(pickSeason), intPtrOr(pickRound, 0)),
			"season": util.StrOrEmpty(pickSeason),
			"round":  intPtrOr(pickRound, 0),
		}
	}
	return tradeAsset{
		assetType: assetType,
		rawPID:    util.StrOrEmpty(pid),
		fromR:     fromR,
		toR:       toR,
		fields:    fields,
	}
}

func (s *Service) fetchLeagueManagers(ctx context.Context, leagueIDs []string) (map[string]string, error) {
	mRows, err := s.pool.Query(ctx, `
		SELECT lm.league_id, lm.roster_id, su.username, su.display_name
		FROM league_manager lm JOIN sleeper_user su ON su.user_id=lm.user_id
		WHERE NOT lm.co_owner AND lm.league_id = ANY($1)
	`, leagueIDs)
	if err != nil {
		return nil, fmt.Errorf("query league managers: %w", err)
	}
	defer mRows.Close()
	mgr := make(map[string]string)
	for mRows.Next() {
		var lgID string
		var rosterID int
		var uname, dname *string
		if scanErr := mRows.Scan(&lgID, &rosterID, &uname, &dname); scanErr != nil {
			continue
		}
		name := util.StrOrEmpty(dname)
		if name == "" {
			name = util.StrOrEmpty(uname)
		}
		mgr[lgID+"|"+strconv.Itoa(rosterID)] = name
	}
	if err := mRows.Err(); err != nil {
		return nil, fmt.Errorf("read league managers: %w", err)
	}
	return mgr, nil
}

// classifyTradeAsset determines whether an asset in the same transaction was
// received in return for the target player (traded_for), sent alongside the
// target player (packaged_with), or unrelated (e.g. a waiver drop or another
// leg of a multi-team trade).
func classifyTradeAsset(t *tradeRow, a *tradeAsset) tradeSide {
	if t.fromR != nil {
		if a.toR != nil && *a.toR == *t.fromR {
			return tradeSideTradedFor
		}
		if a.fromR != nil && *a.fromR == *t.fromR && a.toR != nil {
			return tradeSidePackagedWith
		}
		return tradeSideOther
	}
	if t.toR != nil {
		if a.fromR != nil && *a.fromR == *t.toR && a.toR != nil {
			return tradeSideTradedFor
		}
		if a.toR != nil && *a.toR == *t.toR {
			return tradeSidePackagedWith
		}
		return tradeSideOther
	}
	return tradeSideTradedFor
}

func buildTradeValueOut(trades []tradeRow, byTxn map[string][]tradeAsset, mgr map[string]string, playerID string) []map[string]any {
	out := make([]map[string]any, 0, len(trades))
	for i := range trades {
		t := &trades[i]
		tradedFor := []map[string]any{}
		var packagedWith []map[string]any
		assets := byTxn[t.txnID]
		for j := range assets {
			a := &assets[j]
			if a.assetType == colPlayer && a.rawPID == playerID {
				continue
			}
			switch classifyTradeAsset(t, a) {
			case tradeSideTradedFor:
				tradedFor = append(tradedFor, maps.Clone(a.fields))
			case tradeSidePackagedWith:
				packagedWith = append(packagedWith, maps.Clone(a.fields))
			case tradeSideOther:
				// Exclude unrelated 3rd-team legs and waiver drops.
			}
		}
		var fromMgr, toMgr string
		if t.fromR != nil {
			fromMgr = mgr[t.leagueID+"|"+strconv.Itoa(*t.fromR)]
		}
		if t.toR != nil {
			toMgr = mgr[t.leagueID+"|"+strconv.Itoa(*t.toR)]
		}
		tradedAt := ""
		if t.createdAt != nil {
			tradedAt = t.createdAt.UTC().Format(time.RFC3339)
		}
		entry := map[string]any{
			"league":          t.lName,
			"is_owner_league": t.isOwner,
			"traded_at":       tradedAt,
			"from_manager":    fromMgr,
			"to_manager":      toMgr,
			"traded_for":      tradedFor,
		}
		if len(packagedWith) > 0 {
			entry["packaged_with"] = packagedWith
		}
		if t.teams > 2 {
			// The assets above may come from, or go to, a team other than
			// from_manager and to_manager.
			entry["teams"] = t.teams
		}
		out = append(out, entry)
	}
	return out
}

// --- Sleeper API passthrough tools (league/user/draft endpoints) ---

func (s *Service) GetUserInfo(ctx context.Context, usernameOrID string) (sleeper.User, error) {
	return s.sleeper.GetUserInfo(ctx, usernameOrID)
}

// GetUserLeagues returns a user's leagues of a season, the current one if empty.
func (s *Service) GetUserLeagues(ctx context.Context, userID, season string) ([]sleeper.League, error) {
	if season == "" {
		season = s.sleeper.CurrentSeason(ctx)
	}
	return s.sleeper.GetUserLeagues(ctx, userID, season)
}

// GetUserLeagueSummaries returns the user's leagues with only what identifies
// each one and its format. Sleeper's raw object carries every setting and
// scoring key: six leagues weighed 15 KB, mostly keys no answer quotes.
func (s *Service) GetUserLeagueSummaries(ctx context.Context, userID, season string) ([]map[string]any, error) {
	leagues, err := s.GetUserLeagues(ctx, userID, season)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(leagues))
	for i := range leagues {
		out = append(out, leagueSummary(&leagues[i]))
	}
	return out, nil
}

// leagueSummary keeps a league's identity, its format settings and its scoring
// values that define the format. full=true on the tool returns the raw object.
func leagueSummary(l *sleeper.League) map[string]any {
	item := map[string]any{
		"league_id":        string(l.LeagueID),
		"total_rosters":    int(l.TotalRosters),
		"roster_positions": emptyIfNil(l.RosterPositions),
	}
	putFlexString(item, "name", l.Name)
	putFlexString(item, "season", l.Season)
	putFlexString(item, colStatus, l.Status)
	putFlexString(item, "sport", l.Sport)
	putFlexString(item, "season_type", l.SeasonType)
	putFlexString(item, "previous_league_id", l.PreviousLeagueID)
	if settings := l.Settings; settings != nil {
		format := map[string]any{
			colType:              int(settings.Type),
			"num_teams":          int(settings.NumTeams),
			"draft_rounds":       int(settings.DraftRounds),
			"playoff_week_start": int(settings.PlayoffWeekStart),
			"playoff_teams":      int(settings.PlayoffTeams),
			"trade_deadline":     int(settings.TradeDeadline),
			"waiver_type":        int(settings.WaiverType),
			"waiver_budget":      int(settings.WaiverBudget),
			"waiver_bid_min":     int(settings.WaiverBidMin),
			"max_keepers":        int(settings.MaxKeepers),
			"taxi_slots":         int(settings.TaxiSlots),
			"reserve_slots":      int(settings.ReserveSlots),
			"best_ball":          int(settings.BestBall),
		}
		// Older leagues lack some of these, and a 0 would read as a real value.
		maps.DeleteFunc(format, func(key string, _ any) bool { return !settings.Has(key) })
		item["settings"] = format
	}
	scoring := make(map[string]any, len(formatScoringKeys))
	for _, key := range formatScoringKeys {
		if value, ok := l.ScoringSettings[key]; ok {
			scoring[key] = value
		}
	}
	for _, key := range optionalScoringKeys {
		if value, ok := l.ScoringSettings[key].(float64); ok && value != 0 {
			scoring[key] = value
		}
	}
	item["scoring"] = scoring
	return item
}

// formatScoringKeys are the scoring values that every league has and that decide
// how a player is valued. Yardage fractions and defensive scoring are left out.
var formatScoringKeys = [...]string{
	"rec", "bonus_rec_te", "pass_td", "pass_int", "rush_td", "rec_td", "fum_lost",
}

// optionalScoringKeys shift value between positions too: receptions by position
// or by length, first downs, and points per attempt. Most leagues leave them at
// 0, so only a non-zero one is shown.
var optionalScoringKeys = [...]string{
	"bonus_rec_rb", "bonus_rec_wr",
	"rec_0_4", "rec_5_9", "rec_10_19", "rec_20_29", "rec_30_39", "rec_40p",
	"pass_fd", "rush_fd", "rec_fd", "bonus_fd_qb", "bonus_fd_rb", "bonus_fd_wr", "bonus_fd_te",
	"rush_att", "pass_att", "pass_cmp", "pass_inc",
}

// LeagueTransactionSummaries returns one page of a week's transactions, filtered
// by type and without Sleeper's opaque settings/metadata envelopes. limit <= 0
// uses the REST default; a week can hold 100+ rows, so the page tells the total.
func (s *Service) LeagueTransactionSummaries(
	ctx context.Context,
	leagueID string,
	week int,
	txnType string,
	limit, offset int,
) (map[string]any, error) {
	if txnType != "" && !slices.Contains(restTxnTypes, strings.ToLower(txnType)) {
		return nil, fmt.Errorf("%w, got %q", errUnknownTxnType, txnType)
	}
	txns, err := s.GetLeagueTransactions(ctx, leagueID, week)
	if err != nil {
		return nil, err
	}
	limit = min(orDefaultPositive(limit, defaultRestTxnLimit), maxRestTxnLimit)
	offset = pageOffset(offset)
	items := make([]map[string]any, 0, min(len(txns), limit))
	total := 0
	for i := range txns {
		if txnType != "" && !strings.EqualFold(string(txns[i].Type), txnType) {
			continue
		}
		if total >= offset && len(items) < limit {
			items = append(items, transactionSummary(&txns[i]))
		}
		total++
	}
	return page(items, total, offset, limit, "created desc"), nil
}

// transactionSummary keeps who moved and what changed, not the envelope that
// carried it: a waiver's add is the player and the roster, and its note says
// whether the claim failed.
func transactionSummary(txn *sleeper.Transaction) map[string]any {
	item := map[string]any{
		colTransactionID: string(txn.TxnID),
		colType:          string(txn.Type),
		colStatus:        string(txn.Status),
	}
	if creator := string(txn.Creator); creator != "" {
		item["creator"] = creator
	}
	if ids := []int(txn.RosterIDs); len(ids) > 0 {
		item["roster_ids"] = ids
	}
	if len(txn.Adds) > 0 {
		item["adds"] = txn.Adds
	}
	if len(txn.Drops) > 0 {
		item["drops"] = txn.Drops
	}
	if picks := draftPickSummaries(txn.DraftPicks); len(picks) > 0 {
		item["draft_picks"] = picks
	}
	// FAAB that changed hands in a trade. Sleeper sends an empty list if none did.
	if faab, ok := txn.WaiverBudget.([]any); ok && len(faab) > 0 {
		item["waiver_budget"] = faab
	}
	if bid, ok := txn.Settings["waiver_bid"]; ok {
		item["waiver_bid"] = bid
	}
	if note, ok := txn.Metadata["notes"].(string); ok && note != "" {
		item["notes"] = note
	}
	if txn.Created != nil {
		item["created"] = txn.Created
	}
	if txn.StatusUpdated != nil {
		item["status_updated"] = txn.StatusUpdated
	}
	return item
}

// draftPickSummaries keeps the picks a trade moved; the roster ids identify the
// original and the new owner.
func draftPickSummaries(picks []sleeper.TradeDraftPick) []map[string]any {
	out := make([]map[string]any, 0, len(picks))
	for _, pick := range picks {
		out = append(out, map[string]any{
			"season":            string(pick.Season),
			"round":             int(pick.Round),
			colRosterID:         int(pick.RosterID),
			"previous_owner_id": int(pick.PreviousOwnerID),
			"owner_id":          int(pick.OwnerID),
		})
	}
	return out
}

// putFlexString stores an optional Sleeper string field, leaving the key out
// when Sleeper sent null.
func putFlexString(item map[string]any, key string, value *sleeper.FlexString) {
	if value != nil {
		item[key] = string(*value)
	}
}

// emptyIfNil makes a missing list serialize as [] rather than null.
func emptyIfNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func (s *Service) GetLeagueInfo(ctx context.Context, leagueID string) (sleeper.League, error) {
	return s.sleeper.GetLeagueInfo(ctx, leagueID)
}

func (s *Service) GetLeagueRosters(ctx context.Context, leagueID string) ([]sleeper.Roster, error) {
	return s.sleeper.GetLeagueRosters(ctx, leagueID)
}

func (s *Service) GetLeagueUsers(ctx context.Context, leagueID string) ([]sleeper.User, error) {
	return s.sleeper.GetLeagueUsers(ctx, leagueID)
}

// GetLeagueMatchups returns the matchups of a league in a week. The points of each
// player are left out: GetLineup returns them with the names.
func (s *Service) GetLeagueMatchups(ctx context.Context, leagueID string, week int) ([]sleeper.Matchup, error) {
	matchups, err := s.sleeper.GetLeagueMatchups(ctx, leagueID, week)
	for i := range matchups {
		matchups[i].PlayersPoints = nil
	}
	return matchups, err
}

func (s *Service) GetLeagueTransactions(ctx context.Context, leagueID string, week int) ([]sleeper.Transaction, error) {
	return s.sleeper.GetLeagueTransactions(ctx, leagueID, week)
}

func (s *Service) GetLeagueDrafts(ctx context.Context, leagueID string) ([]sleeper.Draft, error) {
	return s.sleeper.GetLeagueDrafts(ctx, leagueID)
}

func (s *Service) GetLeagueTradedPicks(ctx context.Context, leagueID string) ([]sleeper.TradedPick, error) {
	return s.sleeper.GetLeagueTradedPicks(ctx, leagueID)
}

// --- helpers ---

func boolPtrVal(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

func intPtrVal(i *int) any {
	if i == nil {
		return nil
	}
	return *i
}

func intPtrOr(i *int, def int) int {
	if i == nil {
		return def
	}
	return *i
}

func floatPtrVal(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}
