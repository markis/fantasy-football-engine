package query

import (
	"slices"
	"testing"

	"ff-engine/internal/dbtest"
)

func TestIntegration_SearchNewsLeavesOutEvergreenArticles(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := newSearchService(t, pool)
	storeNews(t, pool, "news", "1 hour", true, 0.5, dbtest.Vector("1", "1"))
	storeNews(t, pool, "not judged yet", "1 hour", true, 0.5, dbtest.Vector("1", "2"))
	storeNews(t, pool, "evergreen", "1 hour", true, 0.5, dbtest.Vector("1"))
	dbtest.Exec(t, pool, "UPDATE news_item SET is_news = CASE title WHEN 'news' THEN true WHEN 'evergreen' THEN false END")

	rows, err := s.SearchNews(t.Context(), "q", 10, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := values(rows, colTitle), []string{"news", "not judged yet"}; !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}

func TestIntegration_StudyMaterialKeepsNewsInsideItsWindow(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	storeNews(t, pool, "fresh", "1 hour", true, 0.5)
	storeNews(t, pool, "two days old", "2 days", true, 0.5)
	dbtest.Exec(t, pool, "UPDATE news_item SET is_news = true")

	for hours, want := range map[int][]string{6: {"fresh"}, 72: {"fresh", "two days old"}} {
		got, err := s.GetStudyMaterial(t.Context(), hours)
		if err != nil {
			t.Fatal(err)
		}
		news, ok := got["recent_news"].([]map[string]any)
		if !ok {
			t.Fatalf("recent_news is %T", got["recent_news"])
		}
		if titles := values(news, colTitle); !slices.Equal(titles, want) {
			t.Errorf("%d hours: news %q, want %q", hours, titles, want)
		}
	}
}

// Sleeper gives a renewed league a new id, and last season's copy stays in the
// database with its old rosters and records.
func TestIntegration_LeaguemateToolsIgnoreRenewedLeagues(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	dbtest.Exec(t, pool, `
		INSERT INTO sleeper_user (user_id, username, is_markis) VALUES ('me', 'me', true), ('rival', 'rival', false)`)
	dbtest.Exec(t, pool, `
		INSERT INTO league (league_id, name, season, previous_league_id, is_markis_league)
		VALUES ('old', 'Dynasty', '2025', NULL, true), ('new', 'Dynasty', '2026', 'old', true)`)
	dbtest.Exec(t, pool, `
		INSERT INTO league_manager (league_id, user_id, roster_id, is_markis, wins, losses, ties)
		VALUES ('old', 'me', 1, true, 9, 5, 0), ('new', 'me', 1, true, 0, 1, 0),
		       ('old', 'rival', 2, false, 2, 12, 0), ('new', 'rival', 2, false, 1, 0, 0)`)
	// "traded" went from me to the rival after last season.
	dbtest.Exec(t, pool, `
		INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id)
		VALUES ('old', 1, 'traded'), ('new', 2, 'traded'), ('old', 2, 'kept'), ('new', 2, 'kept')`)

	overlap, err := s.LeaguemateOverlap(t.Context(), "traded", true)
	if err != nil {
		t.Fatal(err)
	}
	if overlap["markis_owns"] != false {
		t.Errorf("markis_owns = %v for a player traded away, want false", overlap["markis_owns"])
	}
	owners, _ := overlap["owners"].([]map[string]any)
	if got := values(owners, "username"); !slices.Equal(got, []string{"rival"}) {
		t.Errorf("owners = %q, want only the rival", got)
	}

	overlap, err = s.LeaguemateOverlap(t.Context(), "kept", false)
	if err != nil {
		t.Fatal(err)
	}
	owners, _ = overlap["owners"].([]map[string]any)
	if got := values(owners, "total_leagues"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("total_leagues = %q, want 1", got)
	}

	profile, err := s.ManagerProfile(t.Context(), "rival")
	if err != nil {
		t.Fatal(err)
	}
	leagues, _ := profile[colLeagues].([]map[string]any)
	if got := values(leagues, colLeagueID); !slices.Equal(got, []string{"new"}) {
		t.Errorf("leagues = %q, want only the new one", got)
	}
	standings, _ := profile["standings"].(map[string]any)
	if standings[colLeagues] != 1 || standings["wins"] != 1 || standings["losses"] != 0 {
		t.Errorf("standings = %v, want 1-0 in one league", standings)
	}
	if held, _ := profile["most_held"].([]map[string]any); len(held) != 0 {
		t.Errorf("most_held = %v, want none: no player is in two current leagues", held)
	}
}
