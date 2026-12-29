package mcp

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
)

// teamArgs name a team of a league by its manager, see teamSchema.
type teamArgs struct {
	LeagueID string `json:"league_id"`
	UserID   string `json:"user_id,omitempty"`
}

// superflexArg is for a tool that prices the players of a league.
type superflexArg struct {
	Superflex *bool `json:"superflex,omitempty" jsonschema:"Whether the league can start two quarterbacks. Omit it to use the league's own format; without a league it is false. Ignored for a league with a configured FantasyCalc market, which decides the format"`
}

type lineupArgs struct {
	teamArgs

	Week int `json:"week,omitempty" jsonschema:"NFL week; omit it for the current one. For a past week, taxi and reserve are still those of today"`
}

type rosterValueArgs struct {
	teamArgs
	superflexArg
}

type tradeArgs struct {
	Give     []string `json:"give"                jsonschema:"Players, by name or Sleeper player ID, and draft picks, one per item. A pick is \"2027 1st\", or \"2027 early 1st\" (early, mid or late) if its place in the round is known"`
	Get      []string `json:"get"`
	LeagueID string   `json:"league_id,omitempty"`
	superflexArg
}

type leagueValueArgs struct {
	LeagueID       string   `json:"league_id"`
	UserIDs        []string `json:"user_ids,omitempty"        jsonschema:"Sleeper user IDs to price; omit for every team in the league"`
	RosterID       int      `json:"roster_id,omitempty"       jsonschema:"Price only this roster; cannot be combined with user_ids"`
	IncludePlayers bool     `json:"include_players,omitempty" jsonschema:"Return each team's full roster instead of its top_players, about 3 KB per team"`
	TopPlayers     int      `json:"top_players,omitempty"     jsonschema:"Players per team without include_players, at most 10"`
	superflexArg
}

// teamSchema returns the schema for a tool that takes teamArgs. Without a configured
// user, a call has to name one.
func teamSchema[In any](s *Server) *jsonschema.Schema {
	if s.cfg.DefaultUserID != "" {
		return argSchema[In](map[string]any{paramUserID: s.cfg.DefaultUserID})
	}
	schema := argSchema[In](nil)
	schema.Required = append(schema.Required, paramUserID)
	return schema
}

// registerTeamTools registers the lineup, roster and trade assessment tools.
func (s *Server) registerTeamTools() {
	addTool(s, &sdk.Tool{
		Name: "get_lineup",
		Description: "Get a fantasy team's week in one call: who starts, who sits, who is hurt and who the opponent is. " +
			"Every player has a name, position, NFL team, slot, injury_status and points, and both teams have their " +
			"record and points. No other call is needed for the current week, the rosters, the matchup or the names. " +
			"slot (starter, bench, taxi or reserve) is where the manager put the player, and only injury_status is an " +
			"NFL designation. empty_starter_slots counts lineup spots without a player. opponent is null in a week " +
			"without a matchup; pass its user_id for that team's players.",
		InputSchema: teamSchema[lineupArgs](s),
		Annotations: readOnly,
	}, func(ctx context.Context, in lineupArgs) (any, error) {
		return s.query.GetLineup(ctx, in.LeagueID, in.UserID, in.Week)
	})
	addTool(s, &sdk.Tool{
		Name: "evaluate_roster",
		Description: "Get a user's roster in a league with trade values, and what it adds up to: value_by_position, " +
			"age_bands, win_now (the value today) and future (what is left of it as the players age). zone is the " +
			"team's place among all teams of the league by those two: CONTENDER, WIN-NOW-AGING, FRINGE/RETOOL (the " +
			"middle), REBUILDING or TANKING. Quote these instead of adding up players. " + descValueSource +
			"The totals leave such players out. " +
			"Returns data only — the agent does the reasoning.",
		InputSchema: teamSchema[rosterValueArgs](s),
		Annotations: readOnly,
	}, func(ctx context.Context, in rosterValueArgs) (any, error) {
		return s.query.EvaluateRoster(ctx, in.LeagueID, in.UserID, in.Superflex)
	})

	trade := argSchema[tradeArgs](nil)
	trade.Properties[paramGet].Description = trade.Properties[paramGive].Description
	addTool(s, &sdk.Tool{
		Name: "evaluate_trade",
		Description: "Evaluate a dynasty trade proposal. Returns structured data: both sides' players and draft " +
			"picks with trade values, totals, value_delta, and a recommendation. " + descValueSource +
			"A pick names the tier it is priced as: tier_assumed marks a mid pick that was given without one, and " +
			"any is one price for the whole round. A name that fits several players of the source returns them " +
			"as candidates. If an item has no trade value, there is no value_delta and the recommendation is " +
			"incomplete. The agent does the reasoning.",
		InputSchema: trade,
		Annotations: readOnly,
	}, func(ctx context.Context, in tradeArgs) (any, error) {
		return s.query.EvaluateTrade(ctx, in.Give, in.Get, in.LeagueID, in.Superflex)
	})

	league := argSchema[leagueValueArgs](map[string]any{
		paramIncludePlayers: false,
		"top_players":       query.DefaultTopPlayers,
	})
	league.Properties[paramUserIDs].MaxItems = new(maxLeagueUsers)
	addTool(s, &sdk.Tool{
		Name: "evaluate_league",
		Description: "Evaluate several teams in a league with trade values in one call, instead of calling " +
			"evaluate_roster once per team. Each entry has the roster_id, the totals, the zone and the " +
			"top_players by trade value. " + descNoValue + "The totals leave such players out. " +
			"Set include_players for what evaluate_roster returns, with every player. " +
			"Pass user_ids for only those managers; a manager without a roster reports found=false. roster_id " +
			"returns only that team; it cannot be combined with user_ids. The zone always compares with every " +
			"team of the league.",
		InputSchema: league,
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueValueArgs) (any, error) {
		return s.query.EvaluateLeague(ctx, in.LeagueID, query.LeagueEvaluationOptions{
			UserIDs:        in.UserIDs,
			RosterID:       in.RosterID,
			IncludePlayers: in.IncludePlayers,
			TopPlayers:     in.TopPlayers,
			Superflex:      in.Superflex,
		})
	})
}
