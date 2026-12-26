package mcp

import "context"

// registerLeagueTools registers the NFL state tool and the Sleeper league, user and
// draft passthrough tools (absorbed from the old stdio MCP).
func (s *Server) registerLeagueTools() {
	s.registerTool(Tool{
		Name:        "get_nfl_state",
		Description: "Get the current NFL state (week, season, season type).",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			return s.query.GetNFLState(ctx)
		},
	})
	s.registerTool(Tool{
		Name:        "get_user_info",
		Description: "Fetch Sleeper user info by username or user ID.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"username_or_user_id": map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{"username_or_user_id"},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetUserInfo(ctx, getStr(args, "username_or_user_id"))
		},
	})
	s.registerTool(Tool{
		Name:        "get_user_leagues",
		Description: "Fetch a Sleeper user's leagues for a season (sport nfl).",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramUserID: map[string]any{schemaType: schemaTypeString},
				paramSeason: map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
			},
			schemaRequired: []string{paramUserID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetUserLeagues(ctx, getStr(args, paramUserID), getStr(args, paramSeason))
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_info",
		Description: "Fetch Sleeper league info (settings, roster positions, scoring).",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueInfo(ctx, getStr(args, paramLeagueID))
		},
	})
	s.registerTool(Tool{
		Name: "get_league_rosters",
		Description: "Fetch all rosters for a Sleeper league, or one by roster_id. The players, starters, taxi " +
			"and reserve fields hold Sleeper player IDs; set include_players to also resolve every ID to a name, " +
			"position and trade value in player_details, instead of calling get_players per roster.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramRosterID: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDescription: "Only this roster. Keeps a whole-league response small",
				},
				paramIncludePlayers: map[string]any{
					schemaType:    schemaTypeBoolean,
					schemaDefault: false,
					schemaDescription: "Resolve every roster player to name, position and trade value in player_details. " +
						"A player without a ranking has no trade_value. Large for a whole league",
				},
				paramSuperflex: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDescription: descLeagueSuperflex + ". Only used with include_players",
				},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			leagueID := getStr(args, paramLeagueID)
			rosterID := getInt(args, paramRosterID, 0)
			if getBool(args, paramIncludePlayers) {
				return s.query.GetLeagueRostersWithPlayers(ctx, leagueID, rosterID, optionalSuperflex(args))
			}
			return s.query.GetLeagueRostersFor(ctx, leagueID, rosterID)
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_users",
		Description: "Fetch all managers (users) for a Sleeper league.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueUsers(ctx, getStr(args, paramLeagueID))
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_matchups",
		Description: "Fetch matchups for a Sleeper league in a given week.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramWeek:     map[string]any{schemaType: schemaTypeInteger},
			},
			schemaRequired: []string{paramLeagueID, paramWeek},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueMatchups(ctx, getStr(args, paramLeagueID), getInt(args, paramWeek, 0))
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_transactions",
		Description: "Fetch transactions (trades, waivers and free agent moves) for a Sleeper league in a given week.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramWeek:     map[string]any{schemaType: schemaTypeInteger},
			},
			schemaRequired: []string{paramLeagueID, paramWeek},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueTransactions(ctx, getStr(args, paramLeagueID), getInt(args, paramWeek, 0))
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_drafts",
		Description: "Fetch drafts for a Sleeper league.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueDrafts(ctx, getStr(args, paramLeagueID))
		},
	})
	s.registerTool(Tool{
		Name:        "get_league_traded_picks",
		Description: "Fetch traded picks for a Sleeper league.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLeagueTradedPicks(ctx, getStr(args, paramLeagueID))
		},
	})
}
