package mcp

import "context"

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
			superflex := optionalBool(args, paramSuperflex)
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
			superflex := optionalBool(args, paramSuperflex)
			return s.query.EvaluateTrade(ctx, give, get, leagueID, superflex)
		},
	})
}
