package query

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

// studyRosters says who has which player in the leagues where a user still plays.
type studyRosters struct {
	userID  string
	leagues []studyLeague
	skipped []skippedLeague
}

// studyLeague holds the ids of the user's own players and those of all teams.
type studyLeague struct {
	id, name    string
	mine, taken map[string]bool
	positions   map[string]bool
}

// skippedLeague is a league whose news does not matter to the user, and why.
type skippedLeague struct {
	id, name, reason string
}

// studyRosters reads the teams of a user from Sleeper. A team without players or out
// of the race is left out, as is a finished league that starts over next season. A
// league whose teams cannot be read is only marked if there are others.
func (s *Service) studyRosters(ctx context.Context, userID string) (*studyRosters, error) {
	leagues, err := s.currentLeagues(ctx, userID)
	if err != nil {
		return nil, err
	}
	rosters := make([][]sleeper.Roster, len(leagues))
	failures := make([]error, len(leagues))
	var g errgroup.Group
	g.SetLimit(8)
	for i := range leagues {
		if !seasonOver(&leagues[i]) {
			g.Go(func() error {
				rosters[i], failures[i] = s.sleeper.GetLeagueRosters(ctx, string(leagues[i].LeagueID))
				return failures[i]
			})
		}
	}
	failure := g.Wait()

	result := &studyRosters{userID: userID}
	for i := range leagues {
		id := string(leagues[i].LeagueID)
		name := util.StrOr((*string)(leagues[i].Name), id)
		mine := sleeper.RosterOf(rosters[i], userID)
		reason := ""
		switch {
		case seasonOver(&leagues[i]):
			reason = "season over"
		case failures[i] != nil:
			reason = "rosters unavailable"
		case mine < 0:
			reason = "no team"
		case rosters[i][mine].EliminatedWeek() > 0:
			reason = fmt.Sprintf("eliminated in week %d", rosters[i][mine].EliminatedWeek())
		case len(rosters[i][mine].Players) == 0:
			reason = "no players"
		}
		if reason != "" {
			result.skipped = append(result.skipped, skippedLeague{id, name, reason})
			continue
		}
		result.leagues = append(result.leagues, studyLeague{
			id: id, name: name,
			mine:      idSet(collectOwnedPlayerIDs(rosters[i][mine : mine+1])),
			taken:     idSet(collectOwnedPlayerIDs(rosters[i])),
			positions: startablePositions(leagues[i].RosterPositions),
		})
	}
	if failure != nil && len(result.leagues) == 0 {
		return nil, fmt.Errorf("no league with rosters: %w", failure)
	}
	return result, nil
}

// seasonOver tells whether a league has ended for good. The teams of a dynasty go on.
func seasonOver(league *sleeper.League) bool {
	return util.StrOrEmpty((*string)(league.Status)) == "complete" && !league.KeepsPlayers()
}

// currentLeagues returns the leagues of a user. Between two seasons Sleeper is at the
// next one already, and a league that keeps its players but has not been renewed only
// exists in the last one.
func (s *Service) currentLeagues(ctx context.Context, userID string) ([]sleeper.League, error) {
	season := s.sleeper.CurrentSeason(ctx)
	leagues, err := s.sleeper.GetUserLeagues(ctx, userID, season)
	if err != nil {
		return nil, err
	}
	state, err := s.sleeper.GetNFLState(ctx)
	year, yearErr := strconv.Atoi(season)
	if err != nil || yearErr != nil || state.SeasonType != "off" {
		return leagues, nil //nolint:nilerr // without the state it is taken for the season itself
	}
	last, err := s.sleeper.GetUserLeagues(ctx, userID, strconv.Itoa(year-1))
	if err != nil {
		return nil, err
	}
	for i := range last {
		renewed := slices.ContainsFunc(leagues, func(l sleeper.League) bool {
			return util.StrOrEmpty((*string)(l.PreviousLeagueID)) == string(last[i].LeagueID)
		})
		if last[i].KeepsPlayers() && !renewed {
			leagues = append(leagues, last[i])
		}
	}
	return leagues, nil
}

func idSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// slotPositions maps each Sleeper lineup slot to the player positions it can start.
var slotPositions = map[string][]string{
	"QB":         {"QB"},
	"RB":         {"RB"},
	"WR":         {"WR"},
	"TE":         {"TE"},
	"FLEX":       {"RB", "WR", "TE"},
	"SUPER_FLEX": {"QB", "RB", "WR", "TE"},
	"REC_FLEX":   {"WR", "TE"},
	"WRRB_FLEX":  {"RB", "WR"},
	"K":          {"K"},
	"DEF":        {"DEF"},
	"DL":         {"DL"},
	"LB":         {"LB"},
	"DB":         {"DB"},
	"IDP_FLEX":   {"DL", "LB", "DB"},
}

// startablePositions returns the player positions that a league's lineup slots can start,
// defaulting to QB, RB, WR and TE when Sleeper lists no slots.
func startablePositions(slots []string) map[string]bool {
	allowed := map[string]bool{}
	for _, slot := range slots {
		for _, pos := range slotPositions[strings.ToUpper(strings.TrimSpace(slot))] {
			allowed[pos] = true
		}
	}
	if len(allowed) == 0 {
		return map[string]bool{"QB": true, "RB": true, "WR": true, "TE": true}
	}
	return allowed
}

// of returns the names of the leagues where the user has a player, and of those where
// the player is a free agent whom a lineup slot can start at one of the positions.
func (r *studyRosters) of(playerID string, positions ...string) ([]string, []string) {
	var mine, free []string
	for i := range r.leagues {
		switch league := &r.leagues[i]; {
		case league.mine[playerID]:
			mine = append(mine, league.name)
		case !league.taken[playerID] && slices.ContainsFunc(positions, func(at string) bool { return league.positions[at] }):
			free = append(free, league.name)
		}
	}
	return mine, free
}

// rostered returns the ids of all players on a team of the leagues.
func (r *studyRosters) rostered() []string {
	all := map[string]bool{}
	for i := range r.leagues {
		for id := range r.leagues[i].taken {
			all[id] = true
		}
	}
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	return ids
}

// describe returns the leagues as the tool shows them.
func (r *studyRosters) describe() map[string]any {
	leagues := make([]map[string]any, len(r.leagues))
	for i := range r.leagues {
		league := &r.leagues[i]
		leagues[i] = map[string]any{colLeagueID: league.id, colName: league.name, "players": len(league.mine)}
	}
	result := map[string]any{colUserID: r.userID, colLeagues: leagues}
	if len(r.skipped) > 0 {
		skipped := make([]map[string]any, len(r.skipped))
		for i, league := range r.skipped {
			skipped[i] = map[string]any{colLeagueID: league.id, colName: league.name, "reason": league.reason}
		}
		result["skipped_leagues"] = skipped
	}
	return result
}
