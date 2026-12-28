package query

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/dbtest"
)

func TestIntegration_StoriesRankByRecentArticles(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	store := func(story, source int, headline string, hoursOld int) {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", story)
		dbtest.Exec(t, pool, "INSERT INTO story_cluster (id) VALUES ($1::uuid) ON CONFLICT DO NOTHING", id)
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, cluster_id, title, published_at, is_relevant, is_news)
			SELECT id, $1::uuid, $2::text, now() - make_interval(hours => $3), $2 <> 'Not relevant', $2 <> 'Old version'
			FROM source ORDER BY name OFFSET $4 LIMIT 1`, id, headline, hoursOld, source)
	}
	for range 12 {
		store(1, 0, "Rankings", 72)
	}
	store(1, 0, "Rankings, updated", 2)
	store(2, 0, "Allen hurt", 6)
	store(2, 1, "Allen out", 5)
	store(2, 2, "Old version", 1)
	store(2, 2, "Not relevant", 1)
	store(3, 0, "Trade", 1)
	store(4, 0, "Two days ago", 48)
	store(5, 0, "One source", 2)
	store(5, 0, "One source, updated", 1)

	for hours, want := range map[int][]string{
		24: {"Allen out (2)", "One source, updated (2)", "Trade (1)", "Rankings, updated (1)"},
		96: {"Rankings, updated (13)", "Allen out (2)", "One source, updated (2)", "Trade (1)", "Two days ago (1)"},
	} {
		stories, err := s.GetStories(t.Context(), hours, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, story := range stories {
			got = append(got, fmt.Sprintf("%s (%d)", story["title"], story["item_count"]))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%d hours: got %q, want %q", hours, got, want)
		}
	}

	// The dates are those of the whole story, also outside of the window.
	stories, err := s.GetStories(t.Context(), 24, 4)
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now().Add(-72 * time.Hour).UTC().Format("2006-01-02")
	if first, ok := stories[3]["first_seen_at"].(string); !ok || !strings.HasPrefix(first, begin) {
		t.Errorf("the rankings began %v, want %s", stories[3]["first_seen_at"], begin)
	}

	// Undated feed entries fall back to fetched_at instead of sorting NULL ahead of newer dated headlines.
	story6 := "00000000-0000-4000-8000-000000000006"
	dbtest.Exec(t, pool, "INSERT INTO story_cluster (id) VALUES ($1::uuid)", story6)
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, cluster_id, title, published_at, fetched_at, is_relevant, is_news)
		SELECT id, $1::uuid, 'Undated earlier fetch', NULL, now() - interval '3 hours', true, true
		FROM source ORDER BY name LIMIT 1`, story6)
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, cluster_id, title, published_at, fetched_at, is_relevant, is_news)
		SELECT id, $1::uuid, 'Dated newer update', now() - interval '30 minutes', now() - interval '30 minutes', true, true
		FROM source ORDER BY name OFFSET 1 LIMIT 1`, story6)
	stories, err = s.GetStories(t.Context(), 24, 10)
	if err != nil {
		t.Fatal(err)
	}
	if stories[0]["title"] != "Dated newer update" || stories[0]["item_count"] != 2 {
		t.Errorf("top story = %v, want Dated newer update with 2 items", stories[0])
	}
}
