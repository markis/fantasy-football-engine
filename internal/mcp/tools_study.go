package mcp

import (
	"context"
	"errors"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/query"
)

var errNoStudyUser = errors.New("include_roster_context needs a user_id, because no user is configured")

type studyArgs struct {
	Hours         int    `json:"hours,omitempty"`
	UserID        string `json:"user_id,omitempty"                jsonschema:"Sleeper user whose teams the news is sorted for"`
	RosterContext *bool  `json:"include_roster_context,omitempty" jsonschema:"Sort the news by the teams of the user. Without a user the default is false"`
	MaxStories    int    `json:"max_stories,omitempty"            jsonschema:"0 for no stories"`
	MaxNews       int    `json:"max_news,omitempty"               jsonschema:"0 for no articles. Those about players of the user come first, and up to a third is for the market watchlist"`
	Format        string `json:"format,omitempty"                 jsonschema:"markdown is only the digest and the shortest, json only the lists with the summaries. both has the summaries only in the digest"`
}

// registerStudyTool registers the digest for agents that study the news.
func (s *Server) registerStudyTool() {
	defaults := map[string]any{
		"hours":       24,
		"max_stories": query.DefaultStudyStories,
		"max_news":    query.DefaultStudyNews,
		"format":      query.StudyBoth,
	}
	if s.cfg.DefaultUserID != "" {
		defaults["user_id"] = s.cfg.DefaultUserID
		defaults["include_roster_context"] = true
	}
	schema := argSchema[studyArgs](defaults)
	schema.Properties["format"].Enum = []any{query.StudyBoth, query.StudyMarkdown, query.StudyJSON}

	addTool(s, &sdk.Tool{
		Name: "get_study_material",
		Description: "Get the news of the last hours for agent self-study, sorted by what it means for a user's Sleeper " +
			"teams. My Rostered Players has everything that names a player of the user, with the leagues. Market Watchlist " +
			"has injuries, role changes, transactions, breakouts and waiver or trade tips about other players, and in which " +
			"leagues of the user they are free agents that a lineup slot can start. Of players on no team in these leagues, " +
			"only those at QB, RB, WR and TE count. Leagues in which the user is out or has no players are skipped. " +
			"Betting articles are left out unless something happened to a player. Returns the digest as markdown, and lists " +
			"of stories, articles and players with player_ids, signals and tier. An article without a summary yet has the " +
			"text of its feed.",
		InputSchema: schema,
		Annotations: readOnly,
	}, func(ctx context.Context, in studyArgs) (any, error) {
		forUser := in.UserID != ""
		if in.RosterContext != nil {
			forUser = *in.RosterContext
		}
		if !forUser {
			in.UserID = ""
		} else if in.UserID == "" {
			return nil, errNoStudyUser
		}
		return s.query.GetStudyMaterial(ctx, &query.StudyOptions{
			Hours:      in.Hours,
			MaxStories: in.MaxStories,
			MaxNews:    in.MaxNews,
			Format:     in.Format,
			UserID:     in.UserID,
		})
	})
}
