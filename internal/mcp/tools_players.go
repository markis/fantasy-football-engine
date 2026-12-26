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
					"minItems":        1,
					"maxItems":        100,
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
		Description: "Get dynasty trade value rankings. Sources: " +
			"FantasyCalc (market 1 = 12-team 1QB, 2 = 12-team superflex, 3 = 10-team superflex), " +
			"Dynasty Daddy (market 14), KeepTradeCut (market 0), FantasyPros ECR (market 1). " +
			"If only source is given, market is derived (FantasyCalc: 1); if only market is given, " +
			"source is derived. With no args, defaults to Dynasty Daddy market 14. " +
			"superflex applies to Dynasty Daddy and KeepTradeCut only: for FantasyCalc choose market 2 or 3 " +
			"instead, and FantasyPros ECR always returns its standard ranks.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				"limit":        map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15},
				"source":       map[string]any{schemaType: schemaTypeString},
				"market":       map[string]any{schemaType: schemaTypeInteger},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDefault: false},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			limit := getInt(args, "limit", 15)
			superflex := getBool(args, paramSuperflex)
			source, market, ok := resolveRankingsSourceMarket(args)
			if !ok {
				return nil, fmt.Errorf("%w: source=%v market=%v", errInvalidRankingsSourceMarket, args["source"], args["market"])
			}
			return s.query.GetRankings(ctx, positionArg(args), limit, source, market, superflex)
		},
	})

	s.registerTool(Tool{
		Name:        "get_trending_players",
		Description: "Get trending players (adds/drops) from Sleeper.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"trend_type": map[string]any{schemaType: schemaTypeString, schemaDefault: "add"},
				paramLimit:   map[string]any{schemaType: schemaTypeInteger, schemaDefault: 25},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			tt := getStr(args, "trend_type")
			limit := getInt(args, "limit", 25)
			return s.query.GetTrendingPlayers(ctx, tt, limit)
		},
	})

	s.registerTool(Tool{
		Name:        "get_free_agents",
		Description: "Get top ranked free agents (unowned players) in a league.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramPosition:  map[string]any{schemaType: schemaTypeString, schemaDescription: descPosition},
				paramLimit:     map[string]any{schemaType: schemaTypeInteger, schemaDefault: 15},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descLeagueSuperflex},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			leagueID := getStr(args, paramLeagueID)
			limit := getInt(args, "limit", 15)
			superflex := optionalBool(args, paramSuperflex)
			return s.query.GetFreeAgents(ctx, leagueID, positionArg(args), limit, superflex)
		},
	})
}
