package mcp

import "context"

// registerLeaguemateTools registers the cross-league profiling tools (absorbed from
// the old stdio MCP).
func (s *Server) registerLeaguemateTools() {
	s.registerTool(Tool{
		Name: "leaguemate_overlap",
		Description: "Show which managers own a player across the tracked " +
			"leagues (yours + some of your leaguemates' others), with overlap counts. owner_owns tells " +
			"whether you own the player yourself. A leaguemate who owns a player in many leagues values " +
			"them above market. Returns the top 20 managers by overlap, plus everyone who owns the player in " +
			"one of your leagues; raise limit (0 = every owner) to see the rest. " + descUnclearName,
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerID: map[string]any{schemaType: schemaTypeString, schemaDescription: descPlayerRef},
				"include_owner": map[string]any{
					schemaType: schemaTypeBoolean, schemaDefault: false, schemaDescription: "List your own account among the owners too",
				},
				paramLimit: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDefault:     defaultOverlapOwners,
					schemaDescription: "Owners to list, most leagues first; those in your own leagues are always listed. 0 lists everyone",
				},
			},
			schemaRequired: []string{paramPlayerID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.withPlayer(ctx, args, func(playerID string) (any, error) {
				return s.query.LeaguemateOverlap(
					ctx, playerID, getBool(args, "include_owner"), getInt(args, paramLimit, defaultOverlapOwners),
				)
			})
		},
	})
	s.registerTool(Tool{
		Name: "manager_profile",
		Description: "Build a cross-league profile of a leaguemate by their Sleeper @username or " +
			"display_name: their tracked leagues (is_owner_league flags yours), aggregate standings, " +
			"players they hold in >=2 of these leagues, and the latest dossier on how to trade with them, " +
			"written on dossier_date from their record, trades, picks and positions (absent if there is none). " +
			"Use before any trade negotiation.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"username": map[string]any{schemaType: schemaTypeString},
			},
			schemaRequired: []string{"username"},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.ManagerProfile(ctx, getStr(args, "username"))
		},
	})
	s.registerTool(Tool{
		Name: "player_trade_value",
		Description: "Show what a player has ACTUALLY been traded for across all tracked leagues — the " +
			"true-market-price anchor. In each recent completed trade, from_manager gave up the player plus " +
			"anything in packaged_with and got traded_for back (players by name + picks; FAAB is not recorded). " +
			"teams appears when more than two teams took part: some assets then involve a third manager. " +
			"is_owner_league marks a trade in one of your leagues. " + descUnclearName,
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerID: map[string]any{schemaType: schemaTypeString, schemaDescription: descPlayerRef},
				paramLimit:    map[string]any{schemaType: schemaTypeInteger, schemaDefault: 12},
			},
			schemaRequired: []string{paramPlayerID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.withPlayer(ctx, args, func(playerID string) (any, error) {
				return s.query.PlayerTradeValue(ctx, playerID, getInt(args, paramLimit, 12))
			})
		},
	})
}
