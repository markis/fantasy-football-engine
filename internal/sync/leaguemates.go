package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

var errUserIDRequired = errors.New("sleeper user id is required")

const (
	defaultMaxDiscoveredLeagues = 15
	maxOtherLeaguesPerManager   = 3

	// statusPartial marks a run that could not sync everything it tried to.
	statusPartial = "partial"
)

type sqlExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type sqlTx interface {
	sqlExecer
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type leaguemateDB interface {
	sqlExecer
	Begin(ctx context.Context) (sqlTx, error)
}

type pgPoolAdapter struct {
	pool *db.Pool
}

func (p pgPoolAdapter) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := p.pool.Exec(ctx, sql, args...)
	if err != nil {
		return tag, fmt.Errorf("pgx exec: %w", err)
	}
	return tag, nil
}

func (p pgPoolAdapter) Begin(ctx context.Context) (sqlTx, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("pgx begin: %w", err)
	}
	return pgTxAdapter{tx: tx}, nil
}

type pgTxAdapter struct {
	tx pgx.Tx
}

func (t pgTxAdapter) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.tx.Exec(ctx, sql, args...)
	if err != nil {
		return tag, fmt.Errorf("pgx tx exec: %w", err)
	}
	return tag, nil
}

func (t pgTxAdapter) Commit(ctx context.Context) error {
	if err := t.tx.Commit(ctx); err != nil {
		return fmt.Errorf("pgx tx commit: %w", err)
	}
	return nil
}

func (t pgTxAdapter) Rollback(ctx context.Context) error {
	if err := t.tx.Rollback(ctx); err != nil {
		return fmt.Errorf("pgx tx rollback: %w", err)
	}
	return nil
}

// LeaguemateSyncer builds the 1-hop manager graph from Sleeper.
type LeaguemateSyncer struct {
	db      leaguemateDB
	sleeper *sleeper.Client
	userID  string
}

// NewLeaguemateSyncer creates a new leaguemate syncer.
func NewLeaguemateSyncer(pool *db.Pool, sleeperClient *sleeper.Client) *LeaguemateSyncer {
	return newLeaguemateSyncerWithDB(pgPoolAdapter{pool: pool}, sleeperClient)
}

func newLeaguemateSyncerWithDB(store leaguemateDB, sleeperClient *sleeper.Client) *LeaguemateSyncer {
	return &LeaguemateSyncer{db: store, sleeper: sleeperClient}
}

// SetUserID sets the Sleeper user whose leagues are synced.
func (s *LeaguemateSyncer) SetUserID(userID string) {
	s.userID = userID
}

// LeaguemateSyncResult is the result of a leaguemate sync. LeaguesSeen counts
// the leagues whose snapshot was stored; Status is "partial" when a league, or
// the list of a leaguemate's leagues, could not be synced.
type LeaguemateSyncResult struct {
	ManagersSeen int    `json:"managersSeen"`
	LeaguesSeen  int    `json:"leaguesSeen"`
	RosterRows   int    `json:"rosterRows"`
	Status       string `json:"status"`
}

// record adds the outcome of one league to the result.
func (r *LeaguemateSyncResult) record(rosterRows int, stored bool) {
	if !stored {
		r.Status = statusPartial
		return
	}
	r.LeaguesSeen++
	r.RosterRows += rosterRows
}

type rosterStandings struct {
	wins   *int
	losses *int
	ties   *int
	fpts   *float32
}

type leagueManagerRow struct {
	leagueID string
	userID   string
	rosterID int
	teamName string
	coOwner  bool
	isOwner  bool
	wins     *int
	losses   *int
	ties     *int
	fpts     *float32

	ownerRoster bool // the configured owner owns or co-owns this roster; not persisted
}

type rosterPlayerRow struct {
	leagueID        string
	rosterID        int
	sleeperPlayerID string
	slot            string
}

// Sync builds the 1-hop manager graph for season (defaulting to Sleeper's
// current season). All of the owner's own leagues are always synced first so
// 1-hop discoveries can never truncate or misclassify the owner's leagues;
// maxLeagues (default 15) caps the total number of additional 1-hop leagues
// discovered across the owner's leaguemates (with at most
// maxOtherLeaguesPerManager newly discovered leagues per manager). A league
// that fails to sync keeps its previous snapshot and is only logged; Sync
// returns an error if the owner's leagues cannot be listed, no league could be
// stored or ctx ends.
func (s *LeaguemateSyncer) Sync(ctx context.Context, maxLeagues int, season string) (*LeaguemateSyncResult, error) {
	if s.userID == "" {
		return nil, errUserIDRequired
	}
	if season == "" {
		season = s.sleeper.CurrentSeason(ctx)
	}
	if maxLeagues <= 0 {
		maxLeagues = defaultMaxDiscoveredLeagues
	}
	result := &LeaguemateSyncResult{Status: "ok"}

	ownerLeagues, err := s.sleeper.GetUserLeagues(ctx, s.userID, season)
	if err != nil {
		return nil, fmt.Errorf("get leagues of user %s: %w", s.userID, err)
	}
	if len(ownerLeagues) == 0 {
		// Normal in a new season until its leagues exist, but a wrong id looks the same.
		slog.Warn("the user has no leagues in this season", "user", s.userID, "season", season)
	}

	seenLeagues := make(map[string]bool, len(ownerLeagues))
	seenManagers := make(map[string]bool)

	// Pass 1: sync all of the owner's own leagues unconditionally.
	directManagers := s.syncOwnerLeagues(ctx, ownerLeagues, seenLeagues, seenManagers, result)

	// Pass 2: discover 1-hop leagues via the owner's direct leaguemates,
	// capped at maxLeagues newly discovered leagues overall.
	discovered := 0
	for _, ownerID := range directManagers {
		if discovered >= maxLeagues || ctx.Err() != nil {
			break
		}
		discovered += s.syncOtherManagerLeagues(ctx, ownerID, season, maxLeagues-discovered, seenLeagues, seenManagers, result)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("leaguemate sync stopped after %d leagues: %w", result.LeaguesSeen, err)
	}

	result.ManagersSeen = len(seenManagers)
	slog.Info("leaguemate sync complete", "status", result.Status,
		"managers", result.ManagersSeen, "leagues", result.LeaguesSeen, "rosters", result.RosterRows)
	return result, checkStored("store leagues", len(seenLeagues), result.LeaguesSeen)
}

func (s *LeaguemateSyncer) syncOwnerLeagues(
	ctx context.Context,
	ownerLeagues []sleeper.League,
	seenLeagues, seenManagers map[string]bool,
	result *LeaguemateSyncResult,
) []string {
	directSeen := make(map[string]bool)
	var directManagers []string
	for i := range ownerLeagues {
		if ctx.Err() != nil {
			break
		}
		lg := &ownerLeagues[i]
		leagueID := string(lg.LeagueID)
		if leagueID == "" || seenLeagues[leagueID] {
			continue
		}
		seenLeagues[leagueID] = true

		managers, rows, stored := s.syncLeague(ctx, lg, true, "")
		result.record(rows, stored)
		for j := range managers {
			m := &managers[j]
			seenManagers[m.userID] = true
			// A co-owner of the owner's own roster is a partner, not a leaguemate.
			if !m.ownerRoster && !directSeen[m.userID] {
				directSeen[m.userID] = true
				directManagers = append(directManagers, m.userID)
			}
		}
	}
	return directManagers
}

// syncLeague upserts one league and atomically replaces its managers and
// roster players from Sleeper. It returns the managers present on its rosters,
// the number of roster player rows committed, and whether the snapshot was
// stored.
func (s *LeaguemateSyncer) syncLeague(
	ctx context.Context,
	lg *sleeper.League,
	isOwner bool,
	discoveredVia string,
) ([]leagueManagerRow, int, bool) {
	leagueID := string(lg.LeagueID)
	if err := s.upsertLeague(ctx, lg, isOwner, discoveredVia); err != nil {
		slog.Warn("upsert league", "id", leagueID, "err", err)
		return nil, 0, false
	}

	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		slog.Warn("get rosters", "league", leagueID, "err", err)
		return nil, 0, false
	}
	users, err := s.sleeper.GetLeagueUsers(ctx, leagueID)
	if err != nil {
		slog.Warn("get users", "league", leagueID, "err", err)
		return nil, 0, false
	}

	userMap := s.buildUserMap(ctx, users)
	managers, players := buildLeagueSnapshot(leagueID, s.userID, rosters, userMap)
	// Every league has users and managed rosters, so a 200 without them (a null
	// or empty body) is a bad response. Storing it would wipe the league.
	if len(userMap) == 0 || len(managers) == 0 {
		slog.Warn("empty league response, keeping previous snapshot",
			"league", leagueID, "users", len(userMap), "managers", len(managers))
		return nil, 0, false
	}

	// Ensure every manager (including co-owners omitted from /users) has a
	// sleeper_user row before replacing league_manager (FK constraint).
	ensured := make(map[string]bool, len(managers))
	for i := range managers {
		m := &managers[i]
		if ensured[m.userID] {
			continue
		}
		ensured[m.userID] = true
		if userMap[m.userID] == nil {
			s.upsertSleeperUser(ctx, m.userID, nil, m.isOwner)
		}
	}

	rows, err := s.replaceLeagueSnapshot(ctx, leagueID, managers, players)
	if err != nil {
		slog.Warn("replace league snapshot", "league", leagueID, "err", err)
		return managers, 0, false
	}
	return managers, rows, true
}

// buildUserMap indexes league users by user_id and upserts each as a
// sleeper_user, skipping entries with empty user_id.
func (s *LeaguemateSyncer) buildUserMap(ctx context.Context, users []sleeper.User) map[string]*sleeper.User {
	userMap := make(map[string]*sleeper.User, len(users))
	for i := range users {
		u := &users[i]
		uid := util.StrOrEmpty(u.UserID.Ptr())
		if uid == "" || uid == nilStr {
			continue
		}
		userMap[uid] = u
		s.upsertSleeperUser(ctx, uid, u, uid == s.userID)
	}
	return userMap
}

// buildLeagueSnapshot projects Sleeper rosters and league users into the exact
// league_manager and leaguemate_roster_player rows to persist for a league.
func buildLeagueSnapshot(
	leagueID, ownerUserID string,
	rosters []sleeper.Roster,
	userMap map[string]*sleeper.User,
) ([]leagueManagerRow, []rosterPlayerRow) {
	managers := make([]leagueManagerRow, 0, len(rosters))
	var players []rosterPlayerRow

	for i := range rosters {
		roster := &rosters[i]
		ownerID := util.StrOrEmpty(roster.OwnerID.Ptr())
		if ownerID == nilStr {
			ownerID = ""
		}
		coOwners := rosterCoOwnerIDs(roster, ownerID)
		rid := int(roster.RosterID)
		// A team without a manager still holds its players.
		players = appendRosterPlayers(players, leagueID, rid, roster)
		if ownerID == "" && len(coOwners) == 0 {
			continue
		}

		ownerRoster := ownerID == ownerUserID || contains(coOwners, ownerUserID)
		standings := extractRosterStandings(roster.Settings)
		ownerTeam := teamNameFor(userMap[ownerID], roster)

		if ownerID != "" {
			managers = append(managers, leagueManagerRow{
				leagueID: leagueID,
				userID:   ownerID,
				rosterID: rid,
				teamName: ownerTeam,
				coOwner:  false,
				isOwner:  ownerID == ownerUserID,
				wins:     standings.wins,
				losses:   standings.losses,
				ties:     standings.ties,
				fpts:     standings.fpts,

				ownerRoster: ownerRoster,
			})
		}

		for _, coID := range coOwners {
			coTeam := teamNameFor(userMap[coID], roster)
			if coTeam == "" {
				coTeam = ownerTeam
			}
			managers = append(managers, leagueManagerRow{
				leagueID: leagueID,
				userID:   coID,
				rosterID: rid,
				teamName: coTeam,
				coOwner:  true,
				isOwner:  coID == ownerUserID,
				wins:     standings.wins,
				losses:   standings.losses,
				ties:     standings.ties,
				fpts:     standings.fpts,

				ownerRoster: ownerRoster,
			})
		}
	}
	return managers, players
}

func appendRosterPlayers(dst []rosterPlayerRow, leagueID string, rosterID int, roster *sleeper.Roster) []rosterPlayerRow {
	starters := []string(roster.Starters)
	taxi := []string(roster.Taxi)
	reserve := []string(roster.Reserve)
	seen := make(map[string]bool, len(roster.Players))
	for _, pid := range roster.Players {
		if pid == "" || pid == nilStr || seen[pid] {
			continue
		}
		seen[pid] = true
		dst = append(dst, rosterPlayerRow{
			leagueID:        leagueID,
			rosterID:        rosterID,
			sleeperPlayerID: pid,
			slot:            rosterSlot(pid, starters, taxi, reserve),
		})
	}
	return dst
}

// rosterCoOwnerIDs returns deduplicated, non-empty co-owner user IDs for a
// roster, combining Sleeper's co_owners slice and co_owner_id scalar while
// excluding the primary ownerID.
func rosterCoOwnerIDs(roster *sleeper.Roster, ownerID string) []string {
	var out []string
	seen := make(map[string]bool)
	if ownerID != "" {
		seen[ownerID] = true
	}
	for _, id := range roster.CoOwners {
		if id == "" || id == nilStr || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if id := util.StrOrEmpty(roster.CoOwnerID.Ptr()); id != "" && id != nilStr && !seen[id] {
		out = append(out, id)
	}
	return out
}

// extractRosterStandings extracts wins, losses, ties, and fpts (combining
// Sleeper's integer fpts and hundredths fpts_decimal) from roster.Settings.
func extractRosterStandings(settings map[string]any) rosterStandings {
	if len(settings) == 0 {
		return rosterStandings{}
	}
	st := rosterStandings{
		wins:   toInt(settings["wins"]),
		losses: toInt(settings["losses"]),
		ties:   toInt(settings["ties"]),
	}
	if base := toFloat64(settings["fpts"]); base != nil {
		total := *base
		if dec := toFloat64(settings["fpts_decimal"]); dec != nil {
			total += *dec / 100.0
		}
		v := float32(total)
		st.fpts = &v
	}
	return st
}

func toFloat64(v any) *float64 {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case float64:
		f := val
		return &f
	case float32:
		f := float64(val)
		return &f
	case int:
		f := float64(val)
		return &f
	case int64:
		f := float64(val)
		return &f
	case json.Number:
		if f, err := val.Float64(); err == nil {
			return &f
		}
		return nil
	case string:
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			return &f
		}
		return nil
	default:
		return nil
	}
}

func teamNameFor(user *sleeper.User, roster *sleeper.Roster) string {
	if user != nil {
		if name := mapString(user.Metadata, "team_name"); name != "" {
			return name
		}
	}
	if roster != nil {
		return mapString(roster.Metadata, "team_name")
	}
	return ""
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s := stripNUL(fmt.Sprint(v))
	if s == nilStr {
		return ""
	}
	return s
}

// stripNUL removes NUL characters, which JSON can carry but Postgres text
// rejects, from a name typed in by a Sleeper user. One rejected name would roll
// back its whole league on every run.
func stripNUL(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

// rosterSlot classifies a player id into starter/taxi/reserve/bench.
func rosterSlot(pid string, starters, taxi, reserve []string) string {
	switch {
	case contains(starters, pid):
		return "starter"
	case contains(taxi, pid):
		return "taxi"
	case contains(reserve, pid):
		return "reserve"
	default:
		return "bench"
	}
}

// replaceLeagueSnapshot atomically replaces league_manager and
// leaguemate_roster_player rows for one league inside a single transaction so
// departed owners and dropped/traded players never linger.
func (s *LeaguemateSyncer) replaceLeagueSnapshot(
	ctx context.Context,
	leagueID string,
	managers []leagueManagerRow,
	players []rosterPlayerRow,
) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin league snapshot tx: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		// A failed commit has already closed the transaction.
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.Warn("rollback league snapshot tx", "league", leagueID, "err", rbErr)
		}
	}()

	if _, err := tx.Exec(ctx, "DELETE FROM league_manager WHERE league_id = $1", leagueID); err != nil {
		return 0, fmt.Errorf("delete league managers %s: %w", leagueID, err)
	}
	for i := range managers {
		if err := upsertLeagueManager(ctx, tx, &managers[i]); err != nil {
			return 0, err
		}
	}

	if _, err := tx.Exec(ctx, "DELETE FROM leaguemate_roster_player WHERE league_id = $1", leagueID); err != nil {
		return 0, fmt.Errorf("delete roster players %s: %w", leagueID, err)
	}
	for _, p := range players {
		if _, err := tx.Exec(ctx, `
			INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id, slot, snapshot_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (league_id, roster_id, sleeper_player_id) DO UPDATE SET
				slot = EXCLUDED.slot,
				snapshot_at = now()
		`, p.leagueID, p.rosterID, p.sleeperPlayerID, p.slot); err != nil {
			return 0, fmt.Errorf("insert roster player %s/%d/%s: %w", p.leagueID, p.rosterID, p.sleeperPlayerID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit league snapshot tx %s: %w", leagueID, err)
	}
	committed = true
	return len(players), nil
}

func upsertLeagueManager(ctx context.Context, execer sqlExecer, m *leagueManagerRow) error {
	if _, err := execer.Exec(ctx, `
		INSERT INTO league_manager (
			league_id, user_id, roster_id, team_name, co_owner, is_owner,
			wins, losses, ties, fpts, last_synced_at
		)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, now())
		ON CONFLICT (league_id, roster_id, user_id) DO UPDATE SET
			team_name = EXCLUDED.team_name,
			co_owner = EXCLUDED.co_owner,
			is_owner = EXCLUDED.is_owner,
			wins = EXCLUDED.wins,
			losses = EXCLUDED.losses,
			ties = EXCLUDED.ties,
			fpts = EXCLUDED.fpts,
			last_synced_at = now()
	`, m.leagueID, m.userID, m.rosterID, m.teamName, m.coOwner, m.isOwner,
		m.wins, m.losses, m.ties, m.fpts); err != nil {
		return fmt.Errorf("upsert league_manager %s/%d/%s: %w", m.leagueID, m.rosterID, m.userID, err)
	}
	return nil
}

func (s *LeaguemateSyncer) upsertLeague(ctx context.Context, lg *sleeper.League, isOwner bool, discoveredVia string) error {
	leagueID := string(lg.LeagueID)
	rosterPositions, err := json.Marshal(lg.RosterPositions)
	if err != nil {
		slog.Warn("failed to marshal roster positions", "league_id", leagueID, "err", err)
		rosterPositions = []byte("null")
	}
	settings, err2 := json.Marshal(lg.Settings)
	if err2 != nil {
		slog.Warn("failed to marshal league settings", "league_id", leagueID, "err", err2)
		settings = []byte("null")
	}
	name := lg.Name.Ptr()
	if name != nil {
		*name = stripNUL(*name)
	}
	var leagueType *int
	if lg.Settings != nil && lg.Settings.Has("type") {
		n := int(lg.Settings.Type)
		leagueType = &n
	}

	if _, err := s.db.Exec(ctx, `
		INSERT INTO league (league_id, name, season, sport, status, num_teams,
			has_superflex, is_best_ball, league_type, roster_positions, settings,
			previous_league_id, is_owner_league, discovered_via_user_id, last_synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, now())
		ON CONFLICT (league_id) DO UPDATE SET
			name = COALESCE(EXCLUDED.name, league.name),
			season = EXCLUDED.season, status = EXCLUDED.status,
			num_teams = EXCLUDED.num_teams, has_superflex = EXCLUDED.has_superflex,
			is_best_ball = EXCLUDED.is_best_ball, league_type = EXCLUDED.league_type,
			roster_positions = EXCLUDED.roster_positions, settings = EXCLUDED.settings,
			is_owner_league = league.is_owner_league OR EXCLUDED.is_owner_league,
			last_synced_at = now()
	`, leagueID, name, lg.Season.Ptr(), "nfl", lg.Status.Ptr(), int(lg.TotalRosters),
		hasSuperflex(lg), isBestBall(lg), leagueType,
		rosterPositions, settings, lg.PreviousLeagueID.Ptr(),
		isOwner, nilIfEmpty(discoveredVia)); err != nil {
		return fmt.Errorf("upsert league %s: %w", leagueID, err)
	}
	return nil
}

func (s *LeaguemateSyncer) upsertSleeperUser(ctx context.Context, userID string, user *sleeper.User, isOwner bool) {
	if userID == "" || userID == nilStr {
		return
	}
	var username, displayName, avatar string
	if user != nil {
		username = stripNUL(util.StrOrEmpty(user.Username.Ptr()))
		displayName = stripNUL(util.StrOrEmpty(user.DisplayName.Ptr()))
		avatar = stripNUL(util.StrOrEmpty(user.Avatar.Ptr()))
	}

	_, err := s.db.Exec(ctx, `
		INSERT INTO sleeper_user (user_id, username, display_name, avatar, is_owner, last_synced_at)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), NULLIF($4, ''), $5, now())
		ON CONFLICT (user_id) DO UPDATE SET
			username = COALESCE(NULLIF(EXCLUDED.username, ''), sleeper_user.username),
			display_name = COALESCE(NULLIF(EXCLUDED.display_name, ''), sleeper_user.display_name),
			avatar = COALESCE(NULLIF(EXCLUDED.avatar, ''), sleeper_user.avatar),
			is_owner = sleeper_user.is_owner OR EXCLUDED.is_owner,
			last_synced_at = now()
	`, userID, username, displayName, avatar, isOwner)
	if err != nil {
		slog.Warn("upsert sleeper_user", "id", userID, "err", err)
	}
}

func hasSuperflex(lg *sleeper.League) bool {
	for _, v := range lg.RosterPositions {
		if strings.EqualFold(v, "SUPER_FLEX") {
			return true
		}
	}
	return false
}

func isBestBall(lg *sleeper.League) bool {
	if lg.Settings == nil {
		return false
	}
	return lg.Settings.BestBall == 1
}

func contains(arr []string, s string) bool {
	return slices.Contains(arr, s)
}

func nilIfEmpty(s string) any {
	if s == "" || s == nilStr {
		return nil
	}
	return s
}

// syncOtherManagerLeagues syncs up to min(maxOtherLeaguesPerManager, remaining)
// newly discovered leagues for one direct leaguemate, recording each in result.
// It returns the number of leagues tried. A failed league uses up its slot, so
// an outage cannot make the sync work through every league of every leaguemate.
func (s *LeaguemateSyncer) syncOtherManagerLeagues(
	ctx context.Context,
	ownerID, season string,
	remaining int,
	seenLeagues, seenManagers map[string]bool,
	result *LeaguemateSyncResult,
) int {
	if remaining <= 0 {
		return 0
	}
	otherLeagues, err := s.sleeper.GetUserLeagues(ctx, ownerID, season)
	if err != nil {
		slog.Warn("get other leagues", "user", ownerID, "err", err)
		result.Status = statusPartial
		return 0
	}
	limit := min(maxOtherLeaguesPerManager, remaining)
	discovered := 0
	for i := range otherLeagues {
		if discovered >= limit {
			break
		}
		ol := &otherLeagues[i]
		olID := string(ol.LeagueID)
		if olID == "" || seenLeagues[olID] {
			continue
		}
		seenLeagues[olID] = true
		discovered++

		managers, rows, stored := s.syncLeague(ctx, ol, false, ownerID)
		result.record(rows, stored)
		for j := range managers {
			seenManagers[managers[j].userID] = true
		}
	}
	return discovered
}
