package mcp

import (
	"context"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
)

// envelopeArg is for a tool that returns a list in pages, see pageOrItems.
type envelopeArg struct {
	Envelope bool `json:"envelope,omitempty" jsonschema:"Return {items,total,offset,next_offset} instead of a bare list"`
}

// pageOrItems returns a page envelope only when the caller asked for it. The list
// tools returned a bare array before pagination, so that stays the default for
// existing clients.
func pageOrItems(page map[string]any, envelope bool) any {
	if envelope {
		return page
	}
	return query.PageItems(page)
}

// playerArg is for a tool about one player, see withPlayer.
type playerArg struct {
	PlayerID string `json:"player_id" jsonschema:"Name or Sleeper player ID, e.g. \"Josh Allen\" or \"4984\""`
}

// withPlayer runs a tool for the player in its player_id argument, which can be a
// name too. If that fits several players, the result lists them instead.
func (s *Server) withPlayer(ctx context.Context, player string, run func(playerID string) (any, error)) (any, error) {
	playerID, unclear, err := s.query.PlayerID(ctx, player)
	if err != nil {
		return nil, err
	}
	if unclear != nil {
		return unclear, nil
	}
	return run(playerID)
}

// positionArg filters players by position.
type positionArg struct {
	Position string `json:"position,omitempty" jsonschema:"Sleeper position code, e.g. QB, RB, WR, TE, K or DEF"`
}

// positionCode returns the position as Sleeper writes it. The player table stores its
// upper-case codes and queries match them exactly, so "qb" would find nobody.
func (a positionArg) positionCode() *string {
	code := strings.ToUpper(strings.TrimSpace(a.Position))
	return &code
}

type playerSearchArgs struct {
	Query string `json:"query"`
	positionArg
	Limit int `json:"limit,omitempty"`
}

type playersArgs struct {
	IDs []string `json:"ids" jsonschema:"Names or Sleeper player IDs, in the order the profiles are wanted"`
}

type rankingsArgs struct {
	Source string `json:"source,omitempty"`
	Market *int   `json:"market,omitempty"`
	positionArg
	Superflex bool `json:"superflex,omitempty"`
	Limit     int  `json:"limit,omitempty"     jsonschema:"Rows per page, at most 500"`
	Offset    int  `json:"offset,omitempty"    jsonschema:"Rows to skip before this page"`
	envelopeArg
}

type trendingArgs struct {
	TrendType string `json:"trend_type,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	envelopeArg
}

type freeAgentsArgs struct {
	LeagueID string `json:"league_id"`
	positionArg
	superflexArg
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// registerPlayerTools registers the player and valuation tools.
func (s *Server) registerPlayerTools() {
	addTool(s, &sdk.Tool{
		Name: "search_players",
		Description: "Search NFL players by a part of their name, with optional position filter. Returns the same " +
			"profiles as get_player.",
		InputSchema: argSchema[playerSearchArgs](map[string]any{paramLimit: 25}),
		Annotations: readOnly,
	}, func(ctx context.Context, in playerSearchArgs) (any, error) {
		return s.query.SearchPlayers(ctx, in.Query, in.positionCode(), in.Limit)
	})

	addTool(s, &sdk.Tool{
		Name: "get_player",
		Description: "Get a player's full profile by name or Sleeper player ID: team, position, age, years_exp, status, " +
			"depth_chart_position and injury_status, which is null when no injury is listed. " + descUnclearName,
		Annotations: readOnly,
	}, func(ctx context.Context, in playerArg) (any, error) {
		return s.query.GetPlayer(ctx, in.PlayerID)
	})

	players := argSchema[playersArgs](nil)
	players.Properties["ids"].MinItems = new(1)
	players.Properties["ids"].MaxItems = new(100)
	addTool(s, &sdk.Tool{
		Name: "get_players",
		Description: "Get full player profiles for several players in one call, by name or Sleeper player ID, " +
			"instead of calling get_player once per player. Returns one profile per requested player, in the same " +
			"order; one that is unknown reports found=false. " + descUnclearName + " At most 100 players.",
		InputSchema: players,
		Annotations: readOnly,
	}, func(ctx context.Context, in playersArgs) (any, error) {
		return s.query.GetPlayers(ctx, in.IDs)
	})

	addTool(s, &sdk.Tool{
		Name: "get_rankings",
		Description: "Get dynasty trade value rankings, one page at a time. Sources: " +
			"FantasyCalc (market 1 = 12-team 1QB, 2 = 12-team superflex, 3 = 10-team superflex), " +
			"Dynasty Daddy (market 14), KeepTradeCut (market 0), FantasyPros ECR (market 1). " +
			"If only source is given, market is derived (FantasyCalc: 1); if only market is given, " +
			"source is derived. With no args, defaults to Dynasty Daddy market 14. " +
			"superflex applies to Dynasty Daddy and KeepTradeCut only: for FantasyCalc choose market 2 or 3 " +
			"instead, and FantasyPros ECR always returns its standard ranks. " +
			"Rows sort by trade_value desc, or for FantasyPros by its rank (asc). " + descNoValue +
			"Returns a bare list by default, as before; pass envelope=true for {items,total,offset,next_offset}. " +
			"limit is capped at 500.",
		InputSchema: argSchema[rankingsArgs](map[string]any{
			paramSuperflex: false, paramLimit: 15, paramOffset: 0, paramEnvelope: false,
		}),
		Annotations: readOnly,
	}, func(ctx context.Context, in rankingsArgs) (any, error) {
		source, market, err := resolveRankingsSourceMarket(in.Source, in.Market)
		if err != nil {
			return nil, err
		}
		page, err := s.query.GetRankings(ctx, in.positionCode(), in.Limit, in.Offset, source, market, in.Superflex)
		if err != nil {
			return nil, err
		}
		return pageOrItems(page, in.Envelope), nil
	})

	addTool(s, &sdk.Tool{
		Name: "get_trending_players",
		Description: "Get trending players (adds/drops) from Sleeper with name, position and team, sorted by trending count. " +
			"Returns a bare list by default; pass envelope=true for {items,total,offset,next_offset}. " +
			"Sleeper holds at most 200 per window.",
		InputSchema: argSchema[trendingArgs](map[string]any{
			"trend_type": "add", paramLimit: 25, paramOffset: 0, paramEnvelope: false,
		}),
		Annotations: readOnly,
	}, func(ctx context.Context, in trendingArgs) (any, error) {
		page, err := s.query.GetTrendingPlayers(ctx, in.TrendType, in.Limit, in.Offset)
		if err != nil {
			return nil, err
		}
		return pageOrItems(page, in.Envelope), nil
	})

	addTool(s, &sdk.Tool{
		Name: "get_free_agents",
		Description: "Get the best available players (unowned in the league), sorted by trade value desc, as " +
			"{items,total,offset,next_offset}, so every free agent at a position can be enumerated. " +
			descValueSource + "They are the same ones that evaluate_roster and evaluate_trade use for the league. " +
			"limit is capped at 500.",
		InputSchema: argSchema[freeAgentsArgs](map[string]any{paramLimit: 15, paramOffset: 0}),
		Annotations: readOnly,
	}, func(ctx context.Context, in freeAgentsArgs) (any, error) {
		return s.query.GetFreeAgents(ctx, in.LeagueID, in.positionCode(), in.Limit, in.Offset, in.Superflex)
	})
}
