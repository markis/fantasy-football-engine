package query

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

var errNoCurrentWeek = errors.New("cannot tell the current NFL week: pass the week")

// lineupFields are the fields of a player's profile that a lineup shows.
var lineupFields = [...]string{colFullName, colPosition, colTeam, colInjuryStatus}

// GetLineup returns one team's week in a league: its record, points and opponent,
// and every player with the slot they fill, injury status and points. The week is
// the current one unless week is positive. Starters and points are those of that
// week, but taxi and reserve are today's: Sleeper keeps no others.
func (s *Service) GetLineup(ctx context.Context, leagueID, userID string, week int) (map[string]any, error) {
	if week <= 0 {
		week = s.sleeper.CurrentWeek(ctx)
	}
	if week <= 0 {
		return nil, errNoCurrentWeek
	}
	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	mine := sleeper.RosterOf(rosters, userID)
	if mine < 0 {
		return nil, fmt.Errorf("%w for user %s in league %s", errRosterNotFound, userID, leagueID)
	}
	users, err := s.sleeper.GetLeagueUsers(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	matchups, err := s.sleeper.GetLeagueMatchups(ctx, leagueID, week)
	if err != nil {
		return nil, err
	}

	team := rosters[mine]
	own, opposing := findMatchup(matchups, team.RosterID)
	if own != nil && len(own.Players) > 0 {
		team.Players, team.Starters = own.Players, own.Starters
	}
	players, err := s.lineupPlayers(ctx, &team, own)
	if err != nil {
		return nil, err
	}

	result := teamWeek(&team, userID, users, own)
	result[colLeagueID] = leagueID
	result["week"] = week
	result["players"] = players
	if empty := countEmptySlots(team.Starters); empty > 0 {
		result["empty_starter_slots"] = empty
	}
	result["opponent"] = nil
	if opposing != nil {
		for i := range rosters {
			if rosters[i].RosterID == opposing.RosterID {
				result["opponent"] = teamWeek(&rosters[i], util.StrOrEmpty(rosters[i].OwnerID.Ptr()), users, opposing)
			}
		}
	}
	return result, nil
}

// findMatchup returns a team's entry in the matchups of a week, then that of the
// team it plays. Both can be nil: a team can have a week off.
func findMatchup(matchups []sleeper.Matchup, rosterID sleeper.FlexInt) (*sleeper.Matchup, *sleeper.Matchup) {
	i := slices.IndexFunc(matchups, func(m sleeper.Matchup) bool { return m.RosterID == rosterID })
	if i < 0 {
		return nil, nil
	}
	own := &matchups[i]
	if own.MatchupID == nil {
		return own, nil
	}
	for j := range matchups {
		if j != i && matchups[j].MatchupID != nil && *matchups[j].MatchupID == *own.MatchupID {
			return own, &matchups[j]
		}
	}
	return own, nil
}

// teamWeek describes a team without its players. userID is the owner or a
// co-manager, and matchup is nil in a week without one.
func teamWeek(roster *sleeper.Roster, userID string, users []sleeper.User, matchup *sleeper.Matchup) map[string]any {
	team := map[string]any{colUserID: userID, colRosterID: roster.RosterID}
	user, owner := findUser(users, userID), findUser(users, util.StrOrEmpty(roster.OwnerID.Ptr()))
	putFlexString(team, "display_name", user.DisplayName)
	// The name of a team is on its manager's profile in the league, or on the roster.
	name := cmp.Or(
		mapString(user.Metadata, colTeamName), mapString(owner.Metadata, colTeamName), mapString(roster.Metadata, colTeamName))
	if name != "" {
		team[colTeamName] = name
	}
	if record := roster.Record(); record != "" {
		team["record"] = record
	}
	if matchup != nil && matchup.Score() != nil {
		team[colPoints] = *matchup.Score()
	}
	return team
}

// findUser returns a user of a league, or one without a name if the league does
// not list them.
func findUser(users []sleeper.User, userID string) sleeper.User {
	for i := range users {
		if userID != "" && util.StrOrEmpty(users[i].UserID.Ptr()) == userID {
			return users[i]
		}
	}
	return sleeper.User{}
}

func countEmptySlots(starters []string) int {
	empty := 0
	for _, id := range starters {
		if id == sleeper.EmptySlot {
			empty++
		}
	}
	return empty
}

// lineupPlayers returns the players of a team: the starters in the order of the
// lineup, then the bench, the taxi squad and the reserve.
func (s *Service) lineupPlayers(ctx context.Context, team *sleeper.Roster, matchup *sleeper.Matchup) ([]map[string]any, error) {
	ids := slices.DeleteFunc(slices.Clone([]string(team.Starters)), func(id string) bool { return id == sleeper.EmptySlot })
	for _, slot := range []string{sleeper.SlotBench, sleeper.SlotTaxi, sleeper.SlotReserve} {
		for _, id := range team.Players {
			if team.Slot(id) == slot {
				ids = append(ids, id)
			}
		}
	}
	profiles, err := s.playerProfiles(ctx, ids)
	if err != nil {
		return nil, err
	}

	players := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		player := map[string]any{colPlayerID: id, "slot": team.Slot(id)}
		profile, ok := profiles[id]
		if !ok {
			player[statusFound] = false
		}
		for _, field := range lineupFields {
			if value, ok := profile[field]; ok {
				player[field] = value
			}
		}
		if matchup != nil {
			if points, ok := matchup.PlayersPoints[id]; ok {
				player[colPoints] = points
			}
		}
		players = append(players, player)
	}
	return players, nil
}
