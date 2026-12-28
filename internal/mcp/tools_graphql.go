package mcp

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// noArgs is for a tool without arguments.
type noArgs struct{}

type leagueMovesArgs struct {
	LeagueID string `json:"league_id"`
	Week     int    `json:"week,omitempty"      jsonschema:"League week; omitted, the most recent transactions of every week"`
	Status   string `json:"status,omitempty"    jsonschema:"e.g. \"complete\", \"pending\""`
	Type     string `json:"type,omitempty"      jsonschema:"e.g. \"trade\", \"free_agent\", \"waiver\""`
	RosterID int    `json:"roster_id,omitempty"`
	Limit    int    `json:"limit,omitempty"     jsonschema:"At most 500"`
}

type rosterMoveArgs struct {
	LeagueID string   `json:"league_id"`
	Adds     []string `json:"adds,omitempty"  jsonschema:"Sleeper player IDs, not names"`
	Drops    []string `json:"drops,omitempty" jsonschema:"Sleeper player IDs, not names"`
	Type     string   `json:"type,omitempty"`
	Confirm  bool     `json:"confirm"         jsonschema:"Must be true"`
}

type waiverClaimArgs struct {
	LeagueID  string `json:"league_id"`
	Add       string `json:"add"                  jsonschema:"Sleeper player ID, not a name"`
	Drop      string `json:"drop,omitempty"       jsonschema:"Sleeper player ID, not a name. Dropped only if the claim succeeds"`
	WaiverBid *int   `json:"waiver_bid,omitempty" jsonschema:"FAAB bid. Required in a FAAB league (at least the league's waiver_bid_min, 0 when unset); leave it out in a league with waiver priority"`
	Confirm   bool   `json:"confirm"              jsonschema:"Must be true"`
}

type cancelClaimArgs struct {
	LeagueID      string `json:"league_id"`
	TransactionID string `json:"transaction_id" jsonschema:"ID of the pending claim, from sleeper_submit_waiver_claim or sleeper_league_transactions"`
	Confirm       bool   `json:"confirm"        jsonschema:"Must be true"`
}

// statArgs are for a tool that returns stats, see statSchema.
type statArgs struct {
	Season   string `json:"season,omitempty"   jsonschema:"Defaults to the current season"`
	Sport    string `json:"sport,omitempty"`
	Category string `json:"category,omitempty" jsonschema:"stat for results, proj for projections"`
}

// statRankingArgs are for a tool that ranks players by a stat, see statRankingSchema.
type statRankingArgs struct {
	OrderBy         string   `json:"order_by,omitempty"`
	Positions       []string `json:"positions,omitempty"         jsonschema:"Only players with these positions, such as QB or DEF. TEAM is for the totals of whole teams, which are left out otherwise"`
	Limit           int      `json:"limit,omitempty"             jsonschema:"At most 100"`
	IncludeAllStats bool     `json:"include_all_stats,omitempty" jsonschema:"Return every Sleeper stat column instead of the headline set"`
	statArgs
}

type playerStatsArgs struct {
	PlayerID   string `json:"player_id"             jsonschema:"Name or Sleeper player ID, e.g. \"Josh Allen\" or \"4984\". Of a sport other than the NFL, the ID only"`
	Week       int    `json:"week,omitempty"`
	SeasonType string `json:"season_type,omitempty" jsonschema:"pre, regular or post"`
	statArgs
}

type seasonStatsArgs struct {
	statRankingArgs
	SeasonType string `json:"season_type,omitempty" jsonschema:"pre, regular or post"`
}

// weekArgs are for a tool about one week of the NFL.
type weekArgs struct {
	Week       int    `json:"week,omitempty"        jsonschema:"Defaults to the current NFL week. Required with another season or season_type"`
	SeasonType string `json:"season_type,omitempty" jsonschema:"pre, regular or post. Defaults to regular; with week omitted, to that of the current week"`
}

type weeklyStatsArgs struct {
	weekArgs
	statRankingArgs
}

type scoresArgs struct {
	weekArgs
	Season string `json:"season,omitempty"  jsonschema:"Defaults to the current season"`
	Sport  string `json:"sport,omitempty"`
	GameID string `json:"game_id,omitempty" jsonschema:"One game of any week. Season and season_type still apply: pass both for a game of another season, the preseason or the playoffs"`
}

// statSchema returns the schema for a tool that takes statArgs, with the defaults of its
// other arguments.
func statSchema[In any](defaults map[string]any) *jsonschema.Schema {
	defaults[paramSport], defaults[paramCategory] = sportNFL, statCategory
	schema := argSchema[In](defaults)
	schema.Properties[paramCategory].Enum = []any{statCategory, "proj"}
	return schema
}

// statRankingSchema returns the schema for a tool that takes statRankingArgs, with the
// defaults of its other arguments.
func statRankingSchema[In any](defaults map[string]any) *jsonschema.Schema {
	defaults[paramOrderBy], defaults[paramLimit], defaults[paramIncludeAllStats] = statOrderByPtsPPR, defaultStatRows, false
	return statSchema[In](defaults)
}

// registerSleeperGraphQLTools registers the tools on the API behind the Sleeper apps.
// Player stats and scores are public.
func (s *Server) registerSleeperGraphQLTools() {
	if s.cfg.HasSleeperToken {
		s.registerSleeperAccountTools()
	}
	addTool(s, &sdk.Tool{
		Name: "sleeper_player_stats",
		Description: "Get a player's season totals from Sleeper, or the rows of one week's game when week is given. " +
			descUnclearName,
		InputSchema: statSchema[playerStatsArgs](map[string]any{paramSeasonType: seasonTypeRegular}),
		Annotations: readOnly,
	}, func(ctx context.Context, in playerStatsArgs) (any, error) {
		stats := func(playerID string) (any, error) {
			return s.query.PlayerStats(ctx, playerID, &sleeper.StatQuery{
				Sport: in.Sport, Season: in.Season, SeasonType: in.SeasonType, Week: in.Week, Category: in.Category,
			})
		}
		if in.Sport != sportNFL { // the player table has nobody else to give an id for
			return stats(in.PlayerID)
		}
		return s.withPlayer(ctx, in.PlayerID, stats)
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_season_stats",
		Description: "Rank a season's players by a stat (default: PPR points) and return the top rows. " +
			"Each row is a player's season totals. NFL results keep the headline stats (points, ranks, the " +
			"order_by stat and the core passing/rushing/receiving/kicking/defense lines); set " +
			"include_all_stats=true for every Sleeper column. Projections and other sports keep every column.",
		InputSchema: statRankingSchema[seasonStatsArgs](map[string]any{paramSeasonType: seasonTypeRegular}),
		Annotations: readOnly,
	}, func(ctx context.Context, in seasonStatsArgs) (any, error) {
		return s.query.SeasonStats(ctx, &sleeper.StatQuery{
			Sport: in.Sport, Season: in.Season, SeasonType: in.SeasonType, Category: in.Category,
			OrderBy: in.OrderBy, Positions: in.Positions, Limit: in.Limit,
		}, in.IncludeAllStats)
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_weekly_stats",
		Description: "Rank one week's players by a stat (default: PPR points) and return the top rows. " +
			"Each row is one player's game that week. NFL results keep the headline stats and the order_by " +
			"stat; set include_all_stats=true for every Sleeper column.",
		InputSchema: statRankingSchema[weeklyStatsArgs](map[string]any{}),
		Annotations: readOnly,
	}, func(ctx context.Context, in weeklyStatsArgs) (any, error) {
		return s.query.WeeklyStats(ctx, &sleeper.StatQuery{
			Sport: in.Sport, Season: in.Season, SeasonType: in.SeasonType, Week: in.Week, Category: in.Category,
			OrderBy: in.OrderBy, Positions: in.Positions, Limit: in.Limit,
		}, in.IncludeAllStats)
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_scores",
		Description: "Get NFL games with teams, scores and game state for a week (default: the current week), " +
			"or one game by game_id.",
		InputSchema: argSchema[scoresArgs](map[string]any{paramSport: sportNFL}),
		Annotations: readOnly,
	}, func(ctx context.Context, in scoresArgs) (any, error) {
		return s.query.Scores(ctx, in.Sport, in.Season, in.SeasonType, in.Week, in.GameID)
	})
}

// registerSleeperAccountTools registers the tools that act as the configured Sleeper
// account and need its token (sleeper.tokenSecret).
func (s *Server) registerSleeperAccountTools() {
	addTool(s, &sdk.Tool{
		Name: "sleeper_my_leagues",
		Description: "List every Sleeper league of the configured account, across seasons and sports. " +
			"Each league carries its season, sport and status to filter by.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ noArgs) (any, error) {
		return s.query.MyLeagues(ctx)
	})
	addTool(s, &sdk.Tool{
		Name:        "sleeper_league_transactions",
		Description: "List a Sleeper league's transactions (trades, waiver claims, free-agent moves) with optional filters.",
		InputSchema: argSchema[leagueMovesArgs](map[string]any{paramLimit: defaultTxnRows}),
		Annotations: readOnly,
	}, func(ctx context.Context, in leagueMovesArgs) (any, error) {
		return s.query.LeagueTransactions(ctx, in.LeagueID, sleeper.TransactionOptions{
			Week: in.Week, Status: in.Status, Type: in.Type, RosterID: in.RosterID, Limit: in.Limit,
		})
	})

	// This tool changes a real roster at once. A call with anything wrong in it is refused
	// as a whole: acting on the rest could turn an add/drop into a bare drop.
	move := argSchema[rosterMoveArgs](map[string]any{paramType: txnTypeFreeAgent})
	move.Properties[paramType].Enum = []any{txnTypeFreeAgent}
	move.Properties[paramAdds].MaxItems = new(maxTxnPlayers)
	move.Properties[paramDrops].MaxItems = new(maxTxnPlayers)
	addTool(s, &sdk.Tool{
		Name: "sleeper_create_transaction",
		Description: "Add and/or drop players on your roster in one of your Sleeper leagues. This changes the real " +
			"roster at once: call it only when the user has clearly asked for the move, and pass confirm=true. " +
			"Adds are free-agent pickups; for a player on waivers, use sleeper_submit_waiver_claim. " +
			"Adds and drops always apply to your own roster in the league, or else to the one you co-manage, never to another team's.",
		InputSchema: move,
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, in rosterMoveArgs) (any, error) {
		return s.query.CreateLeagueTransaction(ctx, &query.TransactionRequest{
			LeagueID: in.LeagueID, Type: in.Type, Adds: in.Adds, Drops: in.Drops, Confirm: in.Confirm,
		})
	})
	s.registerWaiverClaimTools()
	s.registerTradeTools()
}

// registerWaiverClaimTools registers the tools for players on waivers, whom
// sleeper_create_transaction cannot add. Like it, they change a real league.
func (s *Server) registerWaiverClaimTools() {
	claim := argSchema[waiverClaimArgs](nil)
	claim.Properties[paramWaiverBid].Minimum = new(0.0)
	claim.Properties[paramDrop].Pattern = `\S` // see checkArgs
	addTool(s, &sdk.Tool{
		Name: "sleeper_submit_waiver_claim",
		Description: "File a waiver claim for a player who is on waivers, optionally dropping one of yours for them. " +
			"The claim stays pending until the league processes its waivers, and may lose to another team's. " +
			"This acts on a real league: call it only when the user has clearly asked for the claim and, in a FAAB league, " +
			"for the bid, and pass confirm=true. It always applies to your own roster, or else to the one you co-manage.",
		InputSchema: claim,
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, in waiverClaimArgs) (any, error) {
		return s.query.SubmitWaiverClaim(ctx, &query.WaiverClaimRequest{
			LeagueID: in.LeagueID, Add: in.Add, Drop: in.Drop, Bid: in.WaiverBid, Confirm: in.Confirm,
		})
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_cancel_waiver_claim",
		Description: "Cancel a pending waiver claim of your own roster, or else of the one you co-manage. This acts on a real " +
			"league: call it only when the user has clearly asked for it, and pass confirm=true.",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, in cancelClaimArgs) (any, error) {
		return s.query.CancelWaiverClaim(ctx, in.LeagueID, in.TransactionID, in.Confirm)
	})
}
