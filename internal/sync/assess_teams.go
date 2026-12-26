package sync

import (
	"context"
	"fmt"
	"log/slog"

	"ff-engine/internal/db"
	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

const fantasyCalcSource = "FantasyCalc"

// TeamAssessor runs the weekly dynasty team-state assessment.
type TeamAssessor struct {
	pool    *db.Pool
	sleeper *sleeper.Client
	userID  string
	leagues map[string]models.LeagueFormat
}

// NewTeamAssessor creates a new team assessor.
func NewTeamAssessor(pool *db.Pool, sleeperClient *sleeper.Client) *TeamAssessor {
	return &TeamAssessor{pool: pool, sleeper: sleeperClient}
}

// SetOwner sets the Sleeper user whose teams are assessed and their leagues.
func (a *TeamAssessor) SetOwner(userID string, leagues map[string]models.LeagueFormat) {
	a.userID = userID
	a.leagues = leagues
}

// TeamAssessResult is the result of a team assessment.
type TeamAssessResult struct {
	LeaguesAssessed int    `json:"leaguesAssessed"`
	Status          string `json:"status"`
}

// valuationTarget resolves the ranking source, market, and superflex column
// flag for a league format. Leagues mapped to a FantasyCalc market use that
// market's format-specific trade_value; unmapped leagues fall back to Dynasty
// Daddy market 14 and use sf_trade_value for 2QB/Superflex leagues.
func valuationTarget(lf *models.LeagueFormat) (string, int, bool) {
	if lf.Market != nil {
		return fantasyCalcSource, *lf.Market, false
	}
	return defaultRankingsSource, defaultRankingsMarket, lf.NumQbs >= 2
}

// Assess runs the team assessment for all configured dynasty leagues. A league
// that fails is logged; Assess returns an error if every league fails or ctx ends.
func (a *TeamAssessor) Assess(ctx context.Context) (*TeamAssessResult, error) {
	result := &TeamAssessResult{Status: "ok"}

	var outcomes util.BatchErrors
	for leagueID, lf := range a.leagues {
		if ctx.Err() != nil {
			break
		}
		if lf.Type == models.LeagueTypeRedraft {
			continue // draft-prep mode
		}

		rosters, err := a.sleeper.GetLeagueRosters(ctx, leagueID)
		if err != nil {
			slog.Warn("get rosters for assessment", "league", leagueID, "err", err)
			outcomes.Record(err)
			continue
		}

		mine := sleeper.RosterOf(rosters, a.userID)
		if mine < 0 {
			slog.Warn("no roster of the user in league", "league", leagueID, "user", a.userID)
			continue
		}

		source, market, useSF := valuationTarget(&lf)
		teams, err := a.valueTeams(ctx, rosters, source, market, useSF)
		outcomes.Record(err)
		if err != nil {
			slog.Warn("value players", "league", leagueID, "err", err)
			continue
		}

		standing := models.RankTeams(teams)[mine]
		slog.Info("team assessment",
			"league", lf.Name,
			"league_id", leagueID,
			"source", source,
			"market", market,
			"sf", useSF,
			"win_now", teams[mine].WinNow,
			"win_now_rank", standing.WinNowRank,
			"future", teams[mine].Future,
			"future_rank", standing.FutureRank,
			"teams", len(teams),
			"zone", standing.Zone,
		)
		result.LeaguesAssessed++
	}

	slog.Info("team assessment complete", "leagues", result.LeaguesAssessed)
	return result, outcomes.Err(ctx, "assess teams")
}

// valueTeams returns the value of every roster of a league, in the order given.
func (a *TeamAssessor) valueTeams(
	ctx context.Context,
	rosters []sleeper.Roster,
	source string,
	market int,
	useSF bool,
) ([]models.TeamValue, error) {
	var players []string
	for i := range rosters {
		players = append(players, rosters[i].Players...)
	}
	valuation, err := a.valuePlayers(ctx, players, source, market, useSF)
	if err != nil {
		return nil, err
	}
	teams := make([]models.TeamValue, len(rosters))
	for i := range rosters {
		for _, sid := range rosters[i].Players {
			if pv := valuation[sid]; pv != nil {
				teams[i].Add(pv.tradeValue, pv.position, pv.age)
			}
		}
	}
	return teams, nil
}

type playerValuation struct {
	sleeperID  string
	fullName   string
	position   string
	age        *int
	tradeValue float64
}

// valuePlayers looks up the values of the given players. It returns an error
// rather than some of them, because a missing value counts as 0.
func (a *TeamAssessor) valuePlayers(
	ctx context.Context,
	playerIDs []string,
	source string,
	market int,
	useSF bool,
) (map[string]*playerValuation, error) {
	result := make(map[string]*playerValuation)
	if len(playerIDs) == 0 {
		return result, nil
	}

	rows, err := a.pool.Query(ctx, `
		SELECT p.sleeper_player_id, p.full_name, p.position, p.age,
		       r.trade_value, r.sf_trade_value, r.redraft_value
		FROM player p
		LEFT JOIN player_ranking r ON r.player_id = p.id AND r.source = $1 AND r.market = $2
		WHERE p.sleeper_player_id = ANY($3)
	`, source, market, playerIDs)
	if err != nil {
		return nil, fmt.Errorf("query player values: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var pv playerValuation
		var fullName, position *string
		var age *int
		var tradeValue, sfTradeValue, redraftValue *int
		if err := rows.Scan(&pv.sleeperID, &fullName, &position, &age, &tradeValue, &sfTradeValue, &redraftValue); err != nil {
			return nil, fmt.Errorf("scan player value: %w", err)
		}
		if fullName != nil {
			pv.fullName = *fullName
		}
		if position != nil {
			pv.position = *position
		}
		pv.age = age
		selected := tradeValue
		if useSF {
			selected = sfTradeValue
		}
		if selected != nil {
			pv.tradeValue = float64(*selected)
		}
		result[pv.sleeperID] = &pv
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate player values: %w", err)
	}
	return result, nil
}
