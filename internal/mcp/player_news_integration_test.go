package mcp

import (
	"encoding/json"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
)

func TestIntegration_PlayerNewsArguments(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, search_full_name, position, team_abbr, active)
		VALUES ('4984', 'Josh Allen', 'joshallen', 'QB', 'BUF', true)`)
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, url, news_story, published_at)
		SELECT source.id, true, 'Josh Allen on day ' || days, 'https://news.test/' || days, 'A story.', now() - make_interval(days => days)
		FROM (SELECT id FROM source LIMIT 1) source, unnest(ARRAY[1, 2, 3, 4, 40]) AS days`)
	s := New(":0", query.New(pool, nil, nil), &Config{})
	for args, want := range map[string]struct {
		items int
		story bool
	}{
		``:                       {3, true},
		`,"limit":0,"days":0`:    {3, true},
		`,"limit":2`:             {2, true},
		`,"limit":9`:             {4, true},
		`,"limit":9,"days":60`:   {5, true},
		`,"include_story":true`:  {3, true},
		`,"include_story":false`: {3, false},
		`,"include_story":null`:  {3, true},
	} {
		text, failed := callToolOverHTTP(t, s, "get_player_news", `{"player_ids":["4984"]`+args+`}`)
		var players []struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(text), &players); err != nil || failed || len(players) != 1 {
			t.Fatalf("%s: %s (%v)", args, text, err)
		}
		items := players[0].Items
		if len(items) != want.items {
			t.Errorf("%s: got %d items, want %d", args, len(items), want.items)
			continue
		}
		if _, hasStory := items[0]["story"]; hasStory != want.story {
			t.Errorf("%s: with the story: %v, want %v", args, hasStory, want.story)
		}
	}
}
