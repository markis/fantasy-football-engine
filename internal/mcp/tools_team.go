package mcp

import (
	"context"

	"ff-engine/internal/query"
)

// registerTeamTools registers the lineup, roster and trade assessment tools.
func (s *Server) registerTeamTools() {
	userIDProp := map[string]any{schemaType: schemaTypeString}
	required := []string{paramLeagueID}
	if s.defaultUserID != "" {
		userIDProp[schemaDefault] = s.defaultUserID
	} else {
		required = append(required, paramUserID)
	}
	// teamUser returns the user whose team a call is about.
	teamUser := func(args map[string]any) string {
		if userID := getStr(args, paramUserID); userID != "" {
			return userID
		}
		return s.defaultUserID
	}
	s.registerTool(Tool{
		Name: "get_lineup",
		Description: "Get a fantasy team's week in one call: who starts, who sits, who is hurt and who the opponent is. " +
			"Every player has a name, position, NFL team, slot, injury_status and points, and both teams have their " +
			"record and points. No other call is needed for the current week, the rosters, the matchup or the names. " +
			"slot (starter, bench, taxi or reserve) is where the manager put the player, and only injury_status is an " +
			"NFL designation. empty_starter_slots counts lineup spots without a player. opponent is null in a week " +
			"without a matchup; pass its user_id for that team's players.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramUserID:   userIDProp,
				paramWeek: map[string]any{
					schemaType: schemaTypeInteger,
					schemaDescription: "NFL week; omit it for the current one. For a past week, taxi and reserve are " +
						"still those of today",
				},
			},
			schemaRequired: required,
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.GetLineup(ctx, getStr(args, paramLeagueID), teamUser(args), getInt(args, paramWeek, 0))
		},
	})
	s.registerTool(Tool{
		Name: "evaluate_roster",
		Description: "Get a user's roster in a league with trade values, and what it adds up to: value_by_position, " +
			"age_bands, win_now (the value today) and future (what is left of it as the players age). zone is the " +
			"team's place among all teams of the league by those two: CONTENDER, WIN-NOW-AGING, FRINGE/RETOOL (the " +
			"middle), REBUILDING or TANKING. Quote these instead of adding up players. " + descValueSource +
			"Returns data only — the agent does the reasoning.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramUserID:    userIDProp,
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descLeagueSuperflex},
			},
			schemaRequired: required,
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.EvaluateRoster(ctx, getStr(args, paramLeagueID), teamUser(args), optionalSuperflex(args))
		},
	})

	tradeItems := map[string]any{
		schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString},
		schemaDescription: "Players, by name or Sleeper player ID, and draft picks, one per item. A pick is \"2027 1st\", " +
			"or \"2027 early 1st\" (early, mid or late) if its place in the round is known",
	}
	s.registerTool(Tool{
		Name: "evaluate_trade",
		Description: "Evaluate a dynasty trade proposal. Returns structured data: both sides' players and draft " +
			"picks with trade values, totals, value_delta, and a recommendation. " + descValueSource +
			"A pick names the tier it is priced as: tier_assumed marks a mid pick that was given without one, and " +
			"any is one price for the whole round. A name that fits several players with a trade value returns them " +
			"as candidates. If an item has no trade value, there is no value_delta and the recommendation is " +
			"incomplete. The agent does the reasoning.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"give":         tradeItems,
				"get":          tradeItems,
				paramLeagueID:  map[string]any{schemaType: schemaTypeString},
				paramSuperflex: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: descLeagueSuperflex},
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
			"evaluate_roster once per team. Each entry is the shape evaluate_roster returns, plus roster_id " +
			"(the full roster, as before). Set include_players=false for a summary with the totals, the zone and " +
			"the top_players by trade value. Pass user_ids for only those managers; a manager without a roster " +
			"reports found=false. roster_id returns only that team; it cannot be combined with user_ids. The " +
			"zone always compares with every team of the league.",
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
					schemaDefault:     true,
					schemaDescription: "Return each team's full roster (the default); set false for a top-players summary",
				},
				"top_players": map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDefault:     query.DefaultTopPlayers,
					schemaDescription: "Players per summary when include_players is false, at most 10",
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
				IncludePlayers: getBoolDefault(args, "include_players", true),
				TopPlayers:     getInt(args, "top_players", query.DefaultTopPlayers),
				Superflex:      optionalSuperflex(args),
			})
		},
	})
}
