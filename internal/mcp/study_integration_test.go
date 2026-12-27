package mcp

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// serveStudyLeague answers as the Sleeper API does for a user "me" who has Bucky
// Irving in the league Alpha, where Sean Tucker is a free agent.
func serveStudyLeague(t *testing.T) string {
	t.Helper()
	answers := map[string]string{
		"/state/nfl":                `{"week":16,"season":"2026","season_type":"regular"}`,
		"/user/me/leagues/nfl/2026": `[{"league_id":"1","name":"Alpha","status":"in_season","settings":{"type":2}}]`,
		"/league/1/rosters":         `[{"roster_id":1,"owner_id":"me","players":["2"]}]`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// newsTitles returns the titles of the articles in a result.
func newsTitles(result map[string]any) string {
	news, _ := result["recent_news"].([]any)
	titles := make([]string, len(news))
	for i := range news {
		article, _ := news[i].(map[string]any)
		titles[i], _ = article["title"].(string)
	}
	return strings.Join(titles, ", ")
}

// newStudyServer returns a server for the user "me" with a story of two articles of the
// last hours, and an older article.
func newStudyServer(t *testing.T) *Server {
	t.Helper()
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, full_name, position, team, active) VALUES
		('2', 'Bucky Irving', 'RB', 'TB', true), ('3', 'Sean Tucker', 'RB', 'TB', true)`)
	dbtest.Exec(t, pool, `
		WITH story AS (INSERT INTO story_cluster DEFAULT VALUES RETURNING id)
		INSERT INTO news_item (source_id, cluster_id, is_news, title, is_relevant, url, news_story, published_at)
		SELECT source.id, story.id, true, a.title, true, 'https://news.test/a', a.summary, now() - a.age
		FROM story, (SELECT id FROM source LIMIT 1) source, (VALUES
			('Sean Tucker: Will start Sunday', 'He is the lead back.', interval '1 hour'),
			('Bucky Irving: Ruled out', 'He has a sore ankle.', interval '2 hours'),
			('An older article', 'It is from last week.', interval '7 days')) AS a (title, summary, age)`)
	server := New(":0", query.New(pool, nil, sleeper.New(serveStudyLeague(t))))
	server.SetDefaultUserID("me")
	return server
}

func callStudyTool(t *testing.T, server *Server, args string) map[string]any {
	t.Helper()
	text, failed := callToolOverHTTP(t, server, "get_study_material", args)
	var result map[string]any
	if failed || json.Unmarshal([]byte(text), &result) != nil {
		t.Fatalf("%s: %s", args, text)
	}
	return result
}

// The calls from before there were tiers still find what they need.
func TestIntegration_StudyMaterialToolKeepsItsFields(t *testing.T) {
	server := newStudyServer(t)
	for _, args := range []string{`{}`, `{"hours":24}`} {
		got := callStudyTool(t, server, args)
		if digest, _ := got["digest"].(string); !strings.HasPrefix(digest, "# Self-Study Material\n") ||
			!strings.Contains(digest, "## My Rostered Players") || !strings.Contains(digest, "He has a sore ankle.") {
			t.Errorf("%s: digest\n%s", args, digest)
		}
		if want := "Bucky Irving: Ruled out, Sean Tucker: Will start Sunday"; newsTitles(got) != want {
			t.Errorf("%s: news %q, want %q", args, newsTitles(got), want)
		}
		news, _ := got["recent_news"].([]any)
		first, _ := news[0].(map[string]any)
		for _, field := range []string{"id", "title", "url", "source", "is_relevant", "published_at"} {
			if first[field] == nil {
				t.Errorf("%s: an article has no %s: %v", args, field, first)
			}
		}
		if stories, _ := got["stories"].([]any); len(stories) != 1 {
			t.Errorf("%s: stories %v, want one", args, got["stories"])
		}
	}
}

func TestIntegration_StudyMaterialToolArguments(t *testing.T) {
	server := newStudyServer(t)
	for args, want := range map[string]struct {
		keys, news string
		stories    int
	}{
		`{"format":"markdown"}`: {"digest", "", 0},
		`{"format":"json"}`: {
			"market_watchlist my_players recent_news roster_context stories", "Bucky Irving: Ruled out, Sean Tucker: Will start Sunday", 1,
		},
		`{"max_news":1,"max_stories":0}`: {
			"digest market_watchlist my_players recent_news roster_context stories", "Bucky Irving: Ruled out", 0,
		},
		`{"include_roster_context":false}`: {"digest recent_news stories", "Sean Tucker: Will start Sunday, Bucky Irving: Ruled out", 1},
		`{"hours":200,"include_roster_context":false,"format":"json"}`: {
			"recent_news stories", "Sean Tucker: Will start Sunday, Bucky Irving: Ruled out, An older article", 1,
		},
	} {
		got := callStudyTool(t, server, args)
		keys := strings.Join(slices.Sorted(maps.Keys(got)), " ")
		stories, _ := got["stories"].([]any)
		if keys != want.keys || newsTitles(got) != want.news || len(stories) != want.stories {
			t.Errorf("%s: %s with the news %q and %d stories, want %+v", args, keys, newsTitles(got), len(stories), want)
		}
	}
	if text, failed := callToolOverHTTP(t, server, "get_study_material", `{"format":"html"}`); !failed {
		t.Errorf("an unknown format returns %s", text)
	}
}
