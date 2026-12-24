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

		myRoster := findRoster(rosters, a.userID)
		if myRoster == nil {
			slog.Warn("no roster of the user in league", "league", leagueID, "user", a.userID)
			continue
		}

		players := myRoster.Players
		source, market, useSF := valuationTarget(&lf)
		valuation, err := a.valuePlayers(ctx, players, source, market, useSF)
		outcomes.Record(err)
		if err != nil {
			slog.Warn("value players", "league", leagueID, "err", err)
			continue
		}

		winNow, future := scoreRoster(players, valuation)
		zone := classifyZone(winNow, future)
		slog.Info("team assessment",
			"league", lf.Name,
			"league_id", leagueID,
			"source", source,
			"market", market,
			"sf", useSF,
			"win_now", winNow,
			"future", future,
			"zone", zone,
		)
		result.LeaguesAssessed++
	}

	slog.Info("team assessment complete", "leagues", result.LeaguesAssessed)
	return result, outcomes.Err(ctx, "assess teams")
}

// findRoster returns the roster that the user owns, else one that they
// co-manage, or nil.
func findRoster(rosters []sleeper.Roster, userID string) *sleeper.Roster {
	var coManaged *sleeper.Roster
	for i := range rosters {
		ownerID := util.StrOrEmpty(rosters[i].OwnerID.Ptr())
		if ownerID == userID {
			return &rosters[i]
		}
		if coManaged == nil && contains(rosterCoOwnerIDs(&rosters[i], ownerID), userID) {
			coManaged = &rosters[i]
		}
	}
	return coManaged
}

type playerValuation struct {
	sleeperID  string
	fullName   string
	position   string
	age        *int
	tradeValue float64
}

func scoreRoster(players []string, valuation map[string]*playerValuation) (float64, float64) {
	var winNow, future float64
	for _, sid := range players {
		pv := valuation[sid]
		if pv == nil {
			continue
		}
		winNow += pv.tradeValue
		future += pv.tradeValue * models.AgeFactor(pv.position, pv.age)
	}
	return winNow, future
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

// classifyZone maps a roster's current (winNow) and age-retained (future)
// dynasty value to a competitive zone. Because models.AgeFactor is always in
// (0, 1.0], future <= winNow for every roster; REBUILDING is therefore
// identified by a modest current value paired with high youth retention
// (futureRatio = future / winNow >= 0.75).
func classifyZone(winNow, future float64) string {
	if winNow > 50000 && future > 40000 {
		return "CONTENDER"
	}
	if winNow > 40000 && future < 30000 {
		return "WIN-NOW-AGING"
	}
	if winNow < 20000 {
		return "TANKING"
	}
	if winNow < 30000 && future/winNow >= 0.75 {
		return "REBUILDING"
	}
	return "FRINGE/RETOOL"
}
