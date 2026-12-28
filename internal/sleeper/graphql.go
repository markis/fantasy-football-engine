package sleeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"ff-engine/internal/telemetry"
	"ff-engine/internal/util"
)

// Sleeper's GraphQL endpoint (https://api.sleeper.app/graphql) is the
// undocumented API its own apps use. The documents in this file are written by
// hand against a schema fetched by introspection: field names are snake_case
// and a response is standard GraphQL JSON,
//
//	{"data": {"<alias>": ...}, "errors": [{"message": ..., "code": ...}]}
//
// Two quirks shape the client. The server names the introspection meta-fields
// in snake_case (of_type, not ofType), so standard schema tooling cannot read
// the schema. And list fields are sorted server-side with no limit argument —
// a whole season_stats response is about 2 MB across 8,000 rows — so lists are
// streamed and only the first N rows are materialized.

var (
	errGraphQLHTTP      = errors.New("sleeper graphql HTTP error")
	errGraphQLDecode    = errors.New("sleeper graphql: unexpected response shape")
	errGraphQLResponse  = errors.New("sleeper graphql returned errors")
	errLeagueIDRequired = errors.New("league_id is required")
	errPlayerIDRequired = errors.New("player_id is required")
	errWeekRequired     = errors.New("week is required")
	errTxnTypeRequired  = errors.New("transaction type is required")
	errTxnEmpty         = errors.New("transaction needs at least one add or drop")
	errTxnIDRequired    = errors.New("transaction_id is required")
	errClaimEmpty       = errors.New("waiver claim needs an add")
	errRosterNotOwned   = errors.New("account owns no roster in league")
	errRosterAmbiguous  = errors.New("account owns no roster but co-manages several in league")

	// ErrGraphQLUnauthorized is returned when Sleeper rejects the session
	// token as missing, expired or invalid.
	ErrGraphQLUnauthorized = errors.New("sleeper graphql: unauthorized (token missing, expired or invalid)")

	// ErrGraphQLTokenMissing is returned by account-scoped operations when no
	// token is configured.
	ErrGraphQLTokenMissing = errors.New("sleeper graphql token not configured")

	// ErrGraphQLNotSent is returned by ProposeTrade if its context ended before
	// the offer went out.
	ErrGraphQLNotSent = errors.New("sleeper graphql: the request was not sent")

	// ErrGraphQLNoSeason is returned by SportInfo when the sport is between
	// seasons and has no current state.
	ErrGraphQLNoSeason = errors.New("sleeper graphql: no current season for sport")

	// maxGraphQLResponseBytes caps how much of a 200 OK GraphQL response body
	// is read. It is a var so tests can lower it without large allocations.
	maxGraphQLResponseBytes int64 = 32 << 20 // 32 MiB
)

const (
	// SettingWaiverBid is the FAAB bid in the settings of a waiver claim.
	SettingWaiverBid = "waiver_bid"

	graphqlUserAgent = "ff-engine"

	// JSON keys of a GraphQL response.
	responseKeyData   = "data"
	responseKeyErrors = "errors"

	// aliasTransaction is the field of a mutation's reply.
	aliasTransaction = "transaction"

	// GraphQLError.Code the server sends for a rejected session.
	graphqlCodeUnauthorized = "unauthorized"

	// A token rejected before resolution is reported with this message only.
	graphqlMsgTokenInvalid = "Your token is invalid."

	// gqlLeagueFields selects the fields of the existing REST League struct.
	gqlLeagueFields = `league_id name season season_type sport status total_rosters roster_positions
		draft_id avatar previous_league_id settings scoring_settings`

	// gqlTransactionFields selects the fields of the existing REST Transaction struct.
	gqlTransactionFields = `transaction_id type status creator leg roster_ids consenter_ids adds drops
		draft_picks waiver_budget settings metadata created status_updated`

	// gqlStatFields is one stat row. Stats is the stat map keyed by Sleeper's
	// stat names (pts_ppr, rec_yd, ...); Player is the embedded player summary.
	gqlStatFields = "player_id team opponent week game_id date category stats player"

	// The totals of a whole team are a stat row too, with a player id such as
	// TEAM_CAR and a position of their own. Its defense is another row, CAR.
	teamTotalPrefix = "TEAM_"
	positionTeam    = "TEAM"

	// gqlScoreFields is one game; the teams and score are inside the
	// untyped metadata blob.
	gqlScoreFields = "game_id week date status start_time metadata"
)

// The documents name their variables exactly as the variables structs key them
// (snake_case, like Sleeper's own arguments), so the request's "variables"
// object lines up with the placeholders in the document.

const docMyLeagues = `query MyLeagues { leagues: my_leagues { ` + gqlLeagueFields + ` } }`

const docLeagueTransactions = `query LeagueTransactions($league_id: Snowflake!, $leg: Int, $status: String,
	$type: String, $roster_id: Int, $limit: Int) {
	transactions: league_transactions(league_id: $league_id, leg: $leg, status: $status,
		type: $type, roster_id: $roster_id, limit: $limit) { ` + gqlTransactionFields + ` }
}`

const docSeasonStats = `query SeasonStats($category: String!, $order_by: String!, $season: String!,
	$season_type: String!, $sport: String!, $positions: [String]) {
	stats: season_stats(category: $category, order_by: $order_by, season: $season,
		season_type: $season_type, sport: $sport, positions: $positions) { ` + gqlStatFields + ` }
}`

const docWeeklyStats = `query WeeklyStats($category: String!, $week: Int!, $order_by: String!,
	$season: String!, $season_type: String!, $sport: String!, $positions: [String]) {
	stats: weekly_stats(category: $category, week: $week, order_by: $order_by, season: $season,
		season_type: $season_type, sport: $sport, positions: $positions) { ` + gqlStatFields + ` }
}`

const docPlayerStats = `query PlayerStats($category: String!, $season: String!, $season_type: String!,
	$sport: String!, $player_id: String!, $week: Int) {
	stats: get_player_stats(category: $category, season: $season, season_type: $season_type,
		sport: $sport, player_id: $player_id, week: $week) { ` + gqlStatFields + ` }
}`

const docScores = `query Scores($season: String!, $season_type: String!, $sport: String!, $week: Int,
	$game_id: String) {
	games: scores(season: $season, season_type: $season_type, sport: $sport, week: $week,
		game_id: $game_id) { ` + gqlScoreFields + ` }
}`

const docSportInfo = `query SportInfo($sport: String!) { info: sport_info(sport: $sport) }`

const docMe = `query Me { me { user_id } }`

const docRosterOwners = `query RosterOwners($league_id: Snowflake!) {
	rosters: league_rosters(league_id: $league_id) { roster_id owner_id co_owners }
}`

const docCreateTransaction = `mutation CreateLeagueTransaction($league_id: Snowflake!, $type: String!,
	$k_adds: [String], $v_adds: [Int], $k_drops: [String], $v_drops: [Int]) {
	transaction: league_create_transaction(league_id: $league_id, type: $type,
		k_adds: $k_adds, v_adds: $v_adds, k_drops: $k_drops, v_drops: $v_drops) { ` + gqlTransactionFields + ` }
}`

const docLeague = `query League($league_id: Snowflake!) {
	league: get_league(league_id: $league_id) { ` + gqlLeagueFields + ` }
}`

// A claim has no argument of its own for the bid: it is one of the settings.
const docSubmitWaiverClaim = `mutation SubmitWaiverClaim($league_id: Snowflake!, $k_adds: [String], $v_adds: [Int],
	$k_drops: [String], $v_drops: [Int], $k_settings: [String], $v_settings: [Int]) {
	transaction: submit_waiver_claim(league_id: $league_id, k_adds: $k_adds, v_adds: $v_adds,
		k_drops: $k_drops, v_drops: $v_drops, k_settings: $k_settings, v_settings: $v_settings) { ` +
	gqlTransactionFields + ` }
}`

const docCancelWaiverClaim = `mutation CancelWaiverClaim($league_id: Snowflake!, $leg: Int!, $transaction_id: Snowflake!) {
	transaction: cancel_waiver_claim(league_id: $league_id, leg: $leg, transaction_id: $transaction_id) { ` +
	gqlTransactionFields + ` }
}`

// GraphQLClient is a client for Sleeper's GraphQL API.
type GraphQLClient struct {
	baseURL string
	token   string
	client  *http.Client
	limiter *RateLimiter
}

// NewGraphQL creates a GraphQL client for the endpoint at baseURL. token is
// the session token of a logged-in account. It is sent verbatim as the
// Authorization header value, because the apps send the bare token rather than
// a "Bearer" prefix. An empty token leaves the header off, which is enough for
// the public data (players, stats, scores, league rosters and users).
func NewGraphQL(baseURL, token string) *GraphQLClient {
	return &GraphQLClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   strings.TrimSpace(token),
		client:  telemetry.NewHTTPClient(30 * time.Second),
	}
}

// SetRateLimiter makes the client wait for l before each request. Call it before
// the client is used.
func (c *GraphQLClient) SetRateLimiter(l *RateLimiter) {
	c.limiter = l
}

// Authorized reports whether a session token is configured. The
// account-scoped queries and every mutation need one.
func (c *GraphQLClient) Authorized() bool {
	return c.token != ""
}

// GraphQLError is one entry of a GraphQL response's errors list.
type GraphQLError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

// Error renders the message, prefixed with the server's code when it sent one.
func (e GraphQLError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// graphqlRequest is the JSON body of a GraphQL call.
type graphqlRequest struct {
	Query     string `json:"query"`
	Variables any    `json:"variables,omitempty"`
}

// The structs below are the GraphQL variables of each document, serialized as
// the request's "variables" object. Optional variables are pointers that are
// omitted when unset so the server applies its own default.

type transactionListVars struct {
	LeagueID string  `json:"league_id"`
	Leg      *int    `json:"leg,omitempty"`
	Status   *string `json:"status,omitempty"`
	Type     *string `json:"type,omitempty"`
	RosterID *int    `json:"roster_id,omitempty"`
	Limit    *int    `json:"limit,omitempty"`
}

type statListVars struct {
	Category   string   `json:"category"`
	OrderBy    string   `json:"order_by"`
	Season     string   `json:"season"`
	SeasonType string   `json:"season_type"`
	Sport      string   `json:"sport"`
	Positions  []string `json:"positions,omitempty"`
}

type weeklyStatListVars struct {
	statListVars
	Week int `json:"week"`
}

type playerStatsVars struct {
	Category   string `json:"category"`
	Season     string `json:"season"`
	SeasonType string `json:"season_type"`
	Sport      string `json:"sport"`
	PlayerID   string `json:"player_id"`
	Week       *int   `json:"week,omitempty"`
}

type scoreListVars struct {
	Season     string  `json:"season"`
	SeasonType string  `json:"season_type"`
	Sport      string  `json:"sport"`
	Week       *int    `json:"week,omitempty"`
	GameID     *string `json:"game_id,omitempty"`
}

type leagueVars struct {
	LeagueID string `json:"league_id"`
}

type sportVars struct {
	Sport string `json:"sport"`
}

type createTransactionVars struct {
	LeagueID string   `json:"league_id"`
	Type     string   `json:"type"`
	KAdds    []string `json:"k_adds,omitempty"`
	VAdds    []int    `json:"v_adds,omitempty"`
	KDrops   []string `json:"k_drops,omitempty"`
	VDrops   []int    `json:"v_drops,omitempty"`
}

type submitWaiverClaimVars struct {
	LeagueID  string   `json:"league_id"`
	KAdds     []string `json:"k_adds,omitempty"`
	VAdds     []int    `json:"v_adds,omitempty"`
	KDrops    []string `json:"k_drops,omitempty"`
	VDrops    []int    `json:"v_drops,omitempty"`
	KSettings []string `json:"k_settings,omitempty"`
	VSettings []int    `json:"v_settings,omitempty"`
}

// endTransactionVars are for a mutation that takes back a transaction, see endTransaction.
type endTransactionVars struct {
	LeagueID      string `json:"league_id"`
	Leg           int    `json:"leg"`
	TransactionID string `json:"transaction_id"`
}

// TransactionOptions filters LeagueTransactions. Zero values are left out of
// the request.
type TransactionOptions struct {
	Week     int    // the league leg; 0 leaves it to the server
	Status   string // "complete", "pending", ...
	Type     string // "free_agent", "waiver", "trade", ...
	RosterID int    // 0 does not filter by roster
	Limit    int    // 0 uses the server's default
}

// StatQuery parameterizes the player stat queries. Season and Sport must be
// set; the rest fall back to the fantasy-relevant defaults.
type StatQuery struct {
	Sport      string
	Season     string
	SeasonType string   // "regular" when empty
	Category   string   // "stat" when empty
	OrderBy    string   // stat key a list is sorted by, descending; "pts_ppr" when empty
	Positions  []string // restricts list queries to these positions; positionTeam for the totals of teams
	Week       int      // game rows from this week; 0 gives season totals
	Limit      int      // most rows returned by the list queries; all rows when not positive
}

// PlayerStat is one row of a stat query. Without a week each row is a
// player's season total (game_id "season"); with a week it is one game.
// JSON tags mirror Sleeper's GraphQL keys.
type PlayerStat struct {
	PlayerID string         `json:"player_id"`
	Team     *string        `json:"team"`
	Opponent *string        `json:"opponent"`
	GameID   *string        `json:"game_id"`
	Week     *int           `json:"week"`
	Date     *string        `json:"date"`
	Category string         `json:"category"`
	Stats    map[string]any `json:"stats"`
	Player   map[string]any `json:"player"`
}

// GameScore is one row of the scores query. The teams, the score and the game
// state are keys of the untyped metadata blob (home_team, away_team,
// home_score_quarter1, ..., is_over, ...). JSON tags mirror Sleeper's keys.
type GameScore struct {
	GameID    string         `json:"game_id"`
	Week      *int           `json:"week"`
	Date      *string        `json:"date"`
	Status    string         `json:"status"`
	StartTime *EpochMs       `json:"start_time"`
	Metadata  map[string]any `json:"metadata"`
}

// MyLeagues returns every league of the token's account, across seasons
// and sports. my_leagues also takes sport, season and season_type arguments,
// but Sleeper only acts on them when all three are given and then returns
// nothing for unset ones, so they are not passed; each league carries its own
// season, sport and status to filter by. It needs a token.
func (c *GraphQLClient) MyLeagues(ctx context.Context) ([]League, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	return collectList[League](ctx, c, docMyLeagues, nil, "leagues", 0)
}

// LeagueTransactions lists a league's transactions. It needs a token (the
// REST client's GetLeagueTransactions is the token-free alternative for one
// week).
func (c *GraphQLClient) LeagueTransactions(
	ctx context.Context,
	leagueID string,
	opts TransactionOptions,
) ([]Transaction, error) {
	if leagueID == "" {
		return nil, errLeagueIDRequired
	}
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	return collectList[Transaction](ctx, c, docLeagueTransactions, transactionListVars{
		LeagueID: leagueID,
		Leg:      optInt(opts.Week),
		Status:   optStr(opts.Status),
		Type:     optStr(opts.Type),
		RosterID: optInt(opts.RosterID),
		Limit:    optInt(opts.Limit),
	}, "transactions", 0)
}

// SeasonStats returns season totals for every player of a season, sorted by
// StatQuery.OrderBy and cut to StatQuery.Limit rows.
func (c *GraphQLClient) SeasonStats(ctx context.Context, q *StatQuery) ([]PlayerStat, error) {
	return collectRows(ctx, c, docSeasonStats, q.listVars(), "stats", q.Limit, q.wants)
}

// WeeklyStats returns the game rows of one week for every player, sorted by
// StatQuery.OrderBy and cut to StatQuery.Limit rows.
func (c *GraphQLClient) WeeklyStats(ctx context.Context, q *StatQuery) ([]PlayerStat, error) {
	if q.Week <= 0 {
		return nil, errWeekRequired
	}
	return collectRows(ctx, c, docWeeklyStats, weeklyStatListVars{
		statListVars: q.listVars(),
		Week:         q.Week,
	}, "stats", q.Limit, q.wants)
}

// PlayerStats returns one player's season totals, or the rows of a single
// week when StatQuery.Week is set.
func (c *GraphQLClient) PlayerStats(ctx context.Context, playerID string, q *StatQuery) ([]PlayerStat, error) {
	if playerID == "" {
		return nil, errPlayerIDRequired
	}
	return collectList[PlayerStat](ctx, c, docPlayerStats, playerStatsVars{
		Category:   q.category(),
		Season:     q.Season,
		SeasonType: q.seasonType(),
		Sport:      q.Sport,
		PlayerID:   playerID,
		Week:       optInt(q.Week),
	}, "stats", 0)
}

// Scores returns the games of a week, or of one game when gameID is set.
func (c *GraphQLClient) Scores(
	ctx context.Context,
	sport, season, seasonType string,
	week int,
	gameID string,
) ([]GameScore, error) {
	return collectList[GameScore](ctx, c, docScores, scoreListVars{
		Season:     season,
		SeasonType: seasonType,
		Sport:      sport,
		Week:       optInt(week),
		GameID:     optStr(gameID),
	}, "games", 0)
}

// SportInfo is the current season state of a sport. Week is nil when the
// sport is between seasons.
type SportInfo struct {
	Season     string `json:"season"`
	SeasonType string `json:"season_type"`
	Week       *int   `json:"week"`
}

// SportInfo returns the current season state of a sport.
func (c *GraphQLClient) SportInfo(ctx context.Context, sport string) (SportInfo, error) {
	var info SportInfo
	if err := c.runObject(ctx, docSportInfo, sportVars{Sport: sport}, "info", &info); err != nil {
		return SportInfo{}, err
	}
	if info.Season == "" {
		return SportInfo{}, fmt.Errorf("%w: %s", ErrGraphQLNoSeason, sport)
	}
	return info, nil
}

// MyRosterID returns the id of the roster the token's account owns or co-manages
// in a league, preferring an owned roster. An account that owns none and co-manages
// several is an error: a move would go to the first one, whichever was meant. It needs
// a token.
func (c *GraphQLClient) MyRosterID(ctx context.Context, leagueID string) (int, error) {
	if leagueID == "" {
		return 0, errLeagueIDRequired
	}
	if err := c.requireToken(); err != nil {
		return 0, err
	}
	var me struct {
		UserID string `json:"user_id"`
	}
	if err := c.runObject(ctx, docMe, nil, "me", &me); err != nil {
		return 0, err
	}
	rosters, err := collectList[Roster](ctx, c, docRosterOwners, leagueVars{LeagueID: leagueID}, "rosters", 0)
	if err != nil {
		return 0, err
	}
	return ownRosterID(rosters, me.UserID, leagueID)
}

// ownRosterID returns the roster of a user for MyRosterID.
func ownRosterID(rosters []Roster, userID, leagueID string) (int, error) {
	idx := RosterOf(rosters, userID)
	if idx < 0 {
		return 0, fmt.Errorf("%w: %s", errRosterNotOwned, leagueID)
	}
	owner := string(util.ValueOrEmpty(rosters[idx].OwnerID))
	if owner != userID && RosterOf(rosters[idx+1:], userID) >= 0 {
		return 0, fmt.Errorf("%w %s: do this in the Sleeper app", errRosterAmbiguous, leagueID)
	}
	return int(rosters[idx].RosterID), nil
}

// CreateLeagueTransaction adds and drops players on a roster, the app's
// "Add / Drop Player" action (a free-agent pickup is type "free_agent"). Each
// map goes from a player id to the roster id that adds or drops it. It needs a
// token. A failed request is never retried: after a timeout the outcome is
// unknown rather than risked twice.
func (c *GraphQLClient) CreateLeagueTransaction(
	ctx context.Context,
	leagueID, txnType string,
	adds, drops map[string]int,
) (Transaction, error) {
	if leagueID == "" {
		return Transaction{}, errLeagueIDRequired
	}
	if txnType == "" {
		return Transaction{}, errTxnTypeRequired
	}
	if len(adds) == 0 && len(drops) == 0 {
		return Transaction{}, errTxnEmpty
	}
	if err := c.requireToken(); err != nil {
		return Transaction{}, err
	}
	vars := createTransactionVars{LeagueID: leagueID, Type: txnType}
	vars.KAdds, vars.VAdds = keyedValues(adds)
	vars.KDrops, vars.VDrops = keyedValues(drops)
	var txn Transaction
	err := c.runObject(ctx, docCreateTransaction, vars, aliasTransaction, &txn)
	return txn, err
}

// League returns one league with its settings.
func (c *GraphQLClient) League(ctx context.Context, leagueID string) (League, error) {
	if leagueID == "" {
		return League{}, errLeagueIDRequired
	}
	var league League
	err := c.runObject(ctx, docLeague, leagueVars{LeagueID: leagueID}, "league", &league)
	return league, err
}

// SubmitWaiverClaim files a claim for players on waivers. It stays pending until the
// league processes its waivers. adds and drops go from a player id to the roster id that
// adds or drops it; settings may hold a SettingWaiverBid. It needs a token. Like
// CreateLeagueTransaction, it is never retried.
func (c *GraphQLClient) SubmitWaiverClaim(
	ctx context.Context,
	leagueID string,
	adds, drops, settings map[string]int,
) (Transaction, error) {
	if leagueID == "" {
		return Transaction{}, errLeagueIDRequired
	}
	if len(adds) == 0 {
		return Transaction{}, errClaimEmpty
	}
	if err := c.requireToken(); err != nil {
		return Transaction{}, err
	}
	vars := submitWaiverClaimVars{LeagueID: leagueID}
	vars.KAdds, vars.VAdds = keyedValues(adds)
	vars.KDrops, vars.VDrops = keyedValues(drops)
	vars.KSettings, vars.VSettings = keyedValues(settings)
	var txn Transaction
	err := c.runObject(ctx, docSubmitWaiverClaim, vars, aliasTransaction, &txn)
	return txn, err
}

// CancelWaiverClaim withdraws a pending claim. leg is the week that the claim was filed
// in, which need not be the current one. It needs a token and is never retried.
func (c *GraphQLClient) CancelWaiverClaim(
	ctx context.Context,
	leagueID string,
	leg int,
	transactionID string,
) (Transaction, error) {
	return c.endTransaction(ctx, docCancelWaiverClaim, leagueID, leg, transactionID)
}

// endTransaction runs doc, a mutation that takes back a transaction without an outcome. If the
// response lists errors, the transaction comes with them as far as Sleeper sent it.
func (c *GraphQLClient) endTransaction(
	ctx context.Context,
	doc, leagueID string,
	leg int,
	transactionID string,
) (Transaction, error) {
	if leagueID == "" {
		return Transaction{}, errLeagueIDRequired
	}
	if leg <= 0 {
		return Transaction{}, errWeekRequired
	}
	if transactionID == "" {
		return Transaction{}, errTxnIDRequired
	}
	if err := c.requireToken(); err != nil {
		return Transaction{}, err
	}
	fields, err := c.runFields(ctx, doc, endTransactionVars{LeagueID: leagueID, Leg: leg, TransactionID: transactionID})
	var txn Transaction
	if decodeErr := decodeField(fields, aliasTransaction, &txn); err == nil {
		err = decodeErr
	}
	return txn, err
}

// --- Request plumbing ---

// requireToken fails an account-scoped operation up front when no token is
// configured, so the caller gets a configuration error rather than an
// authorization error from Sleeper.
func (c *GraphQLClient) requireToken() error {
	if c.token == "" {
		return ErrGraphQLTokenMissing
	}
	return nil
}

// runList executes doc and streams the rows of list field alias to fn until it
// has taken rowLimit rows, and skips the rest (none when rowLimit is not
// positive). Every document here asks for one field, so any error in the
// response fails the call.
func (c *GraphQLClient) runList(
	ctx context.Context,
	doc string,
	vars any,
	alias string,
	rowLimit int,
	fn func(json.RawMessage) (bool, error),
) error {
	resp, err := c.post(ctx, doc, vars)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	gerrs, err := decodeDataField(io.LimitReader(resp.Body, maxGraphQLResponseBytes), alias, rowLimit, fn)
	if err != nil {
		return err
	}
	return graphqlErrors(gerrs)
}

// runObject executes doc and decodes object field alias into target, see decodeField.
func (c *GraphQLClient) runObject(ctx context.Context, doc string, vars any, alias string, target any) error {
	fields, err := c.runFields(ctx, doc, vars)
	if err != nil {
		return err
	}
	return decodeField(fields, alias, target)
}

// runFields executes doc and returns the fields of its response by alias. If the response
// lists errors, it returns them with the fields that Sleeper sent all the same.
func (c *GraphQLClient) runFields(ctx context.Context, doc string, vars any) (map[string]json.RawMessage, error) {
	resp, err := c.post(ctx, doc, vars)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var envelope struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []GraphQLError             `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGraphQLResponseBytes)).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	return envelope.Data, graphqlErrors(envelope.Errors)
}

// decodeField decodes a field of a response into target. A field that is missing or null
// leaves target untouched.
func decodeField(fields map[string]json.RawMessage, alias string, target any) error {
	raw, ok := fields[alias]
	if !ok || isJSONNull(raw) {
		return nil
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("%w: decode %s: %w", errGraphQLDecode, alias, err)
	}
	return nil
}

// collectList runs a list document and decodes each row into T.
func collectList[T any](
	ctx context.Context,
	c *GraphQLClient,
	doc string,
	vars any,
	alias string,
	rowLimit int,
) ([]T, error) {
	return collectRows(ctx, c, doc, vars, alias, rowLimit, func(*T) bool { return true })
}

// collectRows is collectList for the rows that wants accepts. The others do not
// count towards rowLimit.
func collectRows[T any](
	ctx context.Context,
	c *GraphQLClient,
	doc string,
	vars any,
	alias string,
	rowLimit int,
	wants func(*T) bool,
) ([]T, error) {
	out := make([]T, 0, listCapacity(rowLimit))
	err := c.runList(ctx, doc, vars, alias, rowLimit, func(raw json.RawMessage) (bool, error) {
		var row T
		if err := json.Unmarshal(raw, &row); err != nil {
			return false, fmt.Errorf("%w: decode %s row: %w", errGraphQLDecode, alias, err)
		}
		if !wants(&row) {
			return false, nil
		}
		out = append(out, row)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// post sends one GraphQL operation and returns the 200 response. The caller
// closes the body. A failed operation is not repeated: a mutation may have been
// carried out all the same, and a roster move must not be sent twice.
func (c *GraphQLClient) post(ctx context.Context, doc string, vars any) (*http.Response, error) {
	payload, err := json.Marshal(graphqlRequest{Query: doc, Variables: vars})
	if err != nil {
		return nil, fmt.Errorf("marshal graphql request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create graphql request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", graphqlUserAgent)
	if c.token != "" {
		req.Header.Set("Authorization", c.token)
	}
	if waitErr := c.limiter.wait(ctx); waitErr != nil {
		return nil, fmt.Errorf("sleeper graphql request: %w", waitErr)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sleeper graphql request: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	resp.Body.Close()
	if readErr != nil {
		body = []byte("(unable to read error body)")
	}
	return nil, fmt.Errorf("%w (%d): %s", errGraphQLHTTP, resp.StatusCode, body)
}

// graphqlErrors folds a response's errors list into one error, classifying a
// rejected token so callers can test for it with errors.Is.
func graphqlErrors(gerrs []GraphQLError) error {
	if len(gerrs) == 0 {
		return nil
	}
	messages := make([]string, 0, len(gerrs))
	unauthorized := false
	for _, gerr := range gerrs {
		messages = append(messages, gerr.Error())
		unauthorized = unauthorized || gerr.Code == graphqlCodeUnauthorized || gerr.Message == graphqlMsgTokenInvalid
	}
	if unauthorized {
		return fmt.Errorf("%w: %s", ErrGraphQLUnauthorized, strings.Join(messages, "; "))
	}
	return fmt.Errorf("%w: %s", errGraphQLResponse, strings.Join(messages, "; "))
}

// --- Response decoding ---

// decodeDataField decodes a GraphQL response from r and streams the rows of
// data[alias] to fn, see decodeFieldList. It returns the response's errors list; a
// null data object or a null field simply yields no rows.
func decodeDataField(
	r io.Reader,
	alias string,
	rowLimit int,
	fn func(json.RawMessage) (bool, error),
) ([]GraphQLError, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("%w: expected object, got %v", errGraphQLDecode, tok)
	}
	var gerrs []GraphQLError
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return nil, err
		}
		switch key {
		case responseKeyData:
			if err := decodeDataObject(dec, alias, rowLimit, fn); err != nil {
				return nil, err
			}
		case responseKeyErrors:
			if err := dec.Decode(&gerrs); err != nil {
				return nil, fmt.Errorf("%w: errors: %w", errGraphQLDecode, err)
			}
		default:
			if err := skipValue(dec); err != nil {
				return nil, err
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	return gerrs, nil
}

// decodeDataObject decodes the data object: the wanted field is streamed
// through fn and every other key is skipped.
func decodeDataObject(dec *json.Decoder, alias string, rowLimit int, fn func(json.RawMessage) (bool, error)) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	if tok == nil { // "data": null
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("%w: expected data object, got %v", errGraphQLDecode, tok)
	}
	found := false
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return err
		}
		if !found && key == alias {
			found = true
			if err := decodeFieldList(dec, rowLimit, fn); err != nil {
				return err
			}
			continue
		}
		if err := skipValue(dec); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	return nil
}

// decodeFieldList streams a list field value to fn, which reports whether it took
// the row. After rowLimit taken rows the rest are skipped (none when rowLimit is
// not positive). A null value yields nothing.
func decodeFieldList(dec *json.Decoder, rowLimit int, fn func(json.RawMessage) (bool, error)) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	if tok == nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return fmt.Errorf("%w: expected list, got %v", errGraphQLDecode, tok)
	}
	taken := 0
	for dec.More() {
		if rowLimit > 0 && taken >= rowLimit {
			if err := skipValue(dec); err != nil {
				return err
			}
			continue
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("%w: %w", errGraphQLDecode, err)
		}
		if isJSONNull(raw) { // a row that errored is reported in "errors"
			continue
		}
		took, err := fn(raw)
		if err != nil {
			return err
		}
		if took {
			taken++
		}
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	return nil
}

// objectKey reads the next object key from dec.
func objectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	key, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("%w: expected object key, got %v", errGraphQLDecode, tok)
	}
	return key, nil
}

// skipValue discards the next complete JSON value in dec.
func skipValue(dec *json.Decoder) error {
	var skip json.RawMessage
	if err := dec.Decode(&skip); err != nil {
		return fmt.Errorf("%w: %w", errGraphQLDecode, err)
	}
	return nil
}

// isJSONNull reports whether raw is the JSON null literal.
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == jsonNull
}

// --- Argument helpers ---

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optInt(i int) *int {
	if i == 0 {
		return nil
	}
	return &i
}

// keyedValues splits a player-id -> roster-id map into the parallel key and
// value arrays the mutation takes, ordered by player id so the payload is
// deterministic.
func keyedValues(m map[string]int) ([]string, []int) {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]int, 0, len(keys))
	for _, key := range keys {
		values = append(values, m[key])
	}
	return keys, values
}

// listCapacity bounds the initial capacity of a collected list.
func listCapacity(rowLimit int) int {
	const capacity = 64
	if rowLimit <= 0 || rowLimit > capacity {
		return capacity
	}
	return rowLimit
}

// orDefault returns s, or def when s is empty.
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (q *StatQuery) category() string {
	return orDefault(q.Category, "stat")
}

func (q *StatQuery) seasonType() string {
	return orDefault(q.SeasonType, "regular")
}

func (q *StatQuery) orderBy() string {
	return orDefault(q.OrderBy, "pts_ppr")
}

// wants reports whether a row of a list query belongs in its result. Sleeper lists
// the totals of whole teams among the players, where they lead every ranking.
func (q *StatQuery) wants(row *PlayerStat) bool {
	return !strings.HasPrefix(row.PlayerID, teamTotalPrefix) || slices.Contains(q.Positions, positionTeam)
}

// listVars normalizes the list-query variables.
func (q *StatQuery) listVars() statListVars {
	return statListVars{
		Category:   q.category(),
		OrderBy:    q.orderBy(),
		Season:     q.Season,
		SeasonType: q.seasonType(),
		Sport:      q.Sport,
		Positions:  q.Positions,
	}
}
