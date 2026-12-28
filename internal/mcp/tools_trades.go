package mcp

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
)

// tradeOfferArgs say what an offer is about. Preview and offer take the same, so that a
// client which asks before it runs a tool shows the user the whole offer.
type tradeOfferArgs struct {
	LeagueID string   `json:"league_id"`
	Partner  string   `json:"partner"   jsonschema:"The manager to trade with: display name, team name or roster ID"`
	Give     []string `json:"give"`
	Get      []string `json:"get"`
}

type proposeTradeArgs struct {
	tradeOfferArgs
	PreviewCode  string `json:"preview_code"            jsonschema:"From sleeper_preview_trade, for exactly this offer"`
	AllowOverpay bool   `json:"allow_overpay,omitempty" jsonschema:"Only if the preview has needs_allow_overpay, and the user agreed to what it says"`
}

type pendingTradesArgs struct {
	LeagueID string `json:"league_id"`
}

type cancelTradeArgs struct {
	LeagueID      string `json:"league_id"`
	TransactionID string `json:"transaction_id" jsonschema:"ID of the offer, from sleeper_pending_trades"`
	Confirm       bool   `json:"confirm"        jsonschema:"Must be true"`
}

// tradeOfferSchema returns the schema for a tool that takes tradeOfferArgs, with the defaults
// of its other arguments.
func tradeOfferSchema[In any](defaults map[string]any) *jsonschema.Schema {
	const items = `, one per item: players by name or Sleeper player ID, and draft picks. A pick is "2027 2nd", or ` +
		`"2027 2nd (alice)" with the manager whose pick it was at first, which is needed if the team has several of that round`
	schema := argSchema[In](defaults)
	for name, description := range map[string]string{paramGive: "What the user gives", paramGet: "What the user gets"} {
		side := schema.Properties[name]
		side.Description = description + items
		side.MinItems, side.MaxItems = new(1), new(maxTxnPlayers)
	}
	return schema
}

// registerTradeTools registers the tools for trades with other managers. None of them accepts
// or declines an offer: that is for the user, in the Sleeper app.
func (s *Server) registerTradeTools() {
	addTool(s, &sdk.Tool{
		Name: "sleeper_preview_trade",
		Description: "Preview a trade offer to another manager in one of your Sleeper leagues. It sends nothing. Use it when " +
			"the user wants to make an offer; to judge a trade, use evaluate_trade. It reads the current rosters and picks from " +
			"Sleeper and returns every player and pick that would change hands, a pick with its original_owner, with trade " +
			"values and value_delta (positive if the user gives more). If an item has no trade value, there is no " +
			"value_delta. " + descValueSource + "warnings name other open trades with one of the items, picks of a draft " +
			"that is under way, or a season that is over. An offer that is blocked cannot be sent; any other has a " +
			"preview_code for sleeper_propose_trade. Show the user the whole preview and ask before you send the offer.",
		InputSchema: tradeOfferSchema[tradeOfferArgs](nil),
		Annotations: readOnly,
	}, func(ctx context.Context, in tradeOfferArgs) (any, error) {
		return s.query.PreviewTrade(ctx, in.request())
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_propose_trade",
		Description: "Send a trade offer to another manager in one of your Sleeper leagues, exactly as sleeper_preview_trade " +
			"showed it: pass the same arguments and its preview_code. The manager can accept at once, and an accepted trade " +
			"cannot be undone. Call it only after the user has seen the whole preview and agreed to send this offer in this " +
			"conversation, never in a scheduled run or on your own initiative. If there is no clear answer, do not send the " +
			"offer again: look at sleeper_pending_trades, and tell the user. Only the user accepts and declines offers, in " +
			"the Sleeper app.",
		InputSchema: tradeOfferSchema[proposeTradeArgs](map[string]any{paramAllowOverpay: false}),
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, in proposeTradeArgs) (any, error) {
		req := in.request()
		req.PreviewCode, req.AllowOverpay = in.PreviewCode, in.AllowOverpay
		return s.query.ProposeTrade(ctx, req)
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_pending_trades",
		Description: "List the open trades of your team in one of your Sleeper leagues, the newest first: offers without an " +
			"answer (status open), sent or received, and accepted trades that are in_review. give and get are from your " +
			"side. can_cancel marks the offers that sleeper_cancel_trade can withdraw. Only the user accepts and declines " +
			"offers, in the Sleeper app.",
		Annotations: readOnly,
	}, func(ctx context.Context, in pendingTradesArgs) (any, error) {
		return s.query.PendingTrades(ctx, in.LeagueID)
	})
	addTool(s, &sdk.Tool{
		Name: "sleeper_cancel_trade",
		Description: "Withdraw an open trade offer that the user made. This acts on a real league: call it only when the user " +
			"has clearly asked for it, and pass confirm=true. It does not decline offers of other managers.",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, in cancelTradeArgs) (any, error) {
		return s.query.CancelTrade(ctx, in.LeagueID, in.TransactionID, in.Confirm)
	})
}

func (in *tradeOfferArgs) request() *query.TradeOfferRequest {
	return &query.TradeOfferRequest{LeagueID: in.LeagueID, Partner: in.Partner, Give: in.Give, Get: in.Get}
}
