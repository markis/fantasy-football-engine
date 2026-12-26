package mcp

import (
	"context"

	"ff-engine/internal/query"
)

// registerTeamTools registers the roster and trade assessment tools.
func (s *Server) registerTeamTools() {
	userIDProp := map[string]any{schemaType: schemaTypeString}
	required := []string{paramLeagueID}
	if s.defaultUserID != "" {
		userIDProp[schemaDefault] = s.defaultUserID
	} else {
		required = append(required, paramUserID)
	}
	s.registerTool(Tool{
		Name:        "evaluate_roster",
		Description: "Get structured roster data with trade values for a user in a league. Returns data only — the agent does the reasoning.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramUserID:    userIDProp,
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descTradeSuperflex},
			},
			schemaRequired: required,
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			leagueID := getStr(args, paramLeagueID)
			userID := getStr(args, paramUserID)
			if userID == "" {
				userID = s.defaultUserID
			}
			superflex := optionalSuperflex(args)
			return s.query.EvaluateRoster(ctx, leagueID, userID, superflex)
		},
	})

	tradeItems := map[string]any{
		schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString},
		schemaDescription: "Player names. Draft picks have no trade value here",
	}
	s.registerTool(Tool{
		Name: "evaluate_trade",
		Description: "Evaluate a dynasty trade proposal. Returns structured data: both sides' players " +
			"with trade values, totals, delta, and a recommendation. An item without a trade value counts as 0 " +
			"and makes the recommendation incomplete. The agent does the reasoning.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"give":         tradeItems,
				"get":          tradeItems,
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descTradeSuperflex},
			},
			schemaRequired: []string{"give", "get"},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			give := toStrSlice(args["give"])
			get := toStrSlice(args["get"])
			leagueID := getStr(args, paramLeagueID)
			superflex := optionalSuperflex(args)
			return s.query.EvaluateTrade(ctx, give, get, leagueID, superflex)
		},
	})

	s.registerTool(Tool{
		Name: "evaluate_league",
		Description: "Evaluate several teams in a league with trade values in one call, instead of calling " +
			"evaluate_roster once per team. By default each entry is a summary: roster_id, user_id, total_value, " +
			"player_count and the top_players by trade value. Pass include_players for a team's full roster, or " +
			"roster_id to price only that team. Pass user_ids to price only those managers; a manager without a " +
			"roster reports found=false. roster_id and user_ids cannot be combined.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramUserIDs: map[string]any{
					schemaType:        schemaTypeArray,
					schemaItems:       map[string]any{schemaType: schemaTypeString},
					schemaDescription: "Sleeper user IDs to price; omit for every team in the league",
					schemaMaxItems:    maxLeagueUsers,
				},
				paramRosterID: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDescription: "Price only this roster; cannot be combined with user_ids",
				},
				"include_players": map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: "Return each team's full roster instead of its top players",
				},
				"top_players": map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDefault:     query.DefaultTopPlayers,
					schemaDescription: "Players per summary, at most 10",
				},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descLeagueSuperflex},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.EvaluateLeague(ctx, getStr(args, paramLeagueID), query.LeagueEvaluationOptions{
				UserIDs:        toStrSlice(args[paramUserIDs]),
				RosterID:       getInt(args, paramRosterID, 0),
				IncludePlayers: getBool(args, "include_players"),
				TopPlayers:     getInt(args, "top_players", query.DefaultTopPlayers),
				Superflex:      optionalSuperflex(args),
			})
		},
	})
}
