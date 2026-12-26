package mcp

import (
	"context"

	"ff-engine/internal/query"
)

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
		Name: "get_user_leagues",
		Description: "Fetch a Sleeper user's leagues for a season (sport nfl). Each league carries its id, " +
			"name, format (dynasty/redraft, teams, scoring) and roster slots. Reception bonuses for RB/WR or by " +
			"length, first-down points and points per attempt are listed only when they are not 0. Set full=true " +
			"for Sleeper's raw league objects, with every setting and scoring value.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramUserID: map[string]any{schemaType: schemaTypeString},
				paramSeason: map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
				paramFull: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: "Return Sleeper's raw league objects instead of the format summary",
				},
			},
			schemaRequired: []string{paramUserID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			userID, season := getStr(args, paramUserID), getStr(args, paramSeason)
			if getBool(args, paramFull) {
				return s.query.GetUserLeagues(ctx, userID, season)
			}
			return s.query.GetUserLeagueSummaries(ctx, userID, season)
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
			"position and trade value in player_details, instead of calling get_players per roster. Without a " +
			"roster_id that returns a page of the league as {items,total,offset,next_offset}. To compare the " +
			"teams, evaluate_league takes one call.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramRosterID: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDescription: "Only this roster",
				},
				paramIncludePlayers: map[string]any{
					schemaType:    schemaTypeBoolean,
					schemaDefault: false,
					schemaDescription: "Resolve every roster player to name, position and trade value in player_details. " +
						"A player without a ranking has no trade_value",
				},
				paramLimit: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDefault:     query.DefaultRosterPage,
					schemaDescription: "Teams per page with include_players, about 4 KB each",
				},
				paramOffset: map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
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
			switch {
			case !getBool(args, paramIncludePlayers):
				return s.query.GetLeagueRostersFor(ctx, leagueID, rosterID)
			case rosterID > 0:
				return s.query.GetLeagueRosterWithPlayers(ctx, leagueID, rosterID, optionalSuperflex(args))
			default:
				limit, offset := getInt(args, paramLimit, 0), getInt(args, paramOffset, 0)
				return s.query.GetLeagueRostersWithPlayers(ctx, leagueID, limit, offset, optionalSuperflex(args))
			}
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
		Name: "get_league_transactions",
		Description: "Fetch transactions (trades, waivers and free agent moves) for a Sleeper league in a given week: " +
			"adds, drops, draft picks, FAAB moved in a trade (waiver_budget) and any failure note, newest first. " +
			"Returns only the 10 newest by default, and waiver claims can fill them all: set type to look for " +
			"trades, raise limit, or pass envelope=true for {items,total,offset,next_offset} instead of a bare list.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramWeek:     map[string]any{schemaType: schemaTypeInteger},
				paramType: map[string]any{
					schemaType:        schemaTypeString,
					schemaDescription: `Only "trade", "waiver", "free_agent" or "commissioner" moves; all types when empty`,
				},
				paramLimit: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDefault:     defaultRestTxnRows,
					schemaDescription: "At most 500; a week can hold 100+ failed waiver claims",
				},
				paramOffset: map[string]any{schemaType: schemaTypeInteger, schemaDefault: 0},
				paramEnvelope: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: descPageEnvelope,
				},
			},
			schemaRequired: []string{paramLeagueID, paramWeek},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			page, err := s.query.LeagueTransactionSummaries(
				ctx,
				getStr(args, paramLeagueID),
				getInt(args, paramWeek, 0),
				getStr(args, paramType),
				getInt(args, paramLimit, 0),
				getInt(args, paramOffset, 0),
			)
			if err != nil {
				return nil, err
			}
			return pageOrItems(page, getBoolDefault(args, paramEnvelope, false)), nil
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
