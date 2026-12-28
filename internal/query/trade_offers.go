package query

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

// Offers of trades to other teams. An accepted offer cannot be undone, so PreviewTrade shows
// what one is about, and ProposeTrade sends only what has the code of a preview. Nothing here
// accepts an offer, or declines that of somebody else: that is for the user, in the Sleeper app.

// overpayLimit is the value that an offer can give on top without AllowOverpay. A wrong pick or
// player often costs more.
const overpayLimit = 2000

// offerTime is how long ProposeTrade can take until the offer goes out. Callers give up after a
// minute or two. One that goes out later would be open without anybody knowing.
var offerTime = 30 * time.Second

// offerDynastyValues is why no value tells what a player is worth in a redraft league.
const offerDynastyValues = "the trade values are for dynasty leagues. In this league nobody keeps players for the " +
	"next season, so an older one can be worth far more"

var (
	errOfferPartnerRequired = errors.New("partner is required: the manager to trade with")
	errOfferOneSided        = errors.New("an offer needs at least one player or pick on each side")
	errOfferItem            = errors.New("cannot offer this")
	errOfferOwnTeam         = errors.New("cannot trade with your own team")
	errOfferCodeRequired    = errors.New("preview_code is required: preview the offer first and show it to the user")

	errOfferBlocked = errors.New("nothing was sent")
	errOfferChanged = errors.New("nothing was sent: this is not the offer that the preview with this preview_code showed. " +
		"Preview this one, and ask the user again")
	errOfferOverpay = errors.New("nothing was sent: only with allow_overpay, if the user agrees")

	// These come after the offer went out. Another one could be too much for the other manager.
	errOfferRefused = errors.New("refused by Sleeper (to be sure that it is not open, see sleeper_pending_trades)")
	errOfferUnclear = errors.New("nobody knows whether the offer went out. Do not send it again: look at " +
		"sleeper_pending_trades, and ask the user to look in the Sleeper app too")
	errOfferNotAsSent = errors.New("could not confirm that the offer is the one that was sent")
	errOfferNoReply   = errors.New("the answer has no offer in it")

	errOfferNotWithdrawn = errors.New("the answer does not say that the offer is withdrawn")

	errOfferCancelConfirm = errors.New("confirm must be true to withdraw an offer")
	errOfferNotFound      = errors.New("no open trade has this transaction_id, see sleeper_pending_trades")
	errOfferNotOwn        = errors.New("this offer is not yours to withdraw. To decline one, use the Sleeper app")
	errOfferAccepted      = errors.New("too late to withdraw it")
	errOfferNoWeek        = errors.New("nothing was withdrawn: Sleeper lists the offer without its week")
)

// TradeOfferRequest is an offer for PreviewTrade and ProposeTrade.
type TradeOfferRequest struct {
	LeagueID  string
	Partner   string   // a manager, their team or its roster id, see tradeLeague.findTeam
	Give, Get []string // players by name or Sleeper id, and picks, see parseAskedPick

	// Only for ProposeTrade.
	PreviewCode  string // from the preview of the same offer
	AllowOverpay bool   // send it although PreviewTrade says that it needs this
}

// tradeOffer is an offer with every name in it resolved.
type tradeOffer struct {
	leagueID string
	league   *tradeLeague
	partner  int // roster id
	terms    sleeper.TradeTerms
	items    []offerItem
	view     map[string]any // what the user sees of it

	warnings []string // what the user should know before it is sent
	blocked  string   // why it cannot be sent, "" if it can
	overpay  string   // why it needs AllowOverpay, "" if it does not
}

// offerItem is a player or a pick in an offer.
type offerItem struct {
	name     string
	playerID string                  // "" for a pick
	pick     *sleeper.TradeDraftPick // nil for a player
	priced   bool                    // has a trade value
}

// PreviewTrade returns what an offer would be about, with every name resolved and priced as
// leagueValues says, and what stands in its way. It sends nothing. The preview_code in the
// result lets ProposeTrade send exactly this offer. An offer that cannot be sent has none.
func (s *Service) PreviewTrade(ctx context.Context, req *TradeOfferRequest) (map[string]any, error) {
	if err := validateOffer(req); err != nil {
		return nil, err
	}
	offer, err := s.resolveOffer(ctx, req)
	if err != nil {
		return nil, err
	}
	if offer.overpay != "" {
		offer.view["needs_allow_overpay"] = offer.overpay
	}
	if offer.blocked != "" {
		offer.view["blocked"] = offer.blocked
	} else {
		offer.view["preview_code"] = offer.code()
	}
	return offer.view, nil
}

// ProposeTrade sends an offer that PreviewTrade has shown. The other manager can accept it from
// then on, and nothing asks the user again. If Sleeper has other terms then, the offer is
// withdrawn. The error says so if that fails, or if nobody knows whether the offer went out.
func (s *Service) ProposeTrade(ctx context.Context, req *TradeOfferRequest) (map[string]any, error) {
	if err := validateOffer(req); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(req.PreviewCode)
	if code == "" {
		return nil, errOfferCodeRequired
	}
	ctx, cancel := context.WithTimeout(ctx, offerTime)
	defer cancel()
	// One at a time: a second call for the same offer has to find the first one open.
	s.offerMu.Lock()
	defer s.offerMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: another offer took too long: %w", errOfferBlocked, err)
	}
	offer, err := s.resolveOffer(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errOfferBlocked, err)
	}
	switch {
	case offer.blocked != "":
		return nil, fmt.Errorf("%w: %s", errOfferBlocked, offer.blocked)
	case code != offer.code():
		return nil, errOfferChanged
	case offer.overpay != "" && !req.AllowOverpay:
		return nil, fmt.Errorf("%w: %s", errOfferOverpay, offer.overpay)
	}
	filed, err := s.sendOffer(ctx, offer)
	if err != nil {
		return nil, err
	}
	offer.view[colTransactionID], offer.view[colStatus] = string(filed.TxnID), string(filed.Status)
	return offer.view, nil
}

// validateOffer checks what can be checked before any request to Sleeper.
func validateOffer(req *TradeOfferRequest) error {
	switch {
	case strings.TrimSpace(req.LeagueID) == "":
		return errGraphQLLeagueID
	case strings.TrimSpace(req.Partner) == "":
		return errOfferPartnerRequired
	case len(req.Give) == 0 || len(req.Get) == 0:
		return errOfferOneSided
	}
	for _, ref := range slices.Concat(req.Give, req.Get) {
		if strings.TrimSpace(ref) == "" {
			return fmt.Errorf("%w: an item is blank", errOfferItem)
		}
	}
	return nil
}

// --- What an offer is about ---

// loadTradeLeague reads what a trade in a league depends on, as it is now. It needs a token.
func (s *Service) loadTradeLeague(ctx context.Context, leagueID string) (*tradeLeague, error) {
	client, err := s.graphqlClient(true)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	trades, err := client.LeagueTrades(ctx, leagueID)
	if err != nil {
		return nil, withGraphQLErrorHint(err)
	}
	// The same id is another player in another sport.
	if sport := util.ValueOrEmpty(trades.League.Sport); sport != sportNFL {
		return nil, fmt.Errorf("%w: league %s is for %q", errTradeSport, leagueID, sport)
	}
	return &tradeLeague{trades}, nil
}

// resolveOffer finds out what an offer is about.
func (s *Service) resolveOffer(ctx context.Context, req *TradeOfferRequest) (*tradeOffer, error) {
	leagueID := strings.TrimSpace(req.LeagueID)
	league, err := s.loadTradeLeague(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	partner, err := league.findTeam(req.Partner)
	if err != nil {
		return nil, err
	}
	if partner == league.MyRosterID {
		return nil, fmt.Errorf("%w: %s", errOfferOwnTeam, league.teamName(partner))
	}
	values, err := s.leagueValues(ctx, leagueID, s.lineupSuperflex(leagueID, &league.League))
	if err != nil {
		return nil, err
	}
	offer := &tradeOffer{
		leagueID: leagueID, league: league, partner: partner,
		terms: sleeper.TradeTerms{Adds: map[string]int{}, Drops: map[string]int{}},
	}
	give, err := s.resolveOfferSide(ctx, values, offer, req.Give, league.MyRosterID, partner)
	if err != nil {
		return nil, err
	}
	var unknown []string // what the user gives without a trade value
	for _, item := range offer.items {
		if !item.priced {
			unknown = append(unknown, item.name)
		}
	}
	get, err := s.resolveOfferSide(ctx, values, offer, req.Get, partner, league.MyRosterID)
	if err != nil {
		return nil, err
	}
	offer.view = values.compareSides(&give, &get)
	offer.view[colLeagueID], offer.view["league"] = leagueID, string(util.ValueOrEmpty(league.League.Name))
	offer.view["you"], offer.view[colPartner] = league.teamName(league.MyRosterID), league.teamName(partner)
	offer.overpay = overpayReason(&league.League, &give, &get, unknown)
	if !league.League.KeepsPlayers() {
		offer.view["recommendation"] = "unclear: " + offerDynastyValues
	}
	offer.compareWithOpenTrades(league.openTrades(time.Now()))
	offer.compareWithSeason()
	if len(offer.warnings) > 0 {
		offer.view["warnings"] = offer.warnings
	}
	if !league.hasOwner(partner) {
		offer.blocked = league.teamName(partner) + " has no owner who could accept it. The commissioner has to assign one first"
	}
	if closed := league.League.TradesClosed(); closed != "" {
		offer.blocked = closed
	}
	return offer, nil
}

// lineupSuperflex returns for leagueValues whether the lineup of a league can hold two
// quarterbacks. It is nil if that does not count, because the format is configured, or if Sleeper
// did not send the lineup.
func (s *Service) lineupSuperflex(leagueID string, league *sleeper.League) *bool {
	configured := s.leagueFormats[leagueID]
	if configuredQbs(&configured) > 0 || len(league.RosterPositions) == 0 {
		return nil
	}
	return new(league.StartsTwoQuarterbacks())
}

// resolveOfferSide adds what one team gives to the other to the terms and items of an offer,
// and prices it.
func (s *Service) resolveOfferSide(
	ctx context.Context, values valueSource, offer *tradeOffer, refs []string, from, to int,
) (pricedSide, error) {
	side := pricedSide{items: []map[string]any{}, priced: true}
	var team []playerMatch
	isPlayer := func(ref string) bool { _, isPick := offer.league.parseAskedPick(ref); return !isPick }
	if slices.ContainsFunc(refs, isPlayer) {
		var err error
		if team, err = s.teamPlayers(ctx, values, offer.league, from); err != nil {
			return pricedSide{}, err
		}
	}
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		var err error
		if asked, isPick := offer.league.parseAskedPick(ref); isPick {
			err = s.resolvePick(ctx, values, offer, &side, asked, from, to)
		} else {
			err = offer.resolvePlayer(&side, team, ref, from, to)
		}
		if err != nil {
			return pricedSide{}, err
		}
	}
	return side, nil
}

// teamPlayers returns the players of a team. One that the player table does not have yet comes
// without a name.
func (s *Service) teamPlayers(
	ctx context.Context, values valueSource, league *tradeLeague, rosterID int,
) ([]playerMatch, error) {
	var ids []string
	for i := range league.Rosters {
		if int(league.Rosters[i].RosterID) == rosterID {
			ids = league.Rosters[i].Players
		}
	}
	found, err := s.matchPlayers(ctx, values, ids)
	if err != nil {
		return nil, fmt.Errorf("look up the players of %s: %w", league.teamName(rosterID), err)
	}
	players := make([]playerMatch, len(ids))
	for i, id := range ids {
		players[i].profile = map[string]any{colPlayerID: id}
		if len(found[i]) > 0 {
			players[i] = found[i][0]
		}
	}
	return players, nil
}

func (o *tradeOffer) resolvePlayer(side *pricedSide, team []playerMatch, ref string, from, to int) error {
	found := findTeamPlayers(team, ref)
	switch len(found) {
	case 0:
		return fmt.Errorf(`%w: %s has no %q. Players go by name or Sleeper id, picks as "2027 2nd (alice)"`,
			errOfferItem, o.league.teamName(from), ref)
	case 1:
	default:
		return fmt.Errorf("%w: %q fits several players of %s: %s",
			errOfferItem, ref, o.league.teamName(from), listPlayers(found))
	}
	player := found[0].profile
	id, name := strField(player, colPlayerID), strField(player, colFullName)
	if name == "" {
		return fmt.Errorf("%w: nobody can check who player %s is, because their name is not known yet", errOfferItem, id)
	}
	if _, twice := o.terms.Adds[id]; twice {
		return fmt.Errorf("%w: %s is in it twice", errOfferItem, name)
	}
	o.terms.Adds[id], o.terms.Drops[id] = to, from
	o.items = append(o.items, offerItem{name: name, playerID: id, priced: found[0].value != nil})
	item := map[string]any{}
	for _, field := range []string{colPlayerID, colFullName, colPosition, colTeam} {
		item[field] = player[field]
	}
	side.add(item, found[0].value)
	return nil
}

// findTeamPlayers returns the players of a team that a caller can mean with a Sleeper id or a
// name. As in matchPlayers, a full name counts before the same one with another suffix, and
// that before a part of a name.
func findTeamPlayers(team []playerMatch, ref string) []playerMatch {
	wanted := searchName(ref)
	spellings := nameSpellings(ref)
	for _, fits := range []func(id, name string) bool{
		func(id, _ string) bool { return strings.EqualFold(id, ref) },
		func(_, name string) bool { return searchName(name) == wanted },
		func(_, name string) bool { return slices.Contains(spellings, searchName(name)) },
		func(_, name string) bool { return hasWords(name, wanted) },
	} {
		var found []playerMatch
		for _, player := range team {
			if fits(strField(player.profile, colPlayerID), strField(player.profile, colFullName)) {
				found = append(found, player)
			}
		}
		if len(found) > 0 {
			return found
		}
		if wanted == "" {
			return nil // it would fit a player without a name
		}
	}
	return nil
}

// hasWords reports whether a name has whole words that searchName writes as wanted: "jamarr" is
// in "Ja'Marr Chase", but "hall" not in "Josh Allen".
func hasWords(name, wanted string) bool {
	words := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i := range words {
		for j := i + 1; j <= len(words); j++ {
			if searchName(strings.Join(words[i:j], "")) == wanted {
				return true
			}
		}
	}
	return false
}

func listPlayers(players []playerMatch) string {
	list := make([]string, len(players))
	for i, player := range players {
		field := func(key string) string { return orDefault(strField(player.profile, key), "?") }
		list[i] = fmt.Sprintf("%s (%s, %s, id %s)", field(colFullName), field(colPosition), field(colTeam), field(colPlayerID))
	}
	return strings.Join(list, ", ")
}

func (s *Service) resolvePick(
	ctx context.Context, values valueSource, offer *tradeOffer, side *pricedSide, asked askedPick, from, to int,
) error {
	original, err := offer.league.originalOwner(asked, from)
	if err != nil {
		return err
	}
	pick := sleeper.TradeDraftPick{
		Season: sleeper.FlexString(strconv.Itoa(asked.Season)), Round: sleeper.FlexInt(asked.Round),
		RosterID: sleeper.FlexInt(original), OwnerID: sleeper.FlexInt(to), PreviousOwnerID: sleeper.FlexInt(from),
	}
	name := offer.league.pickName(pick)
	if slices.Contains(offer.terms.Picks, pick) {
		return fmt.Errorf("%w: %s is in it twice", errOfferItem, name)
	}
	item := map[string]any{colName: name, "original_owner": offer.league.teamName(original)}
	var value *int
	if offer.league.League.RookieDraft(asked.Season) {
		if value, err = s.pricePick(ctx, values, asked.Pick, item); err != nil {
			return fmt.Errorf("price %s: %w", name, err)
		}
	}
	offer.terms.Picks = append(offer.terms.Picks, pick)
	offer.items = append(offer.items, offerItem{name: name, pick: &pick, priced: value != nil})
	side.add(item, value)
	return nil
}

// --- What stands in its way ---

// overpayReason says why an offer needs AllowOverpay, or "" if it does not. unknown are the
// items that the user gives without a trade value: they can be worth anything. Such an item on
// the other side counts as nothing. In a redraft league, the values do not fit.
func overpayReason(league *sleeper.League, give, get *pricedSide, unknown []string) string {
	var reasons []string
	if extra := give.total - get.total; extra > overpayLimit {
		reason := fmt.Sprintf("you give %d more than you get, and the limit is %d", extra, overpayLimit)
		if !give.priced || !get.priced {
			reason += ", not counting what has no trade value"
		}
		reasons = append(reasons, reason)
	}
	if len(unknown) > 0 {
		names := strings.Join(slices.Sorted(slices.Values(unknown)), ", ") // in any order, it is the same offer
		reasons = append(reasons, "no trade value is known for what you give: "+names)
	}
	if !league.KeepsPlayers() {
		reasons = append(reasons, offerDynastyValues)
	}
	return strings.Join(reasons, "; ")
}

// compareWithOpenTrades looks for the items of an offer in the open trades of the league. The
// very same trade blocks the offer, also if only a pick that is not readable leaves that open.
// Any other with one of the items is a warning.
func (o *tradeOffer) compareWithOpenTrades(open []sleeper.Transaction) {
	for i := range open {
		txn := &open[i]
		switch {
		case slices.Equal(transactionLines(txn), o.lines()):
			o.blocked = "the same trade is there already: " + o.league.describeTrade(txn)
			if txn.Status == txnStatusProposed && o.league.creatorTeam(txn) == o.partner {
				o.blocked += ", which you can accept in the Sleeper app"
			}
		case o.mayBe(txn):
			o.blocked = fmt.Sprintf("the same trade may be there already: %s. Look at it in the Sleeper app, because its picks "+
				"are not readable here: %s", o.league.describeTrade(txn), txn.UnknownPicks)
		default:
			o.compareItems(txn)
		}
	}
}

// mayBe reports whether an open trade can be the offer itself: it is between the same two teams
// and has as many picks, of which not all are readable, and everything else in it is the same.
func (o *tradeOffer) mayBe(txn *sleeper.Transaction) bool {
	if len(txn.UnknownPicks) == 0 || len(txn.DraftPicks)+len(txn.UnknownPicks) != len(o.terms.Picks) ||
		len(txn.RosterIDs) != 2 || !slices.Contains(txn.RosterIDs, o.league.MyRosterID) || !slices.Contains(txn.RosterIDs, o.partner) {
		return false
	}
	readable := *txn
	readable.UnknownPicks = nil
	lines, want := transactionLines(&readable), o.lines()
	isOther := func(line string) bool { return !slices.Contains(want, line) }
	return len(lines)+len(txn.UnknownPicks) == len(want) && !slices.ContainsFunc(lines, isOther)
}

// compareItems adds a warning if an open trade has an item of the offer, or can have a pick of it.
func (o *tradeOffer) compareItems(txn *sleeper.Transaction) {
	var shared []string
	for _, item := range o.items {
		if item.isIn(txn) {
			shared = append(shared, item.name)
		}
	}
	if len(shared) > 0 {
		o.warnings = append(o.warnings, "also in "+o.league.describeTrade(txn)+": "+strings.Join(shared, ", "))
	}
	isInOffer := func(rosterID int) bool { return rosterID == o.league.MyRosterID || rosterID == o.partner }
	if len(txn.UnknownPicks) > 0 && len(o.terms.Picks) > 0 && slices.ContainsFunc(txn.RosterIDs, isInOffer) {
		o.warnings = append(o.warnings, fmt.Sprintf("a pick may also be in %s, because its picks are not readable here: %s",
			o.league.describeTrade(txn), txn.UnknownPicks))
	}
}

// compareWithSeason adds a warning if the season makes the offer doubtful.
func (o *tradeOffer) compareWithSeason() {
	league := &o.league.League
	if league.SeasonOver() {
		o.warnings = append(o.warnings,
			"the season of this league is over. Sleeper says that what changes before the league is renewed is lost with "+
				"the new season, so trade in the renewed league instead")
	}
	if !league.Drafting() {
		return
	}
	var picks []string
	for _, item := range o.items {
		if item.pick != nil && item.pick.Season == util.ValueOrEmpty(league.Season) {
			picks = append(picks, item.name)
		}
	}
	if len(picks) > 0 {
		o.warnings = append(o.warnings, "the draft is under way, and a pick may be used already. Look at the draft in the "+
			"Sleeper app first: "+strings.Join(picks, ", "))
	}
}

func (item *offerItem) isIn(txn *sleeper.Transaction) bool {
	if item.pick == nil {
		_, added := txn.Adds[item.playerID]
		_, dropped := txn.Drops[item.playerID]
		return added || dropped
	}
	return slices.ContainsFunc(txn.DraftPicks, func(pick sleeper.TradeDraftPick) bool {
		return pick.Season == item.pick.Season && pick.Round == item.pick.Round && pick.RosterID == item.pick.RosterID
	})
}

// --- Terms, to compare trades ---

// tradeLines returns what changes hands in a trade as sorted text. Two trades with the same lines
// are the same. Roster ids are int in an offer, and any number in a reply.
func tradeLines[R any](adds, drops map[string]R, picks []sleeper.TradeDraftPick) []string {
	lines := make([]string, 0, len(adds)+len(drops)+len(picks))
	for playerID, rosterID := range adds {
		lines = append(lines, fmt.Sprintf("%s to %v", playerID, rosterID))
	}
	for playerID, rosterID := range drops {
		lines = append(lines, fmt.Sprintf("%s from %v", playerID, rosterID))
	}
	for _, pick := range picks {
		lines = append(lines, "pick "+pick.String())
	}
	slices.Sort(lines)
	return lines
}

func (o *tradeOffer) lines() []string {
	return tradeLines(o.terms.Adds, o.terms.Drops, o.terms.Picks)
}

func transactionLines(txn *sleeper.Transaction) []string {
	lines := tradeLines(txn.Adds, txn.Drops, txn.DraftPicks)
	if faab, isList := txn.WaiverBudget.([]any); txn.WaiverBudget != nil && (!isList || len(faab) > 0) {
		lines = append(lines, fmt.Sprintf("FAAB %v", txn.WaiverBudget))
	}
	for _, pick := range txn.UnknownPicks {
		lines = append(lines, "pick "+string(pick))
	}
	return lines
}

// code stands for the terms of an offer and the reason why it needs AllowOverpay, so that
// ProposeTrade can tell whether it is the one of a preview. The warnings are not in it: the first
// of several offers for a player gives the others a new one.
func (o *tradeOffer) code() string {
	teams := fmt.Sprintf("%s %d %d", o.leagueID, o.league.MyRosterID, o.partner)
	seen := slices.Concat([]string{teams}, o.lines(), []string{"overpay: " + o.overpay})
	sum := sha256.Sum256([]byte(strings.Join(seen, "\n")))
	return hex.EncodeToString(sum[:])[:10]
}

// --- Sending ---

// sendOffer sends an offer once, and compares what Sleeper has then with what was sent. The end of
// ctx stops it only until it is out.
func (s *Service) sendOffer(ctx context.Context, offer *tradeOffer) (sleeper.Transaction, error) {
	want := offer.lines()
	slog.Info("sleeper: proposing trade",
		"league_id", offer.leagueID, "roster_id", offer.league.MyRosterID, "partner", offer.partner, "terms", want)
	var filed sleeper.Transaction // also of a reply that is an error
	var sendErr error
	_, err := s.confirmTransaction(offer.leagueID, func() (sleeper.Transaction, error) {
		filed, sendErr = s.gql.ProposeTrade(ctx, offer.leagueID, &offer.terms)
		return filed, sendErr
	})
	got := transactionLines(&filed)
	switch {
	case err == nil && filed.Status == txnStatusProposed && slices.Equal(got, want):
		return filed, nil
	case filed.TxnID != "":
		reason := fmt.Sprintf("sent %q, got %q with the status %q", want, got, filed.Status)
		if sendErr != nil {
			reason = sendErr.Error()
		}
		return sleeper.Transaction{}, s.takeBackOffer(context.WithoutCancel(ctx), offer.leagueID, &filed, reason)
	case errors.Is(sendErr, sleeper.ErrGraphQLNotSent):
		return sleeper.Transaction{}, fmt.Errorf("%w: %w", errOfferBlocked, sendErr)
	case sleeper.Refused(sendErr):
		return sleeper.Transaction{}, fmt.Errorf("%w: %w", errOfferRefused, withGraphQLErrorHint(sendErr))
	case sendErr == nil:
		sendErr = errOfferNoReply
	}
	return sleeper.Transaction{}, fmt.Errorf("%w: %w", errOfferUnclear, sendErr)
}

// takeBackOffer withdraws an offer that is not confirmed to be the one that was sent, for the
// given reason. It returns the error that tells the caller about it.
func (s *Service) takeBackOffer(ctx context.Context, leagueID string, filed *sleeper.Transaction, reason string) error {
	slog.Warn("sleeper: offer is not the one that was sent, withdrawing it",
		"league_id", leagueID, "transaction_id", filed.TxnID, "reason", reason)
	if err := s.withdrawOffer(ctx, leagueID, int(filed.Leg), string(filed.TxnID)); err != nil {
		return fmt.Errorf("%w, and could not withdraw it. Do not send it again. Tell the user to look at offer %s "+
			"in the Sleeper app now, and to withdraw it there if it is still open: %w (%s)",
			errOfferNotAsSent, filed.TxnID, err, reason)
	}
	return fmt.Errorf("%w, so it was withdrawn. Do not send it again, and tell the user: %s", errOfferNotAsSent, reason)
}

// withdrawOffer takes back an open offer of the account. leg is the week that it is from. For the
// offer of another team, the same request would decline it: the caller has to know whose it is.
func (s *Service) withdrawOffer(ctx context.Context, leagueID string, leg int, transactionID string) error {
	var ended sleeper.Transaction // also of a reply that lists errors
	_, err := s.confirmTransaction(leagueID, func() (sleeper.Transaction, error) {
		var rejectErr error
		ended, rejectErr = s.gql.RejectTrade(ctx, leagueID, leg, transactionID)
		return ended, rejectErr
	})
	switch ended.Status {
	case txnStatusRejected, txnStatusCancelled, txnStatusFailed:
		return nil
	case txnStatusPending, txnStatusComplete:
		return fmt.Errorf("%w: the other manager has accepted it, and its status is %q", errOfferAccepted, ended.Status)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: its status is %q", errOfferNotWithdrawn, ended.Status)
}

// --- Open trades ---

// PendingTrades lists the open trades of the user's team, the newest first: offers without an
// answer, whoever made them, and accepted trades in review. What a trade gives and gets is told
// from the user's side. An offer that has expired is left out.
func (s *Service) PendingTrades(ctx context.Context, leagueID string) ([]map[string]any, error) {
	leagueID = strings.TrimSpace(leagueID)
	if leagueID == "" {
		return nil, errGraphQLLeagueID
	}
	league, err := s.loadTradeLeague(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	trades := slices.DeleteFunc(league.openTrades(time.Now()), func(txn sleeper.Transaction) bool {
		return !slices.Contains(txn.RosterIDs, league.MyRosterID)
	})
	slices.SortStableFunc(trades, func(a, b sleeper.Transaction) int {
		return time.Time(util.ValueOrEmpty(b.Created)).Compare(time.Time(util.ValueOrEmpty(a.Created)))
	})
	var playerIDs []string
	for i := range trades {
		playerIDs = slices.AppendSeq(playerIDs, maps.Keys(trades[i].Adds))
		playerIDs = slices.AppendSeq(playerIDs, maps.Keys(trades[i].Drops))
	}
	var players map[string]map[string]any
	if len(playerIDs) > 0 {
		if players, err = s.playerProfiles(ctx, playerIDs); err != nil {
			return nil, err
		}
	}
	rows := make([]map[string]any, len(trades))
	for i := range trades {
		rows[i] = league.pendingTrade(&trades[i], players)
	}
	return rows, nil
}

// CancelTrade withdraws an open offer that the account itself made. The offer is looked up
// first, because the same request to Sleeper declines the offer of somebody else, and because
// it needs the week of the offer.
func (s *Service) CancelTrade(ctx context.Context, leagueID, transactionID string, confirm bool) (map[string]any, error) {
	leagueID, transactionID = strings.TrimSpace(leagueID), strings.TrimSpace(transactionID)
	switch {
	case !confirm:
		return nil, errOfferCancelConfirm
	case leagueID == "":
		return nil, errGraphQLLeagueID
	case transactionID == "":
		return nil, errClaimIDRequired
	}
	league, err := s.loadTradeLeague(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	open := league.openTrades(time.Now())
	found := slices.IndexFunc(open, func(txn sleeper.Transaction) bool { return string(txn.TxnID) == transactionID })
	if found < 0 {
		return nil, fmt.Errorf("%w: %s", errOfferNotFound, transactionID)
	}
	offer := &open[found]
	switch {
	case offer.Status != txnStatusProposed:
		return nil, fmt.Errorf("%w: %s", errOfferAccepted, league.describeTrade(offer))
	case !league.isOwnOffer(offer):
		return nil, fmt.Errorf("%w: %s made it", errOfferNotOwn, league.creatorName(offer))
	case offer.Leg <= 0:
		return nil, fmt.Errorf("%w: %s", errOfferNoWeek, transactionID)
	}
	slog.Info("sleeper: withdrawing trade offer", "league_id", leagueID, "transaction_id", transactionID, "leg", offer.Leg)
	if err := s.withdrawOffer(ctx, leagueID, int(offer.Leg), transactionID); err != nil {
		return nil, err
	}
	return map[string]any{
		colTransactionID: transactionID, colStatus: "withdrawn", colPartner: league.tradeTeams(offer, league.MyRosterID),
		colLeagueID: leagueID, "league": string(util.ValueOrEmpty(league.League.Name)),
	}, nil
}
