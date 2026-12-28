package query

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

var (
	errTradeTeam = errors.New("cannot tell which team is meant")
	errTradePick = errors.New("cannot trade this pick")
)

const (
	txnTypeTrade = "trade"

	// Statuses of a trade besides txnStatusPending, which is one in review.
	txnStatusProposed = "proposed"
	txnStatusComplete = "complete"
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
// team, or with its number. teamName comes first, so that it always finds the same team. A
// part of a name is not enough.
func (l *tradeLeague) findTeam(ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	isRef := func(name string) bool { return name != "" && strings.EqualFold(name, ref) }
	var found, byOtherName []int
	all := make([]int, 0, len(l.Rosters))
	for i := range l.Rosters {
		roster := &l.Rosters[i]
		id := int(roster.RosterID)
		all = append(all, id)
		switch {
		case ref == strconv.Itoa(id), isRef(rosterName(id)), isRef(l.teamName(id)):
			found = append(found, id)
		case slices.ContainsFunc(l.otherNames(roster), isRef):
			byOtherName = append(byOtherName, id)
		}
	}
	if len(found) == 0 {
		found = byOtherName
	}
	switch len(found) {
	case 0:
		return 0, fmt.Errorf("%w: nobody in this league is called %q, only %s", errTradeTeam, ref, l.listTeams(all))
	case 1:
		return found[0], nil
	default:
		return 0, fmt.Errorf("%w: %q fits %s", errTradeTeam, ref, l.listTeams(found))
	}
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
func parseAskedPick(ref string) (askedPick, bool) {
	// First without an owner: in "2027 1st (Late)", the brackets hold the tier.
	if pick, ok := models.ParsePick(ref); ok {
		return askedPick{Pick: pick}, true
	}
	name, owner, _ := strings.Cut(ref, "(")
	pick, ok := models.ParsePick(name)
	owner = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(owner), ")"))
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
	return fmt.Sprintf("%s %s (%s)", pick.Season, ordinal(int(pick.Round)), l.teamName(int(pick.RosterID)))
}

func roundName(season, round int) string {
	return strconv.Itoa(season) + " " + ordinal(round)
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// --- Open trades ---

// openTrades returns the offers that can still be accepted, and the accepted trades in
// review. Sleeper goes on listing an offer that has expired as proposed.
func (l *tradeLeague) openTrades(now time.Time) []sleeper.Transaction {
	var open []sleeper.Transaction
	for i := range l.Open {
		txn := &l.Open[i]
		expires, limited := txn.Settings["expires_at"].(float64) // unix seconds
		isOffer := txn.Status == txnStatusProposed && (!limited || now.Before(time.Unix(int64(expires), 0)))
		if txn.Type == txnTypeTrade && (isOffer || txn.Status == txnStatusPending) {
			open = append(open, *txn)
		}
	}
	return open
}

// creatorTeam returns which team in a trade proposed it, or 0.
func (l *tradeLeague) creatorTeam(txn *sleeper.Transaction) int {
	for i := range l.Rosters {
		rosterID := int(l.Rosters[i].RosterID)
		if slices.Contains(txn.RosterIDs, rosterID) && sleeper.RosterOf(l.Rosters[i:i+1], string(txn.Creator)) == 0 {
			return rosterID
		}
	}
	return 0
}

// describeTrade names an open trade by its id, its state and its teams.
func (l *tradeLeague) describeTrade(txn *sleeper.Transaction) string {
	creator := l.creatorTeam(txn)
	teams := func(except int) string {
		names := make([]string, 0, len(txn.RosterIDs))
		for _, rosterID := range txn.RosterIDs {
			if rosterID != except {
				names = append(names, l.teamName(rosterID))
			}
		}
		return strings.Join(names, " and ")
	}
	switch {
	case txn.Status == txnStatusPending:
		return fmt.Sprintf("accepted trade %s between %s, which is in review", txn.TxnID, teams(0))
	case creator == l.MyRosterID:
		return fmt.Sprintf("your open offer %s to %s", txn.TxnID, teams(creator))
	case creator != 0:
		return fmt.Sprintf("open offer %s from %s", txn.TxnID, l.teamName(creator))
	default:
		return fmt.Sprintf("open offer %s between %s", txn.TxnID, teams(0))
	}
}
