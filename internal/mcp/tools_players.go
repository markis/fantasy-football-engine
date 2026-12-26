package mcp

import (
	"context"
	"fmt"
)

// registerPlayerTools registers the player and valuation tools.
func (s *Server) registerPlayerTools() {
	s.registerTool(Tool{
		Name:        "search_players",
		Description: "Search NFL players by name, with optional position filter.",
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
		Name:        "get_player",
		Description: "Get a full player profile by Sleeper player ID.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerID: map[string]any{schemaType: schemaTypeString},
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
		Description: "Get full player profiles for several Sleeper player IDs in one call, instead of " +
			"calling get_player once per player. Returns one profile per requested ID, in the same order; " +
			"an ID with no player reports found=false. At most 100 IDs.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"ids": map[string]any{
					schemaType:        schemaTypeArray,
					schemaItems:       map[string]any{schemaType: schemaTypeString},
					schemaDescription: "Sleeper player IDs, in the order the profiles are wanted",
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
			"The response reports total, offset and next_offset; limit is capped at 500.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				"limit":        map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15, schemaDescription: "Rows per page, at most 500"},
				"offset":       map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0, schemaDescription: "Rows to skip before this page"},
				"source":       map[string]any{schemaType: schemaTypeString},
				"market":       map[string]any{schemaType: schemaTypeInteger},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDefault: false},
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
			return s.query.GetRankings(ctx, positionArg(args), limit, offset, source, market, superflex)
		},
	})

	s.registerTool(Tool{
		Name: "get_trending_players",
		Description: "Get trending players (adds/drops) from Sleeper, one page at a time, sorted by trending count. " +
			"The response reports total, offset and next_offset; Sleeper holds at most 200 per window.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"trend_type": map[string]any{schemaType: schemaTypeString, schemaDefault: "add"},
				paramLimit:   map[string]any{schemaType: schemaTypeInteger, schemaDefault: 25},
				"offset":     map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			tt := getStr(args, "trend_type")
			limit := getInt(args, "limit", 25)
			offset := getInt(args, "offset", 0)
			return s.query.GetTrendingPlayers(ctx, tt, limit, offset)
		},
	})

	s.registerTool(Tool{
		Name: "get_free_agents",
		Description: "Get the best available players (unowned in the league), one page at a time, sorted by " +
			"Dynasty Daddy trade value desc. The response reports total, offset and next_offset, so every free " +
			"agent at a position can be enumerated; limit is capped at 500.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				paramLimit:     map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15},
				"offset":       map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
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
