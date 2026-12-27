package query

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/dbtest"
)

// studyNews returns the headlines and the text of a digest.
func studyNews(t *testing.T, s *Service, hours int) ([]string, string) {
	t.Helper()
	got, err := s.GetStudyMaterial(t.Context(), hours)
	if err != nil {
		t.Fatal(err)
	}
	news, ok := got["recent_news"].([]map[string]any)
	if !ok {
		t.Fatalf("recent_news is %T", got["recent_news"])
	}
	return values(news, colTitle), fmt.Sprint(got["digest"])
}

func TestIntegration_StudyMaterialKeepsNewsInsideItsWindow(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	storeNews(t, pool, "fresh", "1 hour", true, 0.5)
	storeNews(t, pool, "two days old", "2 days", true, 0.5)
	dbtest.Exec(t, pool, "UPDATE news_item SET is_news = true")

	for hours, want := range map[int][]string{6: {"fresh"}, 72: {"fresh", "two days old"}} {
		if got, _ := studyNews(t, s, hours); !slices.Equal(got, want) {
			t.Errorf("%d hours: news %q, want %q", hours, got, want)
		}
	}
}

func TestIntegration_StudyMaterialLeavesOutBettingAndEmptyArticles(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	for i, article := range []struct {
		story                int
		title, text, written string
	}{
		{1, "Bijan Robinson: Won't play in Week 16", "", "skipped:empty"},
		{2, "NFL Week 16 odds, predictions, expert picks", "The Bills are favored.", "m"},
		{2, "Bills vs. Broncos prediction", "Allen faces a good defense.", "m"},
		{3, "Best Bets for Sunday", "Take the over.", "m"},
		{3, "Kalshi promo code: Claim $55 bonus", "Sign up.", "m"},
		{4, "NFL & NCAA Pass Protection Tracker", "", "skipped:nothing"},
		{5, "Alphabet of waiver wire adds", "", ""}, // still waits for its summary
	} {
		story := fmt.Sprintf("00000000-0000-4000-8000-%012d", article.story)
		dbtest.Exec(t, pool, "INSERT INTO story_cluster (id) VALUES ($1::uuid) ON CONFLICT DO NOTHING", story)
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, cluster_id, is_news, title, news_story, news_story_model, is_relevant, published_at)
			SELECT id, $1::uuid, true, $2, nullif($3, ''), nullif($4, ''), true, now() - make_interval(hours => $5)
			FROM source LIMIT 1`, story, article.title, article.text, article.written, i+1)
	}

	titles, digest := studyNews(t, s, 24)
	want := []string{"Bijan Robinson: Won't play in Week 16", "Bills vs. Broncos prediction", "Alphabet of waiver wire adds"}
	if !slices.Equal(titles, want) {
		t.Errorf("news %q, want %q", titles, want)
	}
	stories, news, _ := strings.Cut(digest, "## Recent News")
	for _, unwanted := range []string{"odds", "Best Bets", "promo code", "Tracker", "Items: 2"} {
		if strings.Contains(stories, unwanted) || strings.Contains(news, unwanted) {
			t.Errorf("the digest has %q:\n%s", unwanted, digest)
		}
	}
	if strings.Count(stories, "### ") != 3 || !strings.Contains(news, "> Allen faces a good defense.") {
		t.Errorf("the digest lacks a story or a summary:\n%s", digest)
	}

	// The other tools still have everything.
	all, err := s.GetStories(t.Context(), 24, 10)
	if err != nil || len(all) != 5 {
		t.Errorf("get_stories has %d stories, want 5 (%v)", len(all), err)
	}
}

func TestIntegration_StudyMaterialSaysHowFarItGoesBack(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT source.id, true, 'Article ' || n, true, date_trunc('minute', now()) - make_interval(mins => n)
		FROM (SELECT id FROM source LIMIT 1) AS source, generate_series(1, $1) n`, studyNewsLimit)
	const cut = "_Only the newest "
	if titles, digest := studyNews(t, s, 24); len(titles) != studyNewsLimit || strings.Contains(digest, cut) {
		t.Errorf("got %d of %d articles, said to be cut: %v", len(titles), studyNewsLimit, strings.Contains(digest, cut))
	}

	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT id, true, 'One too many', true, now() - interval '20 hours' FROM source LIMIT 1`)
	oldest := dbtest.Rows[string](t, pool, `
		SELECT to_char(min(published_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM news_item WHERE title <> 'One too many'`)[0]
	titles, digest := studyNews(t, s, 24)
	if len(titles) != studyNewsLimit || slices.Contains(titles, "One too many") {
		t.Errorf("got %d articles, want the newest %d", len(titles), studyNewsLimit)
	}
	if want := "_Only the newest 100 articles, back to " + oldest + "._"; !strings.Contains(digest, want) {
		t.Errorf("the digest lacks %q:\n%.300s", want, digest)
	}
}
