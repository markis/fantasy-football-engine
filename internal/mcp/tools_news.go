package mcp

import "context"

// newsSearchFunc is the signature shared by SearchNews.
type newsSearchFunc func(ctx context.Context, query string, limit, days int, relevantOnly bool) ([]map[string]any, error)

// registerNewsTools registers the news, story and fact tools.
func (s *Server) registerNewsTools() {
	s.registerNewsSearchTool("search_news",
		"Semantic search over fantasy football news items using chunked embeddings, returning unique news items. "+
			"Without days it covers the news since the last Sunday or, outside the season, of the last 30 days. "+
			"Set days to look further back.",
		s.query.SearchNews)

	s.registerTool(Tool{
		Name: "get_player_news",
		Description: "Get recent news for several players in one call, instead of one search_news per player. " +
			"Returns one entry per requested player, given by name or Sleeper player ID, with the items that name " +
			"the player, newest first, each with an excerpt around the name. Three items and the generated story " +
			"per player by default, as before; lower limit or set include_story=false for a smaller response. A " +
			"player without news in the period comes back with an empty items list. shared_name means that another " +
			"active player has the same name, so check whom an item is about. " + descUnclearName + " At most 20 players.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramPlayerIDs: map[string]any{
					schemaType:        schemaTypeArray,
					schemaItems:       map[string]any{schemaType: schemaTypeString},
					schemaDescription: "Names or Sleeper player IDs, in the order the news is wanted",
					schemaMinItems:    1,
					schemaMaxItems:    20,
				},
				paramDays: map[string]any{
					schemaType: schemaTypeInteger, schemaDefault: 30, schemaDescription: "Only items from last N days",
				},
				paramLimit: map[string]any{
					schemaType: schemaTypeInteger, schemaDefault: 3, schemaDescription: "Items per player, at most 10",
				},
				"include_story": map[string]any{
					schemaType:        schemaTypeBoolean,
					schemaDefault:     true,
					schemaDescription: "Include each item's full generated story (default true); false keeps the excerpt only",
				},
			},
			schemaRequired: []string{paramPlayerIDs},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			// The query applies the defaults: like limit, 0 days counts as omitted.
			return s.query.GetPlayerNews(ctx, toStrSlice(args[paramPlayerIDs]), getInt(args, paramDays, 0),
				getInt(args, paramLimit, 0), getBoolDefault(args, "include_story", true))
		},
	})

	s.registerTool(Tool{
		Name: "get_stories",
		Description: "Get the most important stories of the last hours. A story holds the articles about one subject, " +
			"published within seven days. Its title is the newest headline.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"hours":    map[string]any{schemaType: schemaTypeInteger, schemaDefault: 24},
				paramLimit: map[string]any{schemaType: schemaTypeInteger, schemaDefault: 5},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			hours := getInt(args, "hours", 24)
			limit := getInt(args, paramLimit, 5)
			return s.query.GetStories(ctx, hours, limit)
		},
	})

	s.registerTool(Tool{
		Name: "search_facts",
		Description: "Semantic search over extracted fantasy football facts, ranked by similarity blended with recency. " +
			"Set days to keep only recent facts (for \"latest\" questions) and min_similarity to drop off-topic ones. " +
			"Each fact carries occurred_at and age_days, so staleness is visible.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramQuery: map[string]any{schemaType: schemaTypeString},
				paramLimit: map[string]any{schemaType: schemaTypeInteger, schemaDefault: 10},
				paramDays: map[string]any{
					schemaType:        schemaTypeInteger,
					schemaDescription: "Only facts from the last N days",
				},
				"min_similarity": map[string]any{
					schemaType:        "number",
					schemaDescription: "Drop facts with a cosine similarity below this (0-1)",
					"minimum":         0,
					"maximum":         1,
				},
			},
			schemaRequired: []string{paramQuery},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := getStr(args, paramQuery)
			limit := getInt(args, paramLimit, 10)
			var days *int // nil: any age. Like limit, 0 counts as omitted.
			if n := getInt(args, paramDays, 0); n > 0 {
				days = &n
			}
			return s.query.SearchFacts(ctx, q, limit, days, optionalFloat(args, "min_similarity"))
		},
	})

	s.registerTool(Tool{
		Name:        "get_recent_news",
		Description: "Get the latest N news items, optionally filtered to fantasy-relevant only.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramLimit:      map[string]any{schemaType: schemaTypeInteger, schemaDefault: 10},
				"relevant_only": map[string]any{schemaType: schemaTypeBoolean, schemaDefault: false},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			limit := getInt(args, "limit", 10)
			relevant := getBool(args, "relevant_only")
			return s.query.GetRecentNews(ctx, limit, relevant)
		},
	})
	// Self-study
	s.registerTool(Tool{
		Name: "get_study_material",
		Description: "Get a digest of the last hours for agent self-study: the top stories, and the relevant news with summaries, " +
			"without betting articles. Returns the digest as markdown, and its stories and articles with links and dates.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				"hours": map[string]any{"type": "integer", "default": 24},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			hours := getInt(args, "hours", 24)
			return s.query.GetStudyMaterial(ctx, hours)
		},
	})
}

func (s *Server) registerNewsSearchTool(name, description string, search newsSearchFunc) {
	s.registerTool(Tool{
		Name:        name,
		Description: description,
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramQuery:        map[string]any{schemaType: schemaTypeString, schemaDescription: "Search query"},
				paramLimit:        map[string]any{schemaType: schemaTypeInteger, schemaDefault: 10},
				paramDays:         map[string]any{schemaType: schemaTypeInteger, schemaDescription: "Only items from last N days"},
				paramRelevantOnly: map[string]any{schemaType: schemaTypeBoolean, schemaDefault: false},
			},
			schemaRequired: []string{paramQuery},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			q := getStr(args, paramQuery)
			limit := getInt(args, paramLimit, 10)
			// The query applies the default: like limit, 0 days counts as omitted.
			days := getInt(args, paramDays, 0)
			relevant := getBool(args, paramRelevantOnly)
			return search(ctx, q, limit, days, relevant)
		},
	})
}
