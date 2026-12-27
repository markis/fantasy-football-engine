package query

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
	"ff-engine/internal/embed"
	"ff-engine/internal/sleeper"
)

// newSearchService returns a service whose every search text has the embedding
// (1, 0, 0, …). It is not the season, so a news search covers 30 days by default.
func newSearchService(t *testing.T, pool *db.Pool) *Service {
	t.Helper()
	vec := make([]float32, 768)
	vec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vec}}}); err != nil {
			t.Errorf("encode embedding: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return New(pool, embed.New(srv.URL, "test"), sleeper.New(newStubServer(t, `{"week":0,"season_type":"off"}`)))
}

// storeNews stores an article with one chunk per embedding.
func storeNews(t *testing.T, pool *db.Pool, title, age string, relevant bool, quality float64, embeddings ...string) {
	t.Helper()
	dbtest.Exec(t, pool, `
		WITH item AS (
			INSERT INTO news_item (source_id, title, published_at, is_relevant, quality_score)
			SELECT id, $1, now() - $2::interval, $3, $4 FROM source ORDER BY name LIMIT 1
			RETURNING id
		)
		INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text, embedding)
		SELECT item.id, n, 'text', vec::vector FROM item, unnest($5::text[]) WITH ORDINALITY AS chunk (vec, n)
	`, title, age, relevant, quality, embeddings)
}

func values(rows []map[string]any, key string) []string {
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, fmt.Sprint(row[key]))
	}
	return got
}

func TestIntegration_SearchNews(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := newSearchService(t, pool)

	storeNews(t, pool, "closest", "1 hour", true, 0.5, dbtest.Vector("0", "1"), dbtest.Vector("1", "0.1"))
	storeNews(t, pool, "second", "1 hour", true, 0.5, dbtest.Vector("1", "0.5"), dbtest.Vector("1", "0.6"))
	storeNews(t, pool, "old", "10 days", true, 0.5, dbtest.Vector("1", "1"))
	storeNews(t, pool, "irrelevant", "1 hour", false, 0.5, dbtest.Vector("1", "2"))
	storeNews(t, pool, "duplicate", "1 hour", true, -0.3, dbtest.Vector("1"))
	storeNews(t, pool, "no direction", "1 hour", true, 0.5, dbtest.Vector("0"))

	check := func(name string, limit, days int, relevantOnly bool, want ...string) {
		t.Helper()
		rows, err := s.SearchNews(t.Context(), "q", limit, days, relevantOnly)
		if err != nil {
			t.Fatal(err)
		}
		if got := values(rows, colTitle); !slices.Equal(got, want) {
			t.Errorf("%s: found %q, want %q", name, got, want)
		}
	}
	check("all", 10, 0, false, "closest", "second", "old", "irrelevant")
	check("relevant", 10, 0, true, "closest", "second", "old")
	check("recent and relevant", 10, 7, true, "closest", "second")
	check("limit", 1, 0, false, "closest")

	// Hidden chunks now fill everything that the index scan returns, so only
	// the exact search still reaches the visible articles.
	hidden := slices.Repeat([]string{dbtest.Vector("1")}, 2*searchNewsMinOverfetchRows)
	storeNews(t, pool, "long duplicate", "1 hour", true, -0.3, hidden...)
	check("behind hidden chunks", 2, 0, true, "closest", "second")
}

// An item whose feed gave no date is stored with a NULL published_at (until the
// ingest fallback fills it) but a fetched_at. The recency filters must still see
// it, or it is silently unreachable.
func TestIntegration_SearchNewsFindsItemsDatedFromFetch(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := newSearchService(t, pool)
	dbtest.Exec(t, pool, `
		WITH item AS (
			INSERT INTO news_item (source_id, title, published_at, fetched_at, is_relevant, quality_score)
			SELECT id, 'undated', NULL, now() - interval '1 hour', true, 0.5 FROM source ORDER BY name LIMIT 1
			RETURNING id
		)
		INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text, embedding)
		SELECT item.id, 0, 'text', $1::vector FROM item
	`, dbtest.Vector("1"))

	rows, err := s.SearchNews(t.Context(), "q", 5, 7, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := values(rows, colTitle); !slices.Equal(got, []string{"undated"}) {
		t.Errorf("SearchNews(days=7) found %q, want the item dated from its fetch", got)
	}
	recent, err := s.GetRecentNews(t.Context(), 5, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := values(recent, colTitle); !slices.Equal(got, []string{"undated"}) {
		t.Errorf("GetRecentNews found %q, want the item dated from its fetch", got)
	}
}

func TestIntegration_SearchFacts(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := newSearchService(t, pool)
	storeNews(t, pool, "item", "1 hour", true, 0.5)
	dbtest.Exec(t, pool, `
		INSERT INTO fact (news_item_id, fact_text, occurred_at, embedding)
		SELECT id, fact.text, now(), fact.vec::vector
		FROM news_item, (VALUES ('third', $1), ('first', $2), ('second', $3), ('not embedded', NULL)) AS fact (text, vec)
	`, dbtest.Vector("0", "1"), dbtest.Vector("1"), dbtest.Vector("1", "1"))

	for limit, want := range map[int][]string{
		2:  {"first", "second"},
		10: {"first", "second", "third"},
	} {
		rows, err := s.SearchFacts(t.Context(), "q", limit, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := values(rows, "fact_text"); !slices.Equal(got, want) {
			t.Errorf("limit %d: found %q, want %q (rows %v)", limit, got, want, rows)
		}
	}
}

// A "latest X" query must prefer a slightly less similar recent fact to a
// near-identical old one, and an explicit window must exclude the old one.
func TestIntegration_SearchFactsRecency(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := newSearchService(t, pool)
	storeNews(t, pool, "item", "1 hour", true, 0.5)
	dbtest.Exec(t, pool, `
		INSERT INTO fact (news_item_id, fact_text, occurred_at, embedding)
		SELECT id, fact.text, now() - fact.age::interval, fact.vec::vector
		FROM news_item, (VALUES
			('old but exact', '200 days', $1),
			('recent but a little off', '1 hour', $2)
		) AS fact (text, age, vec)
	`, dbtest.Vector("1"), dbtest.Vector("1", "0.4"))

	rows, err := s.SearchFacts(t.Context(), "q", 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := values(rows, "fact_text"); !slices.Equal(got, []string{"recent but a little off", "old but exact"}) {
		t.Errorf("blended ranking found %q, want the recent fact first", got)
	}
	if age, ok := rows[0]["age_days"].(float64); !ok || age > 1 {
		t.Errorf("age_days = %v, want less than a day", rows[0]["age_days"])
	}

	days := 30
	rows, err = s.SearchFacts(t.Context(), "q", 10, &days, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := values(rows, "fact_text"); !slices.Equal(got, []string{"recent but a little off"}) {
		t.Errorf("days=30 found %q, want only the recent fact", got)
	}

	floor := 0.95
	rows, err = s.SearchFacts(t.Context(), "q", 10, nil, &floor)
	if err != nil {
		t.Fatal(err)
	}
	if got := values(rows, "fact_text"); !slices.Equal(got, []string{"old but exact"}) {
		t.Errorf("min_similarity found %q, want only the near-exact fact", got)
	}
}

// The fast forms must be able to use their vector index, and the exact forms
// must not, because an index scan can miss rows.
func TestIntegration_SearchPlans(t *testing.T) {
	pool := dbtest.Migrated(t)
	vec := dbtest.Vector("1")
	plan := func(sql string, args ...any) string {
		t.Helper()
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		// Without this, Postgres scans the whole of such a small table.
		if _, err = tx.Exec(t.Context(), "SET LOCAL enable_seqscan = off"); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(t.Context(), "EXPLAIN "+sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return lines.String()
	}

	var v pgvector.Vector
	if err := v.Parse(vec); err != nil {
		t.Fatal(err)
	}
	for _, exact := range []bool{false, true} {
		newsSQL, newsArgs := buildSearchNewsQuery(v, 10, time.Now().AddDate(0, 0, -30), false, exact)
		got := plan(newsSQL, newsArgs...)
		if ordered := strings.Contains(got, "news_chunk_embedding_idx") && strings.Contains(got, "Order By: (embedding <=>"); ordered == exact {
			t.Errorf("exact = %v, but the plan uses news_chunk_embedding_idx ordering = %v:\n%s", exact, ordered, got)
		}
	}

	// SearchFacts blends recency into the order, so it cannot use the HNSW
	// index; the fact table is small enough for an exact scan.
	factsPlan := plan(searchFactsSQL, v, nil, factRecencyWeight, factRecencyTauDays, 0.0, 10)
	if strings.Contains(factsPlan, "Order By: (embedding <=>") {
		t.Errorf("SearchFacts must not claim the vector index order:\n%s", factsPlan)
	}
}

func TestIntegration_SearchPlayers(t *testing.T) {
	pool := dbtest.Migrated(t)
	for id, p := range map[string][3]string{
		"1": {"Josh", "Allen", "QB"},
		"2": {"Keenan", "Allen", "WR"},
		"3": {"Allen", "Robinson", "WR"},
		"4": {"Jalen", "Hurts", "QB"},
	} {
		dbtest.Exec(t, pool, `
			INSERT INTO player (sleeper_player_id, first_name, last_name, full_name, search_full_name, position, active)
			VALUES ($1, $2, $3, $2 || ' ' || $3, lower($2 || $3), $4, true)`, id, p[0], p[1], p[2])
	}
	s := New(pool, nil, nil)
	qb := "QB"
	for _, tt := range []struct {
		query    string
		position *string
		want     []string
	}{
		{"allen", nil, []string{"1", "2", "3"}},
		{"allen", &qb, []string{"1"}}, // the position applies to every way of matching the name
	} {
		rows, err := s.SearchPlayers(t.Context(), tt.query, tt.position, 10)
		if err != nil {
			t.Fatal(err)
		}
		got := values(rows, colPlayerID)
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("SearchPlayers(%q, position %v) found players %q, want %q", tt.query, tt.position != nil, got, tt.want)
		}
	}
}

func TestIntegration_LeaguemateTools(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, sql := range []string{
		`INSERT INTO player (sleeper_player_id, first_name, last_name, full_name, search_full_name, position, active)
			VALUES ('p1', 'Josh', 'Allen', 'Josh Allen', 'joshallen', 'QB', true)`,
		`INSERT INTO league (league_id, name, is_owner_league)
			VALUES ('mine', 'Home', true), ('other', 'Away', false)`,
		`INSERT INTO sleeper_user (user_id, username, display_name, is_owner)
			VALUES ('u_me', 'owner', 'Owner', true), ('u_rival', 'rival', 'Rival', false)`,
		`INSERT INTO league_manager (league_id, user_id, roster_id, is_owner, wins, losses)
			VALUES ('mine', 'u_me', 1, true, 7, 3), ('mine', 'u_rival', 2, false, 6, 4), ('other', 'u_rival', 1, false, 8, 2)`,
		`INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id, slot)
			VALUES ('mine', 1, 'p1', 'starter'), ('mine', 2, 'p1', 'starter'), ('other', 1, 'p1', 'bench')`,
		`INSERT INTO leaguemate_transaction (transaction_id, league_id, type, status, roster_ids, is_owner_league)
			VALUES ('tx1', 'mine', 'trade', 'complete', '{1,2}', true)`,
		`INSERT INTO leaguemate_trade_asset (transaction_id, league_id, asset_type, sleeper_player_id, from_roster_id, to_roster_id)
			VALUES ('tx1', 'mine', 'player', 'p1', 2, 1)`,
		`INSERT INTO leaguemate_trade_asset (transaction_id, league_id, asset_type, pick_season, pick_round, from_roster_id, to_roster_id)
			VALUES ('tx1', 'mine', 'pick', '2027', 1, 1, 2)`,
	} {
		dbtest.Exec(t, pool, sql)
	}

	s := New(pool, nil, nil)
	overlap, err := s.LeaguemateOverlap(t.Context(), "p1", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	owners, _ := overlap["owners"].([]map[string]any)
	if overlap["owner_owns"] != true || len(owners) != 1 || owners[0]["user_id"] != "u_rival" {
		t.Errorf("LeaguemateOverlap(includeOwner=false) = %v", overlap)
	}
	withOwner, err := s.LeaguemateOverlap(t.Context(), "p1", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all, _ := withOwner["owners"].([]map[string]any); len(all) != 2 {
		t.Errorf("LeaguemateOverlap(includeOwner=true) owners = %v, want 2", all)
	}

	profile, err := s.ManagerProfile(t.Context(), "rival")
	if err != nil {
		t.Fatal(err)
	}
	leagues, _ := profile["leagues"].([]map[string]any)
	if len(leagues) != 2 || leagues[0]["league_id"] != "mine" || leagues[0]["is_owner_league"] != true {
		t.Errorf("ManagerProfile leagues = %v, want owner league first with is_owner_league=true", leagues)
	}

	trades, err := s.PlayerTradeValue(t.Context(), "p1", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(trades) != 1 || trades[0]["is_owner_league"] != true {
		t.Errorf("PlayerTradeValue = %v, want 1 trade with is_owner_league=true", trades)
	}
}

func TestIntegration_ManagerProfileHasTheLatestDossier(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, "INSERT INTO sleeper_user (user_id, username) VALUES ('43', 'rival'), ('44', 'other')")
	dbtest.Exec(t, pool, `
		INSERT INTO leaguemate_signal (snapshot_date, user_id, dossier, created_at) VALUES
			('2026-12-07', '43', 'Hoards picks.', '2026-12-08T13:00:00Z'),
			('2026-12-14', '43', 'Sells youth.', '2026-12-19T13:00:00Z'),
			('2026-12-21', '43', NULL, '2026-12-21T13:00:00Z'),
			('2026-12-21', '44', 'Never trades.', '2026-12-21T13:00:00Z')`)
	profile, err := New(pool, nil, nil).ManagerProfile(t.Context(), "rival")
	if err != nil {
		t.Fatal(err)
	}
	if profile["dossier"] != "Sells youth." || profile["dossier_date"] != "2026-12-19" {
		t.Errorf("dossier = %v of %v, want the latest one and the day it was written", profile["dossier"], profile["dossier_date"])
	}
}

// c owns the player in three leagues, a and b in two each, and mate only in yours.
func TestIntegration_LeaguemateOverlapOrderAndLimit(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, sql := range []string{
		`INSERT INTO sleeper_user (user_id, username) VALUES ('mate', 'mate'), ('c', 'c'), ('b', 'b'), ('a', 'a')`,
		`INSERT INTO league (league_id, name, is_owner_league) VALUES ('mine', 'Home', true)`,
		`INSERT INTO league (league_id, name) SELECT 'away' || n, 'Away ' || n FROM generate_series(1, 7) n`,
		`INSERT INTO league_manager (league_id, user_id, roster_id)
			VALUES ('mine', 'mate', 1), ('away1', 'c', 1), ('away2', 'c', 1), ('away3', 'c', 1),
			       ('away4', 'b', 1), ('away5', 'b', 1), ('away6', 'a', 1), ('away7', 'a', 1)`,
		`INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id)
			SELECT league_id, roster_id, 'p1' FROM league_manager`,
	} {
		dbtest.Exec(t, pool, sql)
	}
	s := New(pool, nil, nil)
	for limit, want := range map[int][]string{
		0: {"c", "a", "b", "mate"},
		1: {"c", "mate"},
		2: {"c", "a", "mate"},
		3: {"c", "a", "b", "mate"},
	} {
		overlap, err := s.LeaguemateOverlap(t.Context(), "p1", false, limit)
		if err != nil {
			t.Fatal(err)
		}
		owners, _ := overlap["owners"].([]map[string]any)
		if got := values(owners, "username"); !slices.Equal(got, want) {
			t.Errorf("limit %d: owners %q, want %q", limit, got, want)
		}
		if overlap["owner_count"] != 4 || overlap["truncated"] != (len(want) < 4) {
			t.Errorf("limit %d: owner_count=%v truncated=%v", limit, overlap["owner_count"], overlap["truncated"])
		}
	}
}

// Sleeper has no full name for a team defense.
func TestIntegration_RosterValuesNameTeamDefenses(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, first_name, last_name, full_name, position, active)
		VALUES ('BUF', 'Buffalo', 'Bills', NULL, 'DEF', true), ('1', 'Josh', 'Allen', 'Josh Allen', 'QB', true)`)
	s := New(pool, nil, nil)
	found, err := s.fetchRosterValues(t.Context(), []string{"BUF", "1"}, valueSource{name: srcDynastyDaddy, market: dynastyDaddyMarket})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"BUF": "Buffalo Bills", "1": "Josh Allen"} {
		if name := found[id].fullName; name == nil || *name != want {
			t.Errorf("full name of %s = %v, want %q", id, name, want)
		}
	}
}

func TestIntegration_GetPlayerNews(t *testing.T) {
	pool := dbtest.Migrated(t)
	for id, name := range map[string]string{
		"1": "A.J. Brown", "2": "Ja'Marr Chase", "3": "Malik Washington", "4": "Brevyn Spann-Ford", "5": "Michael Carter",
		"6": "Michael Carter", "7": "Amon-Ra St. Brown", "8": "Marvin Harrison Jr.", "9": "Quiet Player",
	} {
		dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, full_name, position, team_abbr, active)
			VALUES ($1, $2, 'WR', 'SF', true)`, id, name)
	}
	dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, first_name, last_name, position, active)
		VALUES ('BUF', 'Buffalo', 'Bills', 'DEF', true)`)

	news := func(title, body, age string) {
		t.Helper()
		// Not marked relevant: enrichment does that later, if the LLM is up.
		dbtest.Exec(t, pool, `INSERT INTO news_item (source_id, title, content_text, published_at)
			SELECT id, $1, $2, now() - $3::interval FROM source ORDER BY name LIMIT 1`, title, body, age)
	}
	news("AJ Brown sits", "", "4 days")
	news("A. J. Brown returns", "", "3 days")
	news("Amon-Ra St. Brown has a day", "", "2 days")
	news("Ja’Marr Chase questionable", "", "1 day")
	news("Malik Nabers visits the Washington Commanders", "", "1 day")
	news("Week 16 injury report", "Out: Malik\u00a0Washington (knee).", "1 hour")
	news("Brevyn Spann\u2011Ford's catch", "", "1 day")
	news("Michael Carter on injured reserve", "", "1 day")
	news("Marvin Harrison is back", "", "1 day")
	news("Bills win", "The Buffalo Bills won.", "1 day")
	news("Old: Ja'Marr Chase", "", "40 days")
	// These two don't count, and an article without a date has the date of its download.
	news("Marvin Harrison, first version", "", "1 hour")
	dbtest.Exec(t, pool, "UPDATE news_item SET quality_score = -1 WHERE title = 'Marvin Harrison, first version'")
	news("Marvin Harrison player page", "", "1 hour")
	dbtest.Exec(t, pool, "UPDATE news_item SET is_news = false WHERE title = 'Marvin Harrison player page'")
	dbtest.Exec(t, pool, "UPDATE news_item SET published_at = NULL, fetched_at = now() - interval '1 day' WHERE title = 'Bills win'")

	s := New(pool, nil, nil)
	get := func(days, limit int, ids ...string) []map[string]any {
		t.Helper()
		entries, err := s.GetPlayerNews(t.Context(), ids, days, limit, false)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	titles := func(entry map[string]any) []string {
		items, _ := entry["items"].([]map[string]any)
		return values(items, colTitle)
	}

	ids := []string{"1", "2", "3", "4", "5", "7", "8", "9", "BUF"}
	want := [][]string{
		{"A. J. Brown returns", "AJ Brown sits"}, // the newest first
		{"Ja’Marr Chase questionable"},
		{"Week 16 injury report"},
		{"Brevyn Spann\u2011Ford's catch"},
		{"Michael Carter on injured reserve"},
		{"Amon-Ra St. Brown has a day"},
		{"Marvin Harrison is back"},
		{},
		{"Bills win"},
	}
	entries := get(0, 0, ids...)
	for i, entry := range entries {
		if got := titles(entry); entry[colPlayerID] != ids[i] || !slices.Equal(got, want[i]) {
			t.Errorf("player %s: got %q for %v, want %q", ids[i], got, entry[colPlayerID], want[i])
		}
		if shared := entry["shared_name"] == true; shared != (ids[i] == "5") {
			t.Errorf("player %s: shared_name = %v", ids[i], shared)
		}
	}
	const excerpt = "Out: Malik\u00a0Washington (knee).\nWeek 16 injury report"
	if items, _ := entries[2]["items"].([]map[string]any); len(items) != 1 || items[0]["excerpt"] != excerpt {
		t.Errorf("items = %v, want the excerpt %q", items, excerpt)
	}
	if got := titles(get(0, 1, "1")[0]); !slices.Equal(got, []string{"A. J. Brown returns"}) {
		t.Errorf("limit 1: got %q, want only the newest", got)
	}
	if got := titles(get(60, 0, "2")[0]); len(got) != 2 {
		t.Errorf("60 days: got %q, want the old item too", got)
	}
}

// Searching the text of an article is the slow part, and it happens for each
// player. So the query must not read the texts outside the period.
func TestIntegration_GetPlayerNewsReadsOnlyThePeriod(t *testing.T) {
	pool := dbtest.Migrated(t)
	// Hashes hardly compress, so this text fills hundreds of pages.
	dbtest.Exec(t, pool, `INSERT INTO news_item (source_id, title, content_text, published_at)
		SELECT (SELECT id FROM source LIMIT 1), 'Old', string_agg(md5(i::text), ' '), now() - interval '40 days'
		FROM generate_series(1, 50000) AS i`)

	type explained struct {
		Plan struct {
			//nolint:tagliatelle // Postgres chose these names.
			Hit int `json:"Shared Hit Blocks"`
			//nolint:tagliatelle // Postgres chose these names.
			Read int `json:"Shared Read Blocks"`
		}
	}
	pages := func(days int) int {
		t.Helper()
		plans := dbtest.Rows[[]explained](t, pool, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+playerNewsSQL,
			[]string{namePattern("Josh Allen")}, days, defaultPlayerNews)
		return plans[0][0].Plan.Hit + plans[0][0].Plan.Read
	}
	if month, year := pages(30), pages(365); month*10 > year {
		t.Errorf("a search over 30 days read %d pages, over 365 days %d, want the old text left out", month, year)
	}
}
