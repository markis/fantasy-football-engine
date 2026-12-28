package sleeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

const docRejectTrade = `mutation RejectTrade($league_id: Snowflake!, $leg: Int!, $transaction_id: Snowflake!) {
	transaction: reject_trade(league_id: $league_id, leg: $leg, transaction_id: $transaction_id) { ` +
	gqlTransactionFields + ` }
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
	err = decodeFields(fields, map[string]any{
		"me": &me, "league": &trades.League, "rosters": &trades.Rosters, "users": &trades.Users,
		"picks": &trades.Picks, "open": &trades.Open,
	})
	if err != nil {
		return nil, err
	}
	trades.UserID = me.UserID
	trades.MyRosterID, err = ownRosterID(trades.Rosters, me.UserID, leagueID)
	if err != nil {
		return nil, err
	}
	return &trades, nil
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
	fields, err := c.runFields(ctx, docProposeTrade, vars)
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
// It needs a token and is never retried.
func (c *GraphQLClient) RejectTrade(ctx context.Context, leagueID string, leg int, transactionID string) (Transaction, error) {
	return c.endTransaction(ctx, docRejectTrade, leagueID, leg, transactionID)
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

// TradesClosed returns why the teams of the league cannot trade now, or "" if they can.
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
		return "the season of this league is over: it can trade again once it is renewed for the next one"
	default:
		return fmt.Sprintf("nobody knows whether a league with the status %q can trade", status)
	}
}

// PickWindow is the range of draft picks that the teams of a league can trade: rounds 1 to
// Rounds of the drafts from FirstSeason to LastSeason. Without any it is zero.
type PickWindow struct{ FirstSeason, LastSeason, Rounds int }

// TradablePicks returns the draft picks that can be traded in the league.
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
