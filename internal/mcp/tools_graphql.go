package mcp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

var (
	errRosterOverrideNotAllowed = errors.New("roster_id cannot be specified: transactions always apply to your own roster")
	errUnknownArgument          = errors.New("unknown argument")
	errPlayerIDList             = errors.New("must be a list of player ids")
	errTooManyPlayers           = errors.New("has too many player ids")
)

// registerSleeperGraphQLTools registers the tools on the API behind the Sleeper apps.
// Player stats and scores are public. The league, transaction and roster tools
// act as the configured account and need its token (sleeper.tokenSecret).
func (s *Server) registerSleeperGraphQLTools() {
	s.registerTool(Tool{
		Name: "sleeper_my_leagues",
		Description: "List every Sleeper league of the configured account, across seasons and sports. " +
			"Each league carries its season, sport and status to filter by. Requires the Sleeper GraphQL token.",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			return s.query.MyLeagues(ctx)
		},
	})
	s.registerTool(Tool{
		Name: "sleeper_league_transactions",
		Description: "List a Sleeper league's transactions (trades, waiver claims, free-agent moves) with optional " +
			"filters. Requires the Sleeper GraphQL token.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramWeek: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDescription: "League week; omitted, the most recent transactions of every week",
				},
				paramStatus:   map[string]any{schemaType: schemaTypeString, schemaDescription: `e.g. "complete", "pending"`},
				paramType:     map[string]any{schemaType: schemaTypeString, schemaDescription: `e.g. "trade", "free_agent", "waiver"`},
				paramRosterID: map[string]any{schemaType: schemaTypeInteger},
				paramLimit:    map[string]any{schemaType: schemaTypeInteger, schemaDefault: defaultTxnRows, schemaDescription: "At most 500"},
			},
			schemaRequired: []string{paramLeagueID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			opts := sleeper.TransactionOptions{
				Week:     getInt(args, paramWeek, 0),
				Status:   getStr(args, paramStatus),
				Type:     getStr(args, paramType),
				RosterID: getInt(args, paramRosterID, 0),
				Limit:    getInt(args, paramLimit, 0),
			}
			return s.query.LeagueTransactions(ctx, getStr(args, paramLeagueID), opts)
		},
	})
	s.registerTool(Tool{
		Name: "sleeper_player_stats",
		Description: "Get a player's season totals from Sleeper, or the rows of one week's game when week is given. " +
			descUnclearName,
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerID: map[string]any{
					schemaType: schemaTypeString, schemaDescription: descPlayerRef + ". Of a sport other than the NFL, the ID only",
				},
				paramWeek:       map[string]any{schemaType: schemaTypeInteger},
				paramSeason:     map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
				paramSeasonType: map[string]any{schemaType: schemaTypeString, schemaDefault: seasonTypeRegular},
				paramSport:      map[string]any{schemaType: schemaTypeString, schemaDefault: sportNFL},
				paramCategory:   map[string]any{schemaType: schemaTypeString, schemaDefault: statCategory},
			},
			schemaRequired: []string{paramPlayerID},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := statQueryArgs(args)
			stats := func(playerID string) (any, error) { return s.query.PlayerStats(ctx, playerID, &q) }
			if q.Sport != "" && q.Sport != sportNFL { // the player table has nobody else to give an id for
				return stats(getStr(args, paramPlayerID))
			}
			return s.withPlayer(ctx, args, stats)
		},
	})
	s.registerTool(Tool{
		Name: "sleeper_season_stats",
		Description: "Rank a season's players by a stat (default: PPR points) and return the top rows. " +
			"Pass positions to rank players: without them team totals (player_id TEAM_*) fill the top rows. " +
			"Each row is a player's season totals. NFL results keep the headline stats (points, ranks, the " +
			"order_by stat and the core passing/rushing/receiving/kicking/defense lines); set " +
			"include_all_stats=true for every Sleeper column. Projections and other sports keep every column.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramOrderBy:   map[string]any{schemaType: schemaTypeString, schemaDefault: statOrderByPtsPPR},
				paramPositions: map[string]any{schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString}},
				paramLimit:     map[string]any{schemaType: schemaTypeInteger, schemaDefault: defaultStatRows, schemaDescription: "At most 100"},
				paramSeason:    map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
				paramSeasonType: map[string]any{
					schemaType: schemaTypeString, schemaDefault: seasonTypeRegular,
				},
				paramSport:    map[string]any{schemaType: schemaTypeString, schemaDefault: sportNFL},
				paramCategory: map[string]any{schemaType: schemaTypeString, schemaDefault: statCategory},
				paramIncludeAllStats: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: "Return every Sleeper stat column instead of the headline set",
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := statQueryArgs(args)
			return s.query.SeasonStats(ctx, &q, getBool(args, paramIncludeAllStats))
		},
	})
	s.registerTool(Tool{
		Name: "sleeper_weekly_stats",
		Description: "Rank one week's players by a stat (default: PPR points) and return the top rows. " +
			"Pass positions to rank players: without them team totals (player_id TEAM_*) fill the top rows. " +
			"Each row is one player's game that week. NFL results keep the headline stats and the order_by " +
			"stat; set include_all_stats=true for every Sleeper column.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramWeek:       map[string]any{schemaType: schemaTypeInteger, schemaDescription: descCurrentWeek},
				paramOrderBy:    map[string]any{schemaType: schemaTypeString, schemaDefault: statOrderByPtsPPR},
				paramPositions:  map[string]any{schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString}},
				paramLimit:      map[string]any{schemaType: schemaTypeInteger, schemaDefault: defaultStatRows, schemaDescription: "At most 100"},
				paramSeason:     map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
				paramSeasonType: map[string]any{schemaType: schemaTypeString, schemaDescription: descWeekSeasonType},
				paramSport:      map[string]any{schemaType: schemaTypeString, schemaDefault: sportNFL},
				paramCategory:   map[string]any{schemaType: schemaTypeString, schemaDefault: statCategory},
				paramIncludeAllStats: map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     false,
					schemaDescription: "Return every Sleeper stat column instead of the headline set",
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := statQueryArgs(args)
			return s.query.WeeklyStats(ctx, &q, getBool(args, paramIncludeAllStats))
		},
	})
	s.registerTool(Tool{
		Name: "sleeper_scores",
		Description: "Get NFL games with teams, scores and game state for a week (default: the current week), " +
			"or one game by game_id.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramWeek:       map[string]any{schemaType: schemaTypeInteger, schemaDescription: descCurrentWeek},
				paramSeason:     map[string]any{schemaType: schemaTypeString, schemaDescription: descCurrentSeason},
				paramSeasonType: map[string]any{schemaType: schemaTypeString, schemaDescription: descWeekSeasonType},
				paramSport:      map[string]any{schemaType: schemaTypeString, schemaDefault: sportNFL},
				paramGameID: map[string]any{
					schemaType: schemaTypeString,
					schemaDescription: "One game of any week. Season and season_type still apply: pass both for a game " +
						"of another season, the preseason or the playoffs",
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			return s.query.Scores(ctx, getStr(args, paramSport), getStr(args, paramSeason),
				getStr(args, paramSeasonType), getInt(args, paramWeek, 0), getStr(args, paramGameID))
		},
	})
	playerIDList := map[string]any{
		schemaType: schemaTypeArray, schemaItems: map[string]any{schemaType: schemaTypeString},
		schemaDescription: "Sleeper player IDs, not names",
	}
	s.registerTool(Tool{
		Name: "sleeper_create_transaction",
		Description: "Add and/or drop players on your roster in one of your Sleeper leagues. This changes the real " +
			"roster at once: call it only when the user has clearly asked for the move, and pass confirm=true. " +
			"Adds are free-agent pickups and always apply to your own roster in the league. " +
			"Requires the Sleeper GraphQL token.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLeagueID: map[string]any{schemaType: schemaTypeString},
				paramAdds:     playerIDList,
				paramDrops:    playerIDList,
				paramType: map[string]any{
					schemaType:    schemaTypeString,
					schemaDefault: txnTypeFreeAgent,
					schemaEnum:    []string{txnTypeFreeAgent},
				},
				paramConfirm: map[string]any{schemaType: schemaTypeBoolean, schemaDescription: "Must be true"},
			},
			schemaRequired:         []string{paramLeagueID, paramConfirm},
			"additionalProperties": false,
		},
		Annotations: map[string]any{
			"destructiveHint": true,
			readOnlyHint:      false,
			"openWorldHint":   true,
		},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			req, err := transactionArgs(args)
			if err != nil {
				return nil, err
			}
			return s.query.CreateLeagueTransaction(ctx, req)
		},
	})
}

// transactionArgs reads the arguments of sleeper_create_transaction. The tool
// changes a real roster at once, so an argument it does not know or cannot read
// refuses the whole call. Acting on the rest could turn an add/drop into a bare
// drop.
func transactionArgs(args map[string]any) (*query.TransactionRequest, error) {
	if args[paramRosterID] != nil {
		return nil, errRosterOverrideNotAllowed
	}
	for name, value := range args {
		switch name {
		case paramLeagueID, paramAdds, paramDrops, paramType, paramConfirm:
		default:
			if value != nil {
				return nil, fmt.Errorf("%w: %s", errUnknownArgument, name)
			}
		}
	}
	adds, err := playerIDs(args, paramAdds)
	if err != nil {
		return nil, err
	}
	drops, err := playerIDs(args, paramDrops)
	if err != nil {
		return nil, err
	}
	return &query.TransactionRequest{
		LeagueID: getStr(args, paramLeagueID),
		Type:     getStr(args, paramType),
		Adds:     adds,
		Drops:    drops,
		Confirm:  getBool(args, paramConfirm),
	}, nil
}

// playerIDs reads an optional list of player ids. An id is a string, or a plain
// number as some agents send it.
func playerIDs(args map[string]any, key string) ([]string, error) {
	if args[key] == nil {
		return nil, nil
	}
	items, ok := args[key].([]any)
	if !ok {
		return nil, fmt.Errorf("%s %w", key, errPlayerIDList)
	}
	if len(items) > maxTxnPlayers {
		return nil, fmt.Errorf("%s %w: %d, limit %d", key, errTooManyPlayers, len(items), maxTxnPlayers)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id := ""
		switch v := item.(type) {
		case string:
			id = strings.TrimSpace(v)
		case float64:
			// Beyond this limit a float64 no longer holds every whole number.
			if v > 0 && v < 1<<53 && v == math.Trunc(v) {
				id = strconv.FormatFloat(v, 'f', -1, 64)
			}
		}
		if id == "" {
			return nil, fmt.Errorf("%s %w", key, errPlayerIDList)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// statQueryArgs builds the stat query arguments shared by the stat tools.
func statQueryArgs(args map[string]any) sleeper.StatQuery {
	positions := toStrSlice(args[paramPositions])
	return sleeper.StatQuery{
		Sport:      getStr(args, paramSport),
		Season:     getStr(args, paramSeason),
		SeasonType: getStr(args, paramSeasonType),
		Category:   getStr(args, paramCategory),
		OrderBy:    getStr(args, paramOrderBy),
		Positions:  positions,
		Week:       getInt(args, paramWeek, 0),
		Limit:      getInt(args, paramLimit, 0),
	}
}
