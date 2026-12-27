package mcp

import (
	"context"
	"errors"

	"ff-engine/internal/query"
)

const (
	paramHours         = "hours"
	paramFormat        = "format"
	paramMaxStories    = "max_stories"
	paramMaxNews       = "max_news"
	paramRosterContext = "include_roster_context"
)

var errNoStudyUser = errors.New(paramRosterContext + " needs a " + paramUserID + ", because no user is configured")

// registerStudyTool registers the digest for agents that study the news.
func (s *Server) registerStudyTool() {
	userIDProp := map[string]any{
		schemaType: schemaTypeString, schemaDescription: "Sleeper user whose teams the news is sorted for",
	}
	rosterContextProp := map[string]any{
		schemaType: schemaTypeBoolean, schemaDescription: "Sort the news by the teams of the user. Without a user the default is false",
	}
	if s.cfg.DefaultUserID != "" {
		userIDProp[schemaDefault] = s.cfg.DefaultUserID
		rosterContextProp[schemaDefault] = true
	}
	s.registerTool(Tool{
		Name: "get_study_material",
		Description: "Get the news of the last hours for agent self-study, sorted by what it means for a user's Sleeper " +
			"teams. My Rostered Players has everything that names a player of the user, with the leagues. Market Watchlist " +
			"has injuries, role changes, transactions, breakouts and waiver or trade tips about other players, and in which " +
			"leagues of the user they are free agents. Leagues in which the user is out or has no players are skipped. " +
			"Betting articles are left out unless something happened to a player. Returns the digest as markdown, and lists " +
			"of stories, articles and players with player_ids, signals and tier. An article without a summary yet has the " +
			"text of its feed.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramHours:         map[string]any{schemaType: schemaTypeInteger, schemaDefault: 24},
				paramUserID:        userIDProp,
				paramRosterContext: rosterContextProp,
				paramMaxStories: map[string]any{
					schemaType: schemaTypeInteger, schemaDefault: query.DefaultStudyStories, schemaDescription: "0 for no stories",
				},
				paramMaxNews: map[string]any{
					schemaType: schemaTypeInteger, schemaDefault: query.DefaultStudyNews,
					schemaDescription: "0 for no articles. Those about players of the user come first, and up to a third is " +
						"for the market watchlist",
				},
				paramFormat: map[string]any{
					schemaType: schemaTypeString, schemaDefault: query.StudyBoth,
					schemaEnum: []string{query.StudyBoth, query.StudyMarkdown, query.StudyJSON},
					schemaDescription: "markdown is only the digest and the shortest, json only the lists with the summaries. " +
						"both has the summaries only in the digest",
				},
			},
		},
		Annotations: map[string]any{readOnlyHint: true},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			userID := s.teamUser(args)
			if !getBoolDefault(args, paramRosterContext, userID != "") {
				userID = ""
			} else if userID == "" {
				return nil, errNoStudyUser
			}
			return s.query.GetStudyMaterial(ctx, &query.StudyOptions{
				Hours:      getInt(args, paramHours, 0),
				MaxStories: getInt(args, paramMaxStories, -1),
				MaxNews:    getInt(args, paramMaxNews, -1),
				Format:     getStr(args, paramFormat),
				UserID:     userID,
			})
		},
	})
}
