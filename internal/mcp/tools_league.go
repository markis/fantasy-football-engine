package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
)

type userArgs struct {
	User string `json:"username_or_user_id"`
}

type userLeaguesArgs struct {
	UserID string `json:"user_id"`
	Season string `json:"season,omitempty" jsonschema:"Defaults to the current season"`
	Full   bool   `json:"full,omitempty"   jsonschema:"Return Sleeper's raw league objects instead of the format summary"`
}

// leagueArg is for a tool about one league.
type leagueArg struct {
	LeagueID string `json:"league_id"`
}

type leagueWeekArgs struct {
	leagueArg

	Week int `json:"week"`
}

type leagueRostersArgs struct {
	leagueArg

	RosterID       int  `json:"roster_id,omitempty"       jsonschema:"Only this roster"`
	IncludePlayers bool `json:"include_players,omitempty" jsonschema:"Resolve every roster player to name, position and trade value in player_details. A player without a ranking has no trade_value"`
	Limit          int  `json:"limit,omitempty"           jsonschema:"Teams per page with include_players, about 4 KB each"`
	Offset         int  `json:"offset,omitempty"`
	superflexArg
}

type leagueTransactionsArgs struct {
	leagueWeekArgs

	Type   string `json:"type,omitempty"   jsonschema:"Only \"trade\", \"waiver\", \"free_agent\" or \"commissioner\" moves; all types when empty"`
	Limit  int    `json:"limit,omitempty"  jsonschema:"At most 500; a week can hold 100+ failed waiver claims"`
	Offset int    `json:"offset,omitempty"`
	envelopeArg
}

// registerLeagueTools registers the NFL state tool and the Sleeper league, user and
// draft passthrough tools (absorbed from the old stdio MCP).
func (s *Server) registerLeagueTools() {
	addTool(s, &sdk.Tool{
		Name:        "get_nfl_state",
		Description: "Get the current NFL state (week, season, season type).",
		Annotations: readOnly,
	}, func(ctx context.Context, _ noArgs) (any, error) {
		return s.query.GetNFLState(ctx)
	})
	addTool(s, &sdk.Tool{
		Name:        "get_user_info",
		Description: "Fetch Sleeper user info by username or user ID.",
		Annotations: readOnly,
	}, func(ctx context.Context, in userArgs) (any, error) {
		return s.query.GetUserInfo(ctx, in.User)
	})
	addTool(s, &sdk.Tool{
		Name: "get_user_leagues",
		Description: "Fetch a Sleeper user's leagues for a season (sport nfl). Each league carries its id, " +
			"name, format (dynasty/redraft, teams, scoring) and roster slots. Reception bonuses for RB/WR or by " +
			"length, first-down points and points per attempt are listed only when they are not 0. Set full=true " +
			"for Sleeper's raw league objects, with every setting and scoring value.",
		InputSchema: argSchema[userLeaguesArgs](map[string]any{"full": false}),
		Annotations: readOnly,
	}, func(ctx context.Context, in userLeaguesArgs) (any, error) {
		if in.Full {
			return s.query.GetUserLeagues(ctx, in.UserID, in.Season)
		}
		return s.query.GetUserLeagueSummaries(ctx, in.UserID, in.Season)
	})
	addTool(s, &sdk.Tool{
		Name:        "get_league_info",
		Description: "Fetch Sleeper league info (settings, roster positions, scoring).",
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueArg) (any, error) {
		return s.query.GetLeagueInfo(ctx, in.LeagueID)
	})
	rosters := argSchema[leagueRostersArgs](map[string]any{
		paramIncludePlayers: false, paramLimit: query.DefaultRosterPage, paramOffset: 0,
	})
	rosters.Properties[paramSuperflex].Description += ". Only used with include_players"
	addTool(s, &sdk.Tool{
		Name: "get_league_rosters",
		Description: "Fetch all rosters for a Sleeper league, or one by roster_id. The players, starters, taxi " +
			"and reserve fields hold Sleeper player IDs; set include_players to also resolve every ID to a name, " +
			"position and trade value in player_details, instead of calling get_players per roster. Without a " +
			"roster_id that returns a page of the league as {items,total,offset,next_offset}. To compare the " +
			"teams, evaluate_league takes one call.",
		InputSchema: rosters,
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueRostersArgs) (any, error) {
		switch {
		case !in.IncludePlayers:
			return s.query.GetLeagueRostersFor(ctx, in.LeagueID, in.RosterID)
		case in.RosterID > 0:
			return s.query.GetLeagueRosterWithPlayers(ctx, in.LeagueID, in.RosterID, in.Superflex)
		default:
			return s.query.GetLeagueRostersWithPlayers(ctx, in.LeagueID, in.Limit, in.Offset, in.Superflex)
		}
	})
	addTool(s, &sdk.Tool{
		Name:        "get_league_users",
		Description: "Fetch all managers (users) for a Sleeper league.",
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueArg) (any, error) {
		return s.query.GetLeagueUsers(ctx, in.LeagueID)
	})
	addTool(s, &sdk.Tool{
		Name:        "get_league_matchups",
		Description: "Fetch matchups for a Sleeper league in a given week.",
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueWeekArgs) (any, error) {
		return s.query.GetLeagueMatchups(ctx, in.LeagueID, in.Week)
	})
	addTool(s, &sdk.Tool{
		Name: "get_league_transactions",
		Description: "Fetch transactions (trades, waivers and free agent moves) for a Sleeper league in a given week: " +
			"adds, drops, draft picks, FAAB moved in a trade (waiver_budget) and any failure note, newest first. " +
			"Returns only the 10 newest by default, and waiver claims can fill them all: set type to look for " +
			"trades, raise limit, or pass envelope=true for {items,total,offset,next_offset} instead of a bare list.",
		InputSchema: argSchema[leagueTransactionsArgs](map[string]any{
			paramLimit: defaultRestTxnRows, paramOffset: 0, paramEnvelope: false,
		}),
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueTransactionsArgs) (any, error) {
		page, err := s.query.LeagueTransactionSummaries(ctx, in.LeagueID, in.Week, in.Type, in.Limit, in.Offset)
		if err != nil {
			return nil, err
		}
		return pageOrItems(page, in.Envelope), nil
	})
	addTool(s, &sdk.Tool{
		Name:        "get_league_drafts",
		Description: "Fetch drafts for a Sleeper league.",
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueArg) (any, error) {
		return s.query.GetLeagueDrafts(ctx, in.LeagueID)
	})
	addTool(s, &sdk.Tool{
		Name:        "get_league_traded_picks",
		Description: "Fetch traded picks for a Sleeper league.",
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueArg) (any, error) {
		return s.query.GetLeagueTradedPicks(ctx, in.LeagueID)
	})
}
