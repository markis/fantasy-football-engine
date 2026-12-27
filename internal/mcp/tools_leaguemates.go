package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type overlapArgs struct {
	playerArg

	IncludeOwner bool `json:"include_owner,omitempty" jsonschema:"List your own account among the owners too"`
	Limit        int  `json:"limit,omitempty"         jsonschema:"Owners to list, most leagues first; those in your own leagues are always listed. 0 lists everyone"`
}

type managerArgs struct {
	Username string `json:"username"`
}

type tradeValueArgs struct {
	playerArg

	Limit int `json:"limit,omitempty"`
}

// registerLeaguemateTools registers the cross-league profiling tools (absorbed from
// the old stdio MCP).
func (s *Server) registerLeaguemateTools() {
	addTool(s, &sdk.Tool{
		Name: "leaguemate_overlap",
		Description: "Show which managers own a player across the tracked " +
			"leagues (yours + some of your leaguemates' others), with overlap counts. owner_owns tells " +
			"whether you own the player yourself. A leaguemate who owns a player in many leagues values " +
			"them above market. Returns the top 20 managers by overlap, plus everyone who owns the player in " +
			"one of your leagues; raise limit (0 = every owner) to see the rest. " + descUnclearName,
		InputSchema: argSchema[overlapArgs](map[string]any{"include_owner": false, paramLimit: defaultOverlapOwners}),
		Annotations: readOnly,
	}, func(ctx context.Context, in overlapArgs) (any, error) {
		return s.withPlayer(ctx, in.PlayerID, func(playerID string) (any, error) {
			return s.query.LeaguemateOverlap(ctx, playerID, in.IncludeOwner, in.Limit)
		})
	})
	addTool(s, &sdk.Tool{
		Name: "manager_profile",
		Description: "Build a cross-league profile of a leaguemate by their Sleeper @username or " +
			"display_name: their tracked leagues (is_owner_league flags yours), aggregate standings, " +
			"players they hold in >=2 of these leagues, and the latest dossier on how to trade with them, " +
			"written on dossier_date from their record, trades, picks and positions (absent if there is none). " +
			"Use before any trade negotiation.",
		Annotations: readOnly,
	}, func(ctx context.Context, in managerArgs) (any, error) {
		return s.query.ManagerProfile(ctx, in.Username)
	})
	addTool(s, &sdk.Tool{
		Name: "player_trade_value",
		Description: "Show what a player has ACTUALLY been traded for across all tracked leagues — the " +
			"true-market-price anchor. In each recent completed trade, from_manager gave up the player plus " +
			"anything in packaged_with and got traded_for back (players by name + picks; FAAB is not recorded). " +
			"teams appears when more than two teams took part: some assets then involve a third manager. " +
			"is_owner_league marks a trade in one of your leagues. " + descUnclearName,
		InputSchema: argSchema[tradeValueArgs](map[string]any{paramLimit: 12}),
		Annotations: readOnly,
	}, func(ctx context.Context, in tradeValueArgs) (any, error) {
		return s.withPlayer(ctx, in.PlayerID, func(playerID string) (any, error) {
			return s.query.PlayerTradeValue(ctx, playerID, in.Limit)
		})
	})
}
