package query

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

var (
	errTradeTeam = errors.New("cannot tell which team is meant")
	errTradePick = errors.New("cannot trade this pick")

	errTradeSport = errors.New("only the players of the NFL are known here")
)

const (
	// colPartner is the other team in a trade, or all of the others.
	colPartner = "partner"

	txnTypeTrade = "trade"

	// Statuses of a trade besides txnStatusPending, which is one in review. Nobody can accept an
	// offer with one of the last three.
	txnStatusProposed  = "proposed"
	txnStatusComplete  = "complete"
	txnStatusRejected  = "rejected"
	txnStatusCancelled = "cancelled" //nolint:misspell // as Sleeper spells it
	txnStatusFailed    = "failed"
)

// tradeLeague tells who is who in a league, and who has which draft pick, for a trade in it.
type tradeLeague struct{ *sleeper.LeagueTrades }

// --- Teams ---

// teamName names a team by its owner, as Sleeper displays them, or "roster 7" without one.
func (l *tradeLeague) teamName(rosterID int) string {
	for i := range l.Rosters {
		if roster := &l.Rosters[i]; int(roster.RosterID) == rosterID && roster.OwnerID != nil {
			if name, _ := l.userNames(string(*roster.OwnerID)); name != "" {
				return name
			}
		}
	}
	return rosterName(rosterID)
}

func rosterName(rosterID int) string {
	return "roster " + strconv.Itoa(rosterID)
}

// userNames returns the display name of a user and the name of their team, as far as they
// have them.
func (l *tradeLeague) userNames(userID string) (string, string) {
	for i := range l.Users {
		user := &l.Users[i]
		if user.UserID != nil && string(*user.UserID) == userID {
			var name string
			if user.DisplayName != nil {
				name = string(*user.DisplayName)
			}
			return strings.TrimSpace(name), strings.TrimSpace(mapString(user.Metadata, "team_name"))
		}
	}
	return "", ""
}

// findTeam returns the roster that a caller means with the name of a manager or of their
// team, or with its number. teamName comes first, so that it finds the same team again, unless
// another one is called that too. A part of a name is not enough.
func (l *tradeLeague) findTeam(ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	switch found := l.teamsCalled(ref); len(found) {
	case 0:
		all := make([]int, len(l.Rosters))
		for i := range l.Rosters {
			all[i] = int(l.Rosters[i].RosterID)
		}
		return 0, fmt.Errorf("%w: nobody in this league is called %q, only %s", errTradeTeam, ref, l.listTeams(all))
	case 1:
		return found[0], nil
	default:
		return 0, fmt.Errorf("%w: %q fits %s", errTradeTeam, ref, l.listTeams(found))
	}
}

// teamsCalled returns the rosters that findTeam finds for a name.
func (l *tradeLeague) teamsCalled(ref string) []int {
	isRef := func(name string) bool { return name != "" && strings.EqualFold(name, ref) }
	var found, byOtherName []int
	for i := range l.Rosters {
		roster := &l.Rosters[i]
		id := int(roster.RosterID)
		switch {
		case ref == strconv.Itoa(id), isRef(rosterName(id)), isRef(l.teamName(id)):
			found = append(found, id)
		case slices.ContainsFunc(l.otherNames(roster), isRef):
			byOtherName = append(byOtherName, id)
		}
	}
	if len(found) == 0 {
		return byOtherName
	}
	return found
}

// otherNames returns what a team can be called besides its teamName.
func (l *tradeLeague) otherNames(roster *sleeper.Roster) []string {
	var names []string
	if roster.OwnerID != nil {
		_, team := l.userNames(string(*roster.OwnerID))
		names = append(names, team)
	}
	for _, userID := range roster.CoOwners {
		name, team := l.userNames(userID)
		names = append(names, name, team)
	}
	return names
}

// hasOwner reports whether somebody owns a team. The app offers no trades with the others, also
// if they have a co-manager.
func (l *tradeLeague) hasOwner(rosterID int) bool {
	for i := range l.Rosters {
		if int(l.Rosters[i].RosterID) == rosterID {
			return util.ValueOrEmpty(l.Rosters[i].OwnerID) != ""
		}
	}
	return false
}

// listTeams names teams together with the numbers that tell them apart.
func (l *tradeLeague) listTeams(rosterIDs []int) string {
	teams := make([]string, len(rosterIDs))
	for i, id := range rosterIDs {
		teams[i] = l.teamName(id)
		if number := rosterName(id); teams[i] != number {
			teams[i] += " (" + number + ")"
		}
	}
	return strings.Join(teams, ", ")
}

// --- Draft picks ---

// askedPick is a draft pick as a caller writes it, "2027 2nd (alice)".
type askedPick struct {
	models.Pick
	owner string // whose pick it was at first, "" if the caller did not say
}

// parseAskedPick reads a draft pick. It reports false for anything else, such as a player.
func (l *tradeLeague) parseAskedPick(ref string) (askedPick, bool) {
	name, owner, _ := strings.Cut(ref, "(")
	owner = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(owner), ")"))
	// In "2027 1st (Late)" the brackets hold the tier, unless somebody is called that.
	if pick, ok := models.ParsePick(ref); ok && (owner == "" || len(l.teamsCalled(owner)) == 0) {
		return askedPick{Pick: pick}, true
	}
	pick, ok := models.ParsePick(name)
	if !ok || owner == "" {
		return askedPick{}, false
	}
	return askedPick{Pick: pick, owner: owner}, true
}

// originalOwner returns whose pick it was at first that a team gives with the asked one. A
// team can have several of the same round, which only their original owners tell apart.
func (l *tradeLeague) originalOwner(asked askedPick, from int) (int, error) {
	round := roundName(asked.Season, asked.Round)
	window := l.League.TradablePicks()
	if window.Rounds == 0 {
		return 0, fmt.Errorf("%w: no draft picks can be traded in this league now", errTradePick)
	}
	if asked.Round > window.Rounds && l.League.FirstDraft(asked.Season) {
		return 0, fmt.Errorf("%w: %s is in the first draft of this league. Only that draft says how many rounds it has, and "+
			"an auction has none. Look in the Sleeper app whether it can be traded", errTradePick, round)
	}
	if asked.Season < window.FirstSeason || asked.Season > window.LastSeason || asked.Round > window.Rounds {
		return 0, fmt.Errorf("%w: %s, this league trades those of %d to %d, rounds 1 to %d",
			errTradePick, round, window.FirstSeason, window.LastSeason, window.Rounds)
	}
	owners := l.originalOwners(asked.Season, asked.Round, from)
	names := make([]string, len(owners))
	for i, owner := range owners {
		names[i] = strconv.Quote(round + " (" + l.teamName(owner) + ")")
	}
	has := strings.Join(names, ", ")
	if asked.owner != "" {
		owner, err := l.findTeam(asked.owner)
		if err != nil || slices.Contains(owners, owner) {
			return owner, err
		}
		round += " (" + l.teamName(owner) + ")"
		if has != "" {
			return 0, fmt.Errorf("%w: %s does not have the %s, only %s", errTradePick, l.teamName(from), round, has)
		}
	}
	switch len(owners) {
	case 0:
		return 0, fmt.Errorf("%w: %s has no %s", errTradePick, l.teamName(from), round)
	case 1:
		return owners[0], nil
	default:
		return 0, fmt.Errorf("%w: %s has %s, say which one", errTradePick, l.teamName(from), has)
	}
}

// originalOwners returns whose picks of a round a team has now.
func (l *tradeLeague) originalOwners(season, round, team int) []int {
	var owners []int
	for i := range l.Rosters {
		original := l.Rosters[i].RosterID
		current := original
		for _, pick := range l.Picks {
			if int(pick.Season) == season && int(pick.Round) == round && pick.RosterID == original {
				current = pick.OwnerID
			}
		}
		if int(current) == team {
			owners = append(owners, int(original))
		}
	}
	return owners
}

// pickName returns the name of a pick as parseAskedPick reads it.
func (l *tradeLeague) pickName(pick sleeper.TradeDraftPick) string {
	return fmt.Sprintf("%s %s (%s)", pick.Season, models.Ordinal(int(pick.Round)), l.teamName(int(pick.RosterID)))
}

func roundName(season, round int) string {
	return strconv.Itoa(season) + " " + models.Ordinal(round)
}

// --- Open trades ---

// openTrades returns the offers that can still be accepted, and the accepted trades in
// review. Sleeper goes on listing an offer that has expired as proposed.
func (l *tradeLeague) openTrades(now time.Time) []sleeper.Transaction {
	var open []sleeper.Transaction
	for i := range l.Open {
		txn := &l.Open[i]
		expires := offerExpiry(txn)
		isOffer := txn.Status == txnStatusProposed && (expires.IsZero() || now.Before(expires))
		if txn.Type == txnTypeTrade && (isOffer || txn.Status == txnStatusPending) {
			open = append(open, *txn)
		}
	}
	return open
}

// offerExpiry returns when an offer ends without an answer, or zero if it does not. For the app,
// an expires_at of 0 is none.
func offerExpiry(txn *sleeper.Transaction) time.Time {
	seconds, limited := txn.Settings["expires_at"].(float64)
	if !limited || seconds == 0 {
		return time.Time{}
	}
	return time.Unix(int64(seconds), 0).UTC()
}

// creatorTeam returns which team in a trade proposed it, or 0. If its creator owns one of them
// and co-manages another, it is their own.
func (l *tradeLeague) creatorTeam(txn *sleeper.Transaction) int {
	var teams []sleeper.Roster
	for i := range l.Rosters {
		if slices.Contains(txn.RosterIDs, int(l.Rosters[i].RosterID)) {
			teams = append(teams, l.Rosters[i])
		}
	}
	if found := sleeper.RosterOf(teams, string(txn.Creator)); found >= 0 {
		return int(teams[found].RosterID)
	}
	return 0
}

// isOwnOffer reports whether the account itself proposed a trade. Only then can it withdraw it.
func (l *tradeLeague) isOwnOffer(txn *sleeper.Transaction) bool {
	return l.UserID != "" && string(txn.Creator) == l.UserID
}

// creatorName names the user who proposed a trade.
func (l *tradeLeague) creatorName(txn *sleeper.Transaction) string {
	name, _ := l.userNames(string(txn.Creator))
	return orDefault(name, "user "+string(txn.Creator))
}

// tradeTeams names the teams in a trade, except for one of them.
func (l *tradeLeague) tradeTeams(txn *sleeper.Transaction, except int) string {
	names := make([]string, 0, len(txn.RosterIDs))
	for _, rosterID := range txn.RosterIDs {
		if rosterID != except {
			names = append(names, l.teamName(rosterID))
		}
	}
	return strings.Join(names, " and ")
}

// describeTrade names an open trade by its id, its state and its teams.
func (l *tradeLeague) describeTrade(txn *sleeper.Transaction) string {
	switch creator := l.creatorTeam(txn); {
	case txn.Status == txnStatusPending:
		return fmt.Sprintf("accepted trade %s between %s, which is in review", txn.TxnID, l.tradeTeams(txn, 0))
	case creator == l.MyRosterID:
		return fmt.Sprintf("your open offer %s to %s", txn.TxnID, l.tradeTeams(txn, creator))
	case creator != 0:
		return fmt.Sprintf("open offer %s from %s", txn.TxnID, l.teamName(creator))
	default:
		return fmt.Sprintf("open offer %s between %s", txn.TxnID, l.tradeTeams(txn, 0))
	}
}

// pendingTrade shows an open trade from the user's side. players are the profiles of those in it.
func (l *tradeLeague) pendingTrade(txn *sleeper.Transaction, players map[string]map[string]any) map[string]any {
	row := map[string]any{
		colTransactionID: string(txn.TxnID),
		colStatus:        "in_review",
		"offered_by":     l.creatorName(txn),
		"can_cancel":     false,
		colPartner:       l.tradeTeams(txn, l.MyRosterID),
	}
	if txn.Status == txnStatusProposed {
		row[colStatus], row["can_cancel"] = "open", l.isOwnOffer(txn) && txn.Leg > 0 // see CancelTrade
		if expires := offerExpiry(txn); !expires.IsZero() {
			row["expires_at"] = expires.Format(time.RFC3339)
		}
	}
	if txn.Created != nil {
		row["created"] = txn.Created
	}
	give, get := l.ownPlayers(txn.Drops, players), l.ownPlayers(txn.Adds, players)
	for _, pick := range txn.DraftPicks {
		switch l.MyRosterID {
		case int(pick.PreviousOwnerID):
			give = append(give, l.pickName(pick))
		case int(pick.OwnerID):
			get = append(get, l.pickName(pick))
		}
	}
	if len(txn.UnknownPicks) > 0 {
		row["unknown_picks"] = txn.UnknownPicks
	}
	giveFAAB, getFAAB, unknown := l.ownFAAB(txn)
	if len(unknown) > 0 {
		row["unknown_faab"] = unknown
	}
	row["give"], row["get"] = append(give, giveFAAB...), append(get, getFAAB...)
	return row
}

// ownFAAB returns what FAAB the user gives and gets in a trade, and what of it is in no known form.
func (l *tradeLeague) ownFAAB(txn *sleeper.Transaction) ([]string, []string, []any) {
	faab, isList := txn.WaiverBudget.([]any)
	if !isList && txn.WaiverBudget != nil {
		faab = []any{txn.WaiverBudget}
	}
	var give, get []string
	var unknown []any
	for _, entry := range faab {
		sender, receiver, amount, ok := parseFAAB(entry)
		switch {
		case !ok:
			unknown = append(unknown, entry)
		case sender == l.MyRosterID:
			give = append(give, amount+" FAAB")
		case receiver == l.MyRosterID:
			get = append(get, amount+" FAAB")
		}
	}
	return give, get, unknown
}

// ownPlayers names those of the players that a trade maps to the user's roster.
func (l *tradeLeague) ownPlayers(rosters map[string]any, players map[string]map[string]any) []string {
	names := []string{}
	for _, playerID := range slices.Sorted(maps.Keys(rosters)) {
		if fmt.Sprint(rosters[playerID]) == strconv.Itoa(l.MyRosterID) {
			names = append(names, orDefault(strField(players[playerID], colFullName), "player "+playerID))
		}
	}
	return names
}

// parseFAAB reads FAAB in a trade as Sleeper's GraphQL API has it: "sender,receiver,amount",
// with roster ids for the teams.
func parseFAAB(entry any) (int, int, string, bool) {
	text, isText := entry.(string)
	parts := strings.Split(text, ",")
	if !isText || len(parts) != 3 {
		return 0, 0, "", false
	}
	sender, senderErr := strconv.Atoi(parts[0])
	receiver, receiverErr := strconv.Atoi(parts[1])
	return sender, receiver, parts[2], senderErr == nil && receiverErr == nil
}
