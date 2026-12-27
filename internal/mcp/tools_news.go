package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type newsSearchArgs struct {
	Query        string `json:"query"                   jsonschema:"Search query"`
	Limit        int    `json:"limit,omitempty"`
	Days         int    `json:"days,omitempty"          jsonschema:"Only items from last N days"`
	RelevantOnly bool   `json:"relevant_only,omitempty"`
}

type playerNewsArgs struct {
	PlayerIDs    []string `json:"player_ids"              jsonschema:"Names or Sleeper player IDs, in the order the news is wanted"`
	Days         int      `json:"days,omitempty"          jsonschema:"Only items from last N days"`
	Limit        int      `json:"limit,omitempty"         jsonschema:"Items per player, at most 10"`
	IncludeStory bool     `json:"include_story,omitempty" jsonschema:"Include each item's full generated story (default true); false keeps the excerpt only"`
}

type storiesArgs struct {
	Hours int `json:"hours,omitempty"`
	Limit int `json:"limit,omitempty"`
}

type factSearchArgs struct {
	Query         string   `json:"query"`
	Limit         int      `json:"limit,omitempty"`
	Days          int      `json:"days,omitempty"           jsonschema:"Only facts from the last N days"`
	MinSimilarity *float64 `json:"min_similarity,omitempty" jsonschema:"Drop facts with a cosine similarity below this (0-1)"`
}

type recentNewsArgs struct {
	Limit        int  `json:"limit,omitempty"`
	RelevantOnly bool `json:"relevant_only,omitempty"`
}

// registerNewsTools registers the news, story and fact tools.
func (s *Server) registerNewsTools() {
	addTool(s, &sdk.Tool{
		Name: "search_news",
		Description: "Semantic search over fantasy football news items using chunked embeddings, returning unique news items. " +
			"Without days it covers the news since the last Sunday or, outside the season, of the last 30 days. " +
			"Set days to look further back.",
		InputSchema: argSchema[newsSearchArgs](map[string]any{paramLimit: 10, paramRelevantOnly: false}),
		Annotations: readOnly,
	}, func(ctx context.Context, in newsSearchArgs) (any, error) {
		return s.query.SearchNews(ctx, in.Query, in.Limit, in.Days, in.RelevantOnly)
	})

	playerNews := argSchema[playerNewsArgs](map[string]any{paramDays: 30, paramLimit: 3, "include_story": true})
	playerNews.Properties[paramPlayerIDs].MinItems = new(1)
	playerNews.Properties[paramPlayerIDs].MaxItems = new(20)
	addTool(s, &sdk.Tool{
		Name: "get_player_news",
		Description: "Get recent news for several players in one call, instead of one search_news per player. " +
			"Returns one entry per requested player, given by name or Sleeper player ID, with the items that name " +
			"the player, newest first, each with an excerpt around the name. Three items and the generated story " +
			"per player by default, as before; lower limit or set include_story=false for a smaller response. A " +
			"player without news in the period comes back with an empty items list. shared_name means that another " +
			"active player has the same name, so check whom an item is about. " + descUnclearName + " At most 20 players.",
		InputSchema: playerNews,
		Annotations: readOnly,
	}, func(ctx context.Context, in playerNewsArgs) (any, error) {
		return s.query.GetPlayerNews(ctx, in.PlayerIDs, in.Days, in.Limit, in.IncludeStory)
	})

	addTool(s, &sdk.Tool{
		Name: "get_stories",
		Description: "Get the most important stories of the last hours. A story holds the articles about one subject, " +
			"published within seven days. Its title is the newest headline.",
		InputSchema: argSchema[storiesArgs](map[string]any{"hours": 24, paramLimit: 5}),
		Annotations: readOnly,
	}, func(ctx context.Context, in storiesArgs) (any, error) {
		return s.query.GetStories(ctx, in.Hours, in.Limit)
	})

	facts := argSchema[factSearchArgs](map[string]any{paramLimit: 10})
	facts.Properties["min_similarity"].Minimum = new(0.0)
	facts.Properties["min_similarity"].Maximum = new(1.0)
	addTool(s, &sdk.Tool{
		Name: "search_facts",
		Description: "Semantic search over extracted fantasy football facts, ranked by similarity blended with recency. " +
			"Set days to keep only recent facts (for \"latest\" questions) and min_similarity to drop off-topic ones. " +
			"Each fact carries occurred_at and age_days, so staleness is visible.",
		InputSchema: facts,
		Annotations: readOnly,
	}, func(ctx context.Context, in factSearchArgs) (any, error) {
		var days *int // nil: any age. Like limit, 0 counts as omitted.
		if in.Days > 0 {
			days = &in.Days
		}
		return s.query.SearchFacts(ctx, in.Query, in.Limit, days, in.MinSimilarity)
	})

	addTool(s, &sdk.Tool{
		Name:        "get_recent_news",
		Description: "Get the latest N news items, optionally filtered to fantasy-relevant only.",
		InputSchema: argSchema[recentNewsArgs](map[string]any{paramLimit: 10, paramRelevantOnly: false}),
		Annotations: readOnly,
	}, func(ctx context.Context, in recentNewsArgs) (any, error) {
		return s.query.GetRecentNews(ctx, in.Limit, in.RelevantOnly)
	})
}
