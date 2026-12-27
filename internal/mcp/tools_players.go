package mcp

import (
	"context"
	"fmt"

	"ff-engine/internal/query"
)

// descPageEnvelope describes the opt-in pagination envelope.
const descPageEnvelope = "Return {items,total,offset,next_offset} instead of a bare list"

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

// registerPlayerTools registers the player and valuation tools.
func (s *Server) registerPlayerTools() {
	s.registerTool(Tool{
		Name: "search_players",
		Description: "Search NFL players by a part of their name, with optional position filter. Returns the same " +
			"profiles as get_player.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramQuery:    map[string]any{schemaType: schemaTypeString},
				paramPosition: map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				paramLimit:    map[string]any{schemaType: schemaTypeInteger, schemaDefault: 25},
			},
			schemaRequired: []string{paramQuery},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := getStr(args, "query")
			limit := getInt(args, "limit", 25)
			return s.query.SearchPlayers(ctx, q, positionArg(args), limit)
		},
	})

	s.registerTool(Tool{
		Name: "get_player",
		Description: "Get a player's full profile by name or Sleeper player ID: team, position, age, years_exp, status, " +
			"depth_chart_position and injury_status, which is null when no injury is listed. " + descUnclearName,
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerID: map[string]any{schemaType: schemaTypeString, schemaDescription: descPlayerRef},
			},
			schemaRequired: []string{paramPlayerID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			pid := getStr(args, paramPlayerID)
			return s.query.GetPlayer(ctx, pid)
		},
	})

	s.registerTool(Tool{
		Name: "get_players",
		Description: "Get full player profiles for several players in one call, by name or Sleeper player ID, " +
			"instead of calling get_player once per player. Returns one profile per requested player, in the same " +
			"order; one that is unknown reports found=false. " + descUnclearName + " At most 100 players.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"ids": map[string]any{
					schemaType:        schemaTypeArray,
					schemaItems:       map[string]any{schemaType: schemaTypeString},
					schemaDescription: "Names or Sleeper player IDs, in the order the profiles are wanted",
					schemaMinItems:    1,
					schemaMaxItems:    100,
				},
			},
			schemaRequired: []string{"ids"},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetPlayers(ctx, toStrSlice(args["ids"]))
		},
	})

	s.registerTool(Tool{
		Name: "get_rankings",
		Description: "Get dynasty trade value rankings, one page at a time. Sources: " +
			"FantasyCalc (market 1 = 12-team 1QB, 2 = 12-team superflex, 3 = 10-team superflex), " +
			"Dynasty Daddy (market 14), KeepTradeCut (market 0), FantasyPros ECR (market 1). " +
			"If only source is given, market is derived (FantasyCalc: 1); if only market is given, " +
			"source is derived. With no args, defaults to Dynasty Daddy market 14. " +
			"superflex applies to Dynasty Daddy and KeepTradeCut only: for FantasyCalc choose market 2 or 3 " +
			"instead, and FantasyPros ECR always returns its standard ranks. " +
			"Rows sort by trade_value desc, or for FantasyPros by its rank (asc). " +
			"Returns a bare list by default, as before; pass envelope=true for {items,total,offset,next_offset}. " +
			"limit is capped at 500.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				"limit":        map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15, schemaDescription: "Rows per page, at most 500"},
				paramOffset:    map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0, schemaDescription: "Rows to skip before this page"},
				"source":       map[string]any{schemaType: schemaTypeString},
				"market":       map[string]any{schemaType: schemaTypeInteger},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDefault: false},
				paramEnvelope: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: descPageEnvelope,
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			limit := getInt(args, "limit", 15)
			offset := getInt(args, "offset", 0)
			superflex := getBool(args, paramSuperflex)
			source, market, ok := resolveRankingsSourceMarket(args)
			if !ok {
				return nil, fmt.Errorf("%w: source=%v market=%v", errInvalidRankingsSourceMarket, args["source"], args["market"])
			}
			page, err := s.query.GetRankings(ctx, positionArg(args), limit, offset, source, market, superflex)
			if err != nil {
				return nil, err
			}
			return pageOrItems(page, getBoolDefault(args, paramEnvelope, false)), nil
		},
	})

	s.registerTool(Tool{
		Name: "get_trending_players",
		Description: "Get trending players (adds/drops) from Sleeper with name, position and team, sorted by trending count. " +
			"Returns a bare list by default; pass envelope=true for {items,total,offset,next_offset}. " +
			"Sleeper holds at most 200 per window.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"trend_type": map[string]any{schemaType: schemaTypeString, schemaDefault: "add"},
				paramLimit:   map[string]any{schemaType: schemaTypeInteger, schemaDefault: 25},
				paramOffset:  map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
				paramEnvelope: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: descPageEnvelope,
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			tt := getStr(args, "trend_type")
			limit := getInt(args, "limit", 25)
			offset := getInt(args, "offset", 0)
			page, err := s.query.GetTrendingPlayers(ctx, tt, limit, offset)
			if err != nil {
				return nil, err
			}
			return pageOrItems(page, getBoolDefault(args, paramEnvelope, false)), nil
		},
	})

	s.registerTool(Tool{
		Name: "get_free_agents",
		Description: "Get the best available players (unowned in the league), sorted by trade value desc, as " +
			"{items,total,offset,next_offset}, so every free agent at a position can be enumerated. " +
			descValueSource + "They are the same ones that evaluate_roster and evaluate_trade use for the league. " +
			"limit is capped at 500.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				paramLimit:     map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15},
				paramOffset:    map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descLeagueSuperflex},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			leagueID := getStr(args, paramLeagueID)
			limit := getInt(args, "limit", 15)
			offset := getInt(args, "offset", 0)
			superflex := optionalSuperflex(args)
			return s.query.GetFreeAgents(ctx, leagueID, positionArg(args), limit, offset, superflex)
		},
	})
}
