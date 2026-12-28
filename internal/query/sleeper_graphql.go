package query

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// The Sleeper GraphQL tools back onto the GraphQL client in internal/sleeper.
// This file holds their service layer: filling omitted arguments from the
// sport's current state, trimming the responses to what an agent reads, and
// guarding the add/drop mutation. The waiver claims are in waiver_claims.go, the
// trade offers in trade_offers.go.

var (
	errGraphQLNotConfigured = errors.New("sleeper GraphQL client is not configured")
	errGraphQLLeagueID      = errors.New("league_id is required")
	errGraphQLPlayerID      = errors.New("player_id is required")
	errGraphQLWeek          = errors.New("week is required: this season and season type have no current week")
	errGraphQLCategory      = errors.New("category must be stat (results) or proj (projections)")
	errGraphQLSeasonType    = errors.New("season_type must be pre, regular or post")
	errConfirmRequired      = errors.New("confirm must be true to create a transaction")
	errTransactionEmpty     = errors.New("a transaction needs at least one add or one drop")
	errTransactionOverlap   = errors.New("a player cannot be both added and dropped")
	errTransactionPlayerID  = errors.New("adds and drops take Sleeper player ids, not names")
	errTransactionType      = errors.New("unsupported transaction type: only free_agent is allowed")
	errTransactionRoster    = errors.New("roster_id does not match the authenticated account's roster")

	errTransactionNotConfirmed = errors.New("transaction not confirmed: check the league's transactions before retrying")
)

const (
	sportNFL          = "nfl"
	seasonTypeRegular = "regular"
	seasonTypePost    = "post"
	statCategory      = "stat"
	txnTypeFreeAgent  = "free_agent"

	defaultStatLimit = 10
	maxStatLimit     = 100
	defaultTxnLimit  = 50
	maxTxnLimit      = 500
	// The REST transaction endpoint has no limit of its own: a Week 1 sweep
	// came back as 111 rows (89 KB) with every failed waiver claim. The tool
	// returns ten by default; a caller who wants the sweep raises the limit.
	defaultRestTxnLimit = 10
	maxRestTxnLimit     = 500
)

var playerNumber = regexp.MustCompile(`^[1-9]\d*$`)

// SetSleeperGraphQL wires the client behind the Sleeper GraphQL tools.
func (s *Service) SetSleeperGraphQL(gql *sleeper.GraphQLClient) {
	s.gql = gql
}

// TransactionRequest is one add/drop transaction for CreateLeagueTransaction.
type TransactionRequest struct {
	LeagueID string
	Type     string // "free_agent" when empty; only "free_agent" is permitted
	Adds     []string
	Drops    []string
	RosterID int  // optional; if non-zero must match the roster that MyRosterID finds
	Confirm  bool // must be true
}

// MyLeagues lists every Sleeper league of the configured account.
func (s *Service) MyLeagues(ctx context.Context) ([]sleeper.League, error) {
	client, err := s.graphqlClient(true)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	leagues, err := client.MyLeagues(ctx)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	return leagues, nil
}

// LeagueTransactions lists a league's transactions. It needs the account
// token; the REST-backed GetLeagueTransactions needs none but covers a single week.
func (s *Service) LeagueTransactions(
	ctx context.Context,
	leagueID string,
	opts sleeper.TransactionOptions,
) ([]sleeper.Transaction, error) {
	if leagueID == "" {
		return nil, errGraphQLLeagueID
	}
	client, err := s.graphqlClient(true)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultTxnLimit
	}
	opts.Limit = min(opts.Limit, maxTxnLimit)
	txns, err := client.LeagueTransactions(ctx, leagueID, opts)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	return txns, nil
}

// PlayerStats returns one player's season totals, or the game rows of one
// week when StatQuery.Week is set.
func (s *Service) PlayerStats(ctx context.Context, playerID string, q *sleeper.StatQuery) ([]map[string]any, error) {
	if playerID == "" {
		return nil, errGraphQLPlayerID
	}
	client, err := s.graphqlClient(false)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	if defErr := fillStatDefaults(ctx, client, q, false); defErr != nil {
		return nil, defErr
	}
	rows, err := client.PlayerStats(ctx, playerID, q)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	return statViews(rows, q, nil), nil
}

// SeasonStats returns season totals for a season's players, best first. With
// allStats false each row keeps only the headline stat columns.
func (s *Service) SeasonStats(ctx context.Context, q *sleeper.StatQuery, allStats bool) ([]map[string]any, error) {
	client, err := s.graphqlClient(false)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	if defErr := fillStatDefaults(ctx, client, q, false); defErr != nil {
		return nil, defErr
	}
	rows, err := client.SeasonStats(ctx, q)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	return statViews(rows, q, quotedColumns(q, allStats)), nil
}

// WeeklyStats returns the game rows of one week across the league, best first.
// With allStats false each row keeps only the headline stat columns.
func (s *Service) WeeklyStats(ctx context.Context, q *sleeper.StatQuery, allStats bool) ([]map[string]any, error) {
	client, err := s.graphqlClient(false)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	if defErr := fillStatDefaults(ctx, client, q, true); defErr != nil {
		return nil, defErr
	}
	if q.Week <= 0 {
		return nil, errGraphQLWeek
	}
	rows, err := client.WeeklyStats(ctx, q)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	return statViews(rows, q, quotedColumns(q, allStats)), nil
}

// Scores returns the games of a week, or one game when gameID is set.
func (s *Service) Scores(
	ctx context.Context,
	sport, season, seasonType string,
	week int,
	gameID string,
) ([]map[string]any, error) {
	client, err := s.graphqlClient(false)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	sport = orDefault(sport, sportNFL)
	when, err := resolveSeason(ctx, client, sport, seasonWeek{season, seasonType, week}, gameID == "")
	if err != nil {
		return nil, err
	}
	if gameID == "" && when.week <= 0 {
		return nil, errGraphQLWeek
	}
	rows, err := client.Scores(ctx, sport, when.season, orDefault(when.seasonType, seasonTypeRegular), when.week, gameID)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	games := make([]map[string]any, 0, len(rows))
	for i := range rows {
		games = append(games, scoreView(&rows[i]))
	}
	return games, nil
}

// CreateLeagueTransaction adds and drops players on the roster that the
// authenticated account owns, or else co-manages, through Sleeper's "Add / Drop
// Player" mutation. It takes effect at once on a real league. Only "free_agent"
// transactions are allowed, and the target roster is always resolved via
// MyRosterID so a caller cannot mutate a team that the account does not manage
// (even as commissioner).
func (s *Service) CreateLeagueTransaction(ctx context.Context, req *TransactionRequest) (sleeper.Transaction, error) {
	txnType, adds, drops, err := validateTransactionRequest(req)
	if err != nil {
		return sleeper.Transaction{}, err
	}
	client, err := s.graphqlClient(true)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	rosterID, err := client.MyRosterID(ctx, req.LeagueID)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	if req.RosterID != 0 && req.RosterID != rosterID {
		return sleeper.Transaction{}, fmt.Errorf(
			"%w: requested %d, own roster is %d", errTransactionRoster, req.RosterID, rosterID,
		)
	}
	slog.Info("sleeper: creating transaction",
		"league_id", req.LeagueID, "type", txnType, "roster_id", rosterID, "adds", adds, "drops", drops)
	return s.confirmTransaction(req.LeagueID, func() (sleeper.Transaction, error) {
		return client.CreateLeagueTransaction(
			ctx, req.LeagueID, txnType, rosterMap(adds, rosterID), rosterMap(drops, rosterID))
	})
}

// confirmTransaction runs a mutation once and returns the transaction that Sleeper
// answers with. Anything else is an error that tells the caller to look before trying again.
func (s *Service) confirmTransaction(
	leagueID string,
	mutate func() (sleeper.Transaction, error),
) (sleeper.Transaction, error) {
	txn, err := mutate()
	// Drop the league's cached data after an error too: when the response was
	// lost, Sleeper may still have made the move.
	if s.sleeper != nil {
		s.sleeper.InvalidateLeague(leagueID)
	}
	if err != nil {
		// Sleeper may have applied it all the same, for example when only the
		// reply was lost.
		slog.Warn("sleeper: transaction not confirmed", "league_id", leagueID, "err", err)
		return sleeper.Transaction{}, fmt.Errorf("%w: %w", errTransactionNotConfirmed, withGraphQLErrorHint(err))
	}
	if txn.TxnID == "" {
		slog.Warn("sleeper: transaction not confirmed: reply holds no transaction", "league_id", leagueID)
		return sleeper.Transaction{}, errTransactionNotConfirmed
	}
	slog.Info("sleeper: transaction confirmed",
		"league_id", leagueID, "transaction_id", txn.TxnID, "type", txn.Type, "status", txn.Status)
	return txn, nil
}

// validateTransactionRequest checks the static preconditions of a transaction
// before any Sleeper API call is made.
func validateTransactionRequest(req *TransactionRequest) (string, []string, []string, error) {
	if req == nil || !req.Confirm {
		return "", nil, nil, errConfirmRequired
	}
	if req.LeagueID == "" {
		return "", nil, nil, errGraphQLLeagueID
	}
	txnType := orDefault(strings.TrimSpace(req.Type), txnTypeFreeAgent)
	if !isAllowedTransactionType(txnType) {
		return "", nil, nil, fmt.Errorf("%w: %q", errTransactionType, txnType)
	}
	adds := uniqueTrimmed(req.Adds)
	drops := uniqueTrimmed(req.Drops)
	if len(adds) == 0 && len(drops) == 0 {
		return "", nil, nil, errTransactionEmpty
	}
	// Going on without a player that has no usable id would turn an add/drop into a
	// bare drop.
	for _, pid := range slices.Concat(adds, drops) {
		if !isPlayerID(pid) {
			return "", nil, nil, fmt.Errorf("%w: %q", errTransactionPlayerID, pid)
		}
	}
	for _, pid := range drops {
		if slices.Contains(adds, pid) {
			return "", nil, nil, fmt.Errorf("%w: %s", errTransactionOverlap, pid)
		}
	}
	return txnType, adds, drops, nil
}

// isPlayerID reports whether id can be a player at Sleeper. A player has a number, and the
// defense of a team its abbreviation, such as SEA.
func isPlayerID(id string) bool {
	_, isTeam := models.NFLTeams[id]
	return isTeam || playerNumber.MatchString(id)
}

// isAllowedTransactionType enforces the transaction type allowlist so callers
// cannot escalate into commissioner, waiver, or trade mutations.
func isAllowedTransactionType(txnType string) bool {
	switch txnType {
	case txnTypeFreeAgent:
		return true
	default:
		return false
	}
}

// graphqlClient returns the GraphQL client. accountScoped asks for one that
// holds a session token.
func (s *Service) graphqlClient(accountScoped bool) (*sleeper.GraphQLClient, error) {
	if s.gql == nil {
		return nil, errGraphQLNotConfigured
	}
	if accountScoped && !s.gql.Authorized() {
		return nil, sleeper.ErrGraphQLTokenMissing
	}
	return s.gql, nil
}

// withGraphQLErrorHint adds the way out of the errors a caller can fix.
func withGraphQLErrorHint(err error) error {
	switch {
	case errors.Is(err, sleeper.ErrGraphQLTokenMissing):
		return fmt.Errorf("%w: set sleeper.token, or store the token in the file named by sleeper.tokenSecret", err)
	case errors.Is(err, sleeper.ErrGraphQLUnauthorized):
		return fmt.Errorf("%w: copy the authorization header value from a logged-in Sleeper browser session", err)
	case errors.Is(err, sleeper.ErrGraphQLNoSeason):
		return fmt.Errorf("%w: pass season", err)
	default:
		return err
	}
}

// seasonWeek names a week of a sport. Weeks are counted per season type: week 1
// of the postseason is not week 1 of the regular season.
type seasonWeek struct {
	season     string
	seasonType string // pre, regular or post; empty when not given
	week       int
}

// resolveSeason fills an omitted season, and an omitted week when wantWeek is
// set, from the sport's current state at Sleeper. The current week comes with
// its season type, and stays out of a query for another season or season type.
// Nothing is fetched when both values needed are already given.
func resolveSeason(
	ctx context.Context,
	client *sleeper.GraphQLClient,
	sport string,
	when seasonWeek,
	wantWeek bool,
) (seasonWeek, error) {
	if sport == sportNFL && !slices.Contains([]string{"", "pre", seasonTypeRegular, seasonTypePost}, when.seasonType) {
		return seasonWeek{}, fmt.Errorf("%w, not %q", errGraphQLSeasonType, when.seasonType)
	}
	if when.season != "" && (when.week > 0 || !wantWeek) {
		return when, nil
	}
	info, err := client.SportInfo(ctx, sport)
	if err != nil {
		return seasonWeek{}, withGraphQLErrorHint(err)
	}
	when.season = orDefault(when.season, info.Season)
	seasonType := orDefault(info.SeasonType, seasonTypeRegular)
	isCurrent := when.season == info.Season && orDefault(when.seasonType, seasonType) == seasonType
	if wantWeek && when.week <= 0 && isCurrent && info.Week != nil && *info.Week > 0 {
		when.week, when.seasonType = *info.Week, seasonType
	}
	return when, nil
}

// fillStatDefaults fills sport and season of a stat query, the week when the
// query is for one week (wantWeek), and bounds the row limit of a list query. It
// refuses a category or season type that Sleeper does not know: Sleeper answers
// those with a bare server error, no rows, or players without stats.
func fillStatDefaults(ctx context.Context, client *sleeper.GraphQLClient, q *sleeper.StatQuery, wantWeek bool) error {
	if !slices.Contains([]string{"", statCategory, "proj"}, q.Category) {
		return fmt.Errorf("%w, not %q", errGraphQLCategory, q.Category)
	}
	q.Sport = orDefault(q.Sport, sportNFL)
	when, err := resolveSeason(ctx, client, q.Sport, seasonWeek{q.Season, q.SeasonType, q.Week}, wantWeek)
	if err != nil {
		return err
	}
	q.Season, q.SeasonType, q.Week = when.season, orDefault(when.seasonType, seasonTypeRegular), when.week
	q.Limit = min(orDefaultPositive(q.Limit, defaultStatLimit), maxStatLimit)
	return nil
}

// --- Response views ---

// statView trims a stat row to who, which game and the stat map.
func statView(row *sleeper.PlayerStat) map[string]any {
	item := map[string]any{
		colPlayerID: row.PlayerID,
		"stats":     orEmptyMap(row.Stats),
	}
	if name := playerName(row.Player); name != "" {
		item[colName] = name
	}
	if pos := mapString(row.Player, "position"); pos != "" {
		item[colPosition] = pos
	}
	if status := mapString(row.Player, colInjuryStatus); status != "" {
		item[colInjuryStatus] = status
	}
	putIfSet(item, colTeam, row.Team)
	putIfSet(item, "opponent", row.Opponent)
	putIfSet(item, "week", row.Week)
	putIfSet(item, "game_id", row.GameID)
	return item
}

// statViews converts the stat rows that answer q. With columns set, each row's
// stats map is cut to those columns.
func statViews(rows []sleeper.PlayerStat, q *sleeper.StatQuery, columns []string) []map[string]any {
	items := make([]map[string]any, 0, len(rows))
	for i := range rows {
		item := statView(&rows[i])
		item["season"], item["season_type"] = q.Season, q.SeasonType
		if columns != nil {
			item["stats"] = pickStats(rows[i].Stats, columns)
		}
		items = append(items, item)
	}
	return items
}

// quotedStatKeys are the NFL stat columns a fantasy answer cites. A Sleeper stat
// row also carries quarter and half splits, distance buckets, red-zone and
// first-down splits — several times as many keys, and every one is re-sent to
// the model on each turn. include_all_stats returns them.
var quotedStatKeys = [...]string{
	"gp", "gms_active",
	"pts_ppr", "pts_half_ppr", "pts_std", "pts_idp",
	"rank_ppr", "pos_rank_ppr", "rank_half_ppr", "pos_rank_half_ppr", "rank_std", "pos_rank_std",
	"pass_att", "pass_cmp", "pass_yd", "pass_td", "pass_int", "pass_rtg", "pass_2pt",
	"rush_att", "rush_yd", "rush_td", "rush_2pt",
	"rec", "rec_tgt", "rec_yd", "rec_td", "rec_2pt",
	"fum", "fum_lost", "anytime_tds",
	"fgm", "fga", "fgmiss", "xpm", "xpa", "xpmiss",
	// Team defenses.
	"sack", "int", "ff", "fum_rec", "safe", "def_td", "def_st_td", "pts_allow", "yds_allow", "tkl", "tkl_loss",
	// Defensive players: Sleeper prefixes all of their counters.
	"idp_tkl", "idp_tkl_solo", "idp_tkl_ast", "idp_tkl_loss", "idp_sack", "idp_qb_hit",
	"idp_int", "idp_pass_def", "idp_ff", "idp_fum_rec", "idp_def_td",
}

// quotedColumns returns the columns a list query is cut to, or nil for every
// column. The list names the columns of NFL results: another sport has other
// stats, and a projection row is short and carries the ADPs. The column that
// ranks the rows always stays.
func quotedColumns(q *sleeper.StatQuery, allStats bool) []string {
	if allStats || q.Sport != sportNFL || orDefault(q.Category, statCategory) != statCategory {
		return nil
	}
	return append(quotedStatKeys[:len(quotedStatKeys):len(quotedStatKeys)], q.OrderBy)
}

// pickStats keeps the wanted columns a stats map has.
func pickStats(stats map[string]any, columns []string) map[string]any {
	kept := make(map[string]any, len(columns))
	for _, key := range columns {
		if value, ok := stats[key]; ok {
			kept[key] = value
		}
	}
	return kept
}

// scoreParts are the metadata keys that add up to a team's score.
var scoreParts = [...]string{"quarter1", "quarter2", "quarter3", "quarter4", "overtime"}

// scoreView flattens a game to its teams, total score and state. The raw
// metadata blob also carries betting lines, the stadium and chat ids.
func scoreView(row *sleeper.GameScore) map[string]any {
	md := orEmptyMap(row.Metadata)
	item := map[string]any{
		"game_id":    row.GameID,
		colStatus:    row.Status,
		"home_team":  mapString(md, "home_team"),
		"away_team":  mapString(md, "away_team"),
		"home_score": totalScore(md, "home"),
		"away_score": totalScore(md, "away"),
	}
	putIfSet(item, "week", row.Week)
	putIfSet(item, "date", row.Date)
	if row.StartTime != nil && !time.Time(*row.StartTime).IsZero() {
		item["start_time"] = time.Time(*row.StartTime).UTC().Format(time.RFC3339)
	}
	for _, key := range [...]string{"home_record", "away_record"} {
		if record := mapString(md, key); record != "" {
			item[key] = record
		}
	}
	for _, key := range [...]string{"has_started", "is_in_progress", "is_over"} {
		item[key] = mapBool(md, key)
	}
	for _, key := range [...]string{"is_overtime", "canceled"} {
		if mapBool(md, key) {
			item[key] = true
		}
	}
	return item
}

// totalScore sums a team's quarter and overtime scores in a game's metadata.
func totalScore(md map[string]any, side string) int {
	total := 0
	for _, part := range scoreParts {
		if v, ok := md[side+"_score_"+part].(float64); ok {
			total += int(v)
		}
	}
	return total
}

// playerName joins the embedded player summary's name parts.
func playerName(player map[string]any) string {
	if name := strings.TrimSpace(mapString(player, "first_name") + " " + mapString(player, "last_name")); name != "" {
		return name
	}
	return mapString(player, "full_name")
}

// --- Small helpers ---

// putIfSet stores v under key when the pointer is non-nil.
func putIfSet[T any](m map[string]any, key string, v *T) {
	if v != nil {
		m[key] = *v
	}
}

func mapString(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func mapBool(m map[string]any, key string) bool {
	if b, ok := m[key].(bool); ok {
		return b
	}
	return false
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orDefaultPositive(i, def int) int {
	if i <= 0 {
		return def
	}
	return i
}

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// uniqueTrimmed trims values and drops repeats, keeping order.
func uniqueTrimmed(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// rosterMap maps every player id to one roster id.
func rosterMap(playerIDs []string, rosterID int) map[string]int {
	m := make(map[string]int, len(playerIDs))
	for _, pid := range playerIDs {
		m[pid] = rosterID
	}
	return m
}
