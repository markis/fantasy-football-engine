package query

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
	"ff-engine/internal/embed"
)

// newSearchService returns a service whose every search text has the embedding
// (1, 0, 0, …).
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
	return New(pool, embed.New(srv.URL, "test"), nil)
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

	days := 7
	check := func(name string, limit int, days *int, relevantOnly bool, want ...string) {
		t.Helper()
		rows, err := s.SearchNews(t.Context(), "q", limit, days, relevantOnly)
		if err != nil {
			t.Fatal(err)
		}
		if got := values(rows, colTitle); !slices.Equal(got, want) {
			t.Errorf("%s: found %q, want %q", name, got, want)
		}
	}
	check("all", 10, nil, false, "closest", "second", "old", "irrelevant")
	check("relevant", 10, nil, true, "closest", "second", "old")
	check("recent and relevant", 10, &days, true, "closest", "second")
	check("limit", 1, nil, false, "closest")

	// Hidden chunks now fill everything that the index scan returns, so only
	// the exact search still reaches the visible articles.
	hidden := slices.Repeat([]string{dbtest.Vector("1")}, 2*searchNewsMinOverfetchRows)
	storeNews(t, pool, "long duplicate", "1 hour", true, -0.3, hidden...)
	check("behind hidden chunks", 2, nil, true, "closest", "second")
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
		10: {"first", "second", "third"}, // more than there are, so the exact search runs too
	} {
		rows, err := s.SearchFacts(t.Context(), "q", limit)
		if err != nil {
			t.Fatal(err)
		}
		if got := values(rows, "fact_text"); !slices.Equal(got, want) {
			t.Errorf("limit %d: found %q, want %q (rows %v)", limit, got, want, rows)
		}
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
		newsSQL, newsArgs := buildSearchNewsQuery(v, 10, nil, false, exact)
		factsSQL := searchFactsSQL
		if exact {
			factsSQL = searchFactsExactSQL
		}
		for index, got := range map[string]string{
			"news_chunk_embedding_idx": plan(newsSQL, newsArgs...),
			"idx_fact_embedding_hnsw":  plan(factsSQL, v, 10),
		} {
			if ordered := strings.Contains(got, index) && strings.Contains(got, "Order By: (embedding <=>"); ordered == exact {
				t.Errorf("exact = %v, but the plan orders by %s = %v:\n%s", exact, index, ordered, got)
			}
		}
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
