package sleeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"ff-engine/internal/util"
)

// Trades between the teams of a league: what they depend on, the mutations, and the
// rules of when and what a league can trade. The schema does not say how a pick is
// written or which rules apply. Both are taken from the script of sleeper.com.

var errTradeEmpty = errors.New("trade needs at least one player or pick")

const docLeagueTrades = `query LeagueTrades($league_id: Snowflake!) {
	me { user_id }
	league: get_league(league_id: $league_id) { ` + gqlLeagueFields + ` }
	rosters: league_rosters(league_id: $league_id) { roster_id owner_id co_owners players }
	users: league_users(league_id: $league_id) { user_id display_name metadata }
	picks: roster_draft_picks(league_id: $league_id) { season round roster_id owner_id previous_owner_id }
	open: league_transactions_filtered(league_id: $league_id, roster_id_filters: [], leg_filters: [],
		type_filters: ["trade"], status_filters: ["proposed", "pending"]) { ` + gqlTransactionFields + ` }
}`

const docProposeTrade = `mutation ProposeTrade($league_id: Snowflake!, $k_adds: [String], $v_adds: [Int],
	$k_drops: [String], $v_drops: [Int], $draft_picks: [String], $waiver_budget: [String]) {
	transaction: propose_trade(league_id: $league_id, k_adds: $k_adds, v_adds: $v_adds,
		k_drops: $k_drops, v_drops: $v_drops, draft_picks: $draft_picks, waiver_budget: $waiver_budget) { ` +
	gqlTransactionFields + ` }
}`

// The reply has only the outcome: if a pick made it unreadable, nobody would know how the offer ended.
const docRejectTrade = `mutation RejectTrade($league_id: Snowflake!, $leg: Int!, $transaction_id: Snowflake!) {
	transaction: reject_trade(league_id: $league_id, leg: $leg, transaction_id: $transaction_id) {
		transaction_id type status
	}
}`

// proposeTradeVars always has every list, also an empty one, as the app sends them.
type proposeTradeVars struct {
	LeagueID     string   `json:"league_id"`
	KAdds        []string `json:"k_adds"`
	VAdds        []int    `json:"v_adds"`
	KDrops       []string `json:"k_drops"`
	VDrops       []int    `json:"v_drops"`
	DraftPicks   []string `json:"draft_picks"`
	WaiverBudget []string `json:"waiver_budget"`
}

// LeagueTrades is what a trade in a league depends on, all of it from the same moment.
type LeagueTrades struct {
	UserID     string // the account that the token belongs to
	MyRosterID int    // see MyRosterID
	League     League
	Rosters    []Roster // only with their managers and players
	Users      []User
	Picks      []TradedPick  // those that changed hands; any other still belongs to its original owner
	Open       []Transaction // offers without an answer, also expired ones, and accepted trades in review
}

// LeagueTrades reads what a trade in a league depends on. It needs a token.
func (c *GraphQLClient) LeagueTrades(ctx context.Context, leagueID string) (*LeagueTrades, error) {
	if leagueID == "" {
		return nil, errLeagueIDRequired
	}
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	fields, err := c.runFields(ctx, docLeagueTrades, leagueVars{LeagueID: leagueID})
	if err != nil {
		return nil, err
	}
	var trades LeagueTrades
	var me struct {
		UserID string `json:"user_id"`
	}
	var open []openTrade
	err = decodeFields(fields, map[string]any{
		"me": &me, "league": &trades.League, "rosters": &trades.Rosters, "users": &trades.Users,
		"picks": &trades.Picks, "open": &open,
	})
	if err != nil {
		return nil, err
	}
	trades.UserID = me.UserID
	for i := range open {
		trades.Open = append(trades.Open, open[i].transaction(leagueID))
	}
	trades.MyRosterID, err = ownRosterID(trades.Rosters, me.UserID, leagueID)
	if err != nil {
		return nil, err
	}
	return &trades, nil
}

// openTrade is a trade that can be read although a pick in it cannot. Between other teams, or
// next to an offer of the account, one such pick must not hide everything else.
type openTrade struct {
	Transaction
	DraftPicks []json.RawMessage `json:"draft_picks"`
}

func (t *openTrade) transaction(leagueID string) Transaction {
	txn := t.Transaction
	for _, raw := range t.DraftPicks {
		var pick TradeDraftPick
		if !isJSONNull(raw) && json.Unmarshal(raw, &pick) == nil {
			txn.DraftPicks = append(txn.DraftPicks, pick)
			continue
		}
		slog.Warn("sleeper: unreadable draft pick in an open trade",
			"league_id", leagueID, "transaction_id", string(txn.TxnID), "pick", string(raw))
		txn.UnknownPicks = append(txn.UnknownPicks, raw)
	}
	return txn
}

// decodeFields decodes fields of a response by alias, and wants every one of them. Sleeper
// sends an empty list as such: one that is null, taken for an empty one, would give a traded
// pick back to its original owner.
func decodeFields(fields map[string]json.RawMessage, targets map[string]any) error {
	for alias, target := range targets {
		if raw, ok := fields[alias]; !ok || isJSONNull(raw) {
			return fmt.Errorf("%w: no %s", errGraphQLDecode, alias)
		}
		if err := decodeField(fields, alias, target); err != nil {
			return err
		}
	}
	return nil
}

// TradeTerms is what changes hands in a trade. Adds and Drops both have every player: Adds
// with the roster that gets them, Drops with the one that gives them up.
type TradeTerms struct {
	Adds, Drops map[string]int
	Picks       []TradeDraftPick // OwnerID gets the pick, PreviousOwnerID gives it up
}

// ProposeTrade offers a trade to the other teams in it. It stays open until they answer, and
// takes effect without another question if they accept. It needs a token and is never retried.
//
// The end of ctx only stops an offer that is still waiting for the rate limit, which is then an
// ErrGraphQLNotSent. Once it is out, somebody has to read the reply.
//
// If Sleeper's reply is not readable, the offer is open all the same. The transaction that
// comes with the error then has its TxnID and Leg, as far as the reply has them, so that it can
// be withdrawn.
func (c *GraphQLClient) ProposeTrade(ctx context.Context, leagueID string, terms *TradeTerms) (Transaction, error) {
	if leagueID == "" {
		return Transaction{}, errLeagueIDRequired
	}
	if len(terms.Adds) == 0 && len(terms.Picks) == 0 {
		return Transaction{}, errTradeEmpty
	}
	if err := c.requireToken(); err != nil {
		return Transaction{}, err
	}
	vars := proposeTradeVars{LeagueID: leagueID, DraftPicks: []string{}, WaiverBudget: []string{}}
	vars.KAdds, vars.VAdds = keyedValues(terms.Adds)
	vars.KDrops, vars.VDrops = keyedValues(terms.Drops)
	for _, pick := range terms.Picks {
		vars.DraftPicks = append(vars.DraftPicks, pick.String())
	}
	if err := c.limiter.wait(ctx); err != nil {
		return Transaction{}, fmt.Errorf("%w: %w", ErrGraphQLNotSent, err)
	}
	if err := ctx.Err(); err != nil {
		return Transaction{}, fmt.Errorf("%w: %w", ErrGraphQLNotSent, err)
	}
	now := *c
	now.limiter = nil // it has waited
	fields, err := now.runFields(context.WithoutCancel(ctx), docProposeTrade, vars)
	var txn Transaction
	if err == nil {
		err = decodeField(fields, aliasTransaction, &txn)
	}
	if err != nil {
		return filedTransaction(fields), err
	}
	return txn, nil
}

// filedTransaction returns the id and the week of the transaction in a reply that is
// otherwise not readable, or neither.
func filedTransaction(fields map[string]json.RawMessage) Transaction {
	var filed struct {
		TxnID FlexString `json:"transaction_id"`
		Leg   FlexInt    `json:"leg"`
	}
	if decodeField(fields, aliasTransaction, &filed) != nil {
		return Transaction{}
	}
	return Transaction{TxnID: filed.TxnID, Leg: filed.Leg}
}

// RejectTrade ends an open offer: it withdraws one of the account's own, and declines that of
// another team. leg is the week that the offer was made in, which need not be the current one.
// Of the transaction, only TxnID, Type and Status are set, also next to an error as far as the
// reply has them. It needs a token and is never retried.
func (c *GraphQLClient) RejectTrade(ctx context.Context, leagueID string, leg int, transactionID string) (Transaction, error) {
	return c.endTransaction(ctx, docRejectTrade, leagueID, leg, transactionID)
}

// Refused reports whether Sleeper answered a request with an error, and not with something that
// is not readable or not at all.
func Refused(err error) bool {
	return errors.Is(err, errGraphQLResponse) || errors.Is(err, ErrGraphQLUnauthorized)
}

// Statuses of a league. After its last week it stays complete: the next season is another
// league, which the commissioner has to start.
const (
	leaguePreDraft   = "pre_draft"
	leagueDrafting   = "drafting"
	leagueInSeason   = "in_season"
	leaguePostSeason = "post_season"
	leagueComplete   = "complete"
)

// beforeSeason reports whether the players of the season are still to be drafted.
func (l *League) beforeSeason() bool {
	status := util.ValueOrEmpty(l.Status)
	return status == leaguePreDraft || status == leagueDrafting
}

// Drafting reports whether a draft of the league is under way.
func (l *League) Drafting() bool {
	return util.ValueOrEmpty(l.Status) == leagueDrafting
}

// SeasonOver reports whether the last week of the league is over.
func (l *League) SeasonOver() bool {
	return util.ValueOrEmpty(l.Status) == leagueComplete
}

// TradesClosed returns why the teams of the league cannot trade now, or "" if they can. Dynasty and
// keeper leagues count as open after their season, as on the team page of the app. Sleeper's help
// says that they open when they are renewed, and that what changes before is lost, see SeasonOver.
func (l *League) TradesClosed() string {
	if l.Settings == nil {
		return "Sleeper did not send the settings of the league"
	}
	if l.Settings.DisableTrades != 0 {
		return "trades are disabled in this league"
	}
	switch status := util.ValueOrEmpty(l.Status); status {
	case leagueInSeason, leaguePostSeason:
		// The deadline is a week, or 99 for none.
		if l.Settings.Has("trade_deadline") && l.Settings.LastScoredLeg >= l.Settings.TradeDeadline {
			return fmt.Sprintf("the trade deadline of this league, week %d, has passed", l.Settings.TradeDeadline)
		}
		return ""
	case leaguePreDraft, leagueDrafting:
		if l.KeepsPlayers() || l.Settings.PickTrading != 0 {
			return ""
		}
		return "this league can trade after the draft"
	case leagueComplete:
		if l.KeepsPlayers() {
			return ""
		}
		return "the season of this league is over"
	default:
		return fmt.Sprintf("nobody knows whether a league with the status %q can trade", status)
	}
}

// FirstDraft reports whether the draft for a season is the first one of the league, and not over
// yet. It fills the teams, and has other rounds than the drafts after it.
func (l *League) FirstDraft(season int) bool {
	previous := string(util.ValueOrEmpty(l.PreviousLeagueID))
	return l.beforeSeason() && (previous == "" || previous == "0") &&
		strconv.Itoa(season) == string(util.ValueOrEmpty(l.Season))
}

// RookieDraft reports whether the league drafts only rookies for a season, as the trade values of
// picks assume. A dynasty does, except in its first draft. The others draft everybody.
func (l *League) RookieDraft(season int) bool {
	return l.Settings != nil && l.Settings.Type == leagueTypeDynasty && !l.FirstDraft(season)
}

// PickWindow is the range of draft picks that the teams of a league can trade: rounds 1 to
// Rounds of the drafts from FirstSeason to LastSeason. Without any it is zero.
type PickWindow struct{ FirstSeason, LastSeason, Rounds int }

// TradablePicks returns the draft picks that can be traded in the league. A FirstDraft can have
// more rounds: only the draft itself says how many.
func (l *League) TradablePicks() PickWindow {
	season, err := strconv.Atoi(string(util.ValueOrEmpty(l.Season)))
	if err != nil || l.Settings == nil || l.Settings.PickTrading == 0 {
		return PickWindow{}
	}
	window := PickWindow{FirstSeason: season, LastSeason: season, Rounds: len(l.RosterPositions)}
	switch {
	case l.KeepsPlayers():
		if !l.beforeSeason() {
			window.FirstSeason++
		}
		window.LastSeason = window.FirstSeason + 2
	case !l.beforeSeason():
		return PickWindow{}
	}
	if l.Settings.Type == leagueTypeDynasty {
		window.Rounds = 3
		if rounds := int(l.Settings.DraftRounds); rounds > 0 {
			window.Rounds = rounds
		}
	}
	return window
}
