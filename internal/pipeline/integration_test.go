package pipeline

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// article is a news item to store. Its chunks are embeddings in text form.
type article struct {
	title   string
	source  string
	age     string
	simhash *int64
	quality *float64
	chunks  []string
}

func storeArticle(t *testing.T, pool *db.Pool, a *article) uuid.UUID {
	t.Helper()
	dbtest.Exec(t, pool, `
		INSERT INTO source (name, url) VALUES ($1, 'https://example.com/' || $1) ON CONFLICT (name) DO NOTHING`, a.source)
	id := dbtest.Rows[uuid.UUID](t, pool, `
		INSERT INTO news_item (source_id, title, created_at, simhash, quality_score)
		SELECT id, $2, now() - $3::interval, $4, $5 FROM source WHERE name = $1
		RETURNING id`, a.source, a.title, a.age, a.simhash, a.quality)[0]
	for i, vec := range a.chunks {
		dbtest.Exec(t, pool, `
			INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text, embedding)
			VALUES ($1, $2, 'text', $3::vector)`, id, i, vec)
	}
	return id
}

// qualityByTitle returns "title: score" for every item, where a negative score
// hides a duplicate and none means that the item is still to be enriched.
func qualityByTitle(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	return dbtest.Rows[string](t, pool, `
		SELECT title || ': ' || COALESCE(quality_score::text, 'none') FROM news_item ORDER BY title`)
}

func checkDedup(t *testing.T, pool *db.Pool, want ...string) {
	t.Helper()
	if _, err := NewDedupChecker(pool).CheckBatch(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	if got := qualityByTitle(t, pool); !slices.Equal(got, want) {
		t.Errorf("quality scores = %q, want %q", got, want)
	}
}

// Embeddings of unrelated topics. nearInjury is about the same news as injury.
var (
	injury     = dbtest.Vector("1")
	nearInjury = dbtest.Vector("1", "0.1")
	trade      = dbtest.Vector("0", "0", "1")
	waivers    = dbtest.Vector("0", "0", "0", "1")
	rookies    = dbtest.Vector("0", "0", "0", "0", "1")
)

func TestIntegration_DedupHidesRepostButNotRoundup(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, a := range []article{
		{title: "note", source: "A", age: "3 hours", chunks: []string{injury}},
		{title: "repost", source: "B", age: "2 hours", chunks: []string{nearInjury}},
		{title: "roundup", source: "C", age: "1 hour", chunks: []string{nearInjury, trade, waivers, rookies}},
	} {
		storeArticle(t, pool, &a)
	}
	checkDedup(t, pool, "note: none", "repost: -0.3", "roundup: none")
}

func TestIntegration_SemanticDedupLimits(t *testing.T) {
	hidden := -1.0
	for _, tt := range []struct {
		name  string
		older article
	}{
		{"same source", article{source: "B", age: "3 hours"}},
		{"outside the time window", article{source: "A", age: "3 days"}},
		{"hidden original", article{source: "A", age: "3 hours", quality: &hidden}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := dbtest.Migrated(t)
			tt.older.title, tt.older.chunks = "older", []string{injury}
			storeArticle(t, pool, &tt.older)
			storeArticle(t, pool, &article{title: "newer", source: "B", age: "1 hour", chunks: []string{injury}})
			older := "older: none"
			if tt.older.quality != nil {
				older = "older: -1"
			}
			checkDedup(t, pool, "newer: none", older)
		})
	}
}

func TestIntegration_NearDedupBySimhash(t *testing.T) {
	pool := dbtest.Migrated(t)
	// -1 has all 64 bits set, so the sign bit takes part in the comparison.
	original, threeBits, fourBits := int64(-1), int64(-1)^0b111, int64(-1)^0b1111_0000
	for _, a := range []article{
		{title: "report", source: "A", age: "5 hours", simhash: &original},
		{title: "report", source: "A", age: "3 days", simhash: &original}, // too old to compare
		{title: "report", source: "B", age: "4 hours", simhash: &original},
		{title: "report", source: "A", age: "3 hours", simhash: &threeBits},
		{title: "report", source: "A", age: "2 hours", simhash: &fourBits},
		{title: "other headline", source: "A", age: "1 hour", simhash: &original},
	} {
		storeArticle(t, pool, &a)
	}
	if _, err := NewDedupChecker(pool).CheckBatch(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	checkRows(t, pool, `
		SELECT title || ' of ' || extract(hour FROM now() - created_at) || ' hours ago: ' || quality_score
		FROM news_item WHERE quality_score IS NOT NULL`, "report of 3 hours ago: -0.5")
}

func TestIntegration_ChunkerReplacesChunksOfChangedArticle(t *testing.T) {
	pool := dbtest.Migrated(t)
	id := storeArticle(t, pool, &article{title: "News", source: "A", age: "1 hour", chunks: []string{injury, trade}})
	section := func(topic string) string { return "<p>" + strings.Repeat(topic+" ", 60) + "</p>" }
	dbtest.Exec(t, pool, "UPDATE news_item SET content_html = $2, content_hash = 'v1' WHERE id = $1",
		id, "<h2>One</h2>"+section("injury")+"<h2>Two</h2>"+section("trade")+"<h2>Three</h2>"+section("waivers"))

	chunk := func(want int) {
		t.Helper()
		result, err := NewChunker(pool).ChunkBatch(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if result.ItemsChecked != want || result.Errors != 0 {
			t.Errorf("chunked %d items with %d errors, want %d and 0", result.ItemsChecked, result.Errors, want)
		}
	}
	chunk(1)
	if n := dbtest.Rows[int](t, pool, "SELECT count(*) FROM news_chunk WHERE embedding IS NOT NULL")[0]; n != 0 {
		t.Errorf("%d chunks keep the embedding of the old text", n)
	}
	chunk(0) // nothing changed

	dbtest.Exec(t, pool, "UPDATE news_item SET content_html = $2, content_hash = 'v2' WHERE id = $1",
		id, "<h2>Only</h2>"+section("rookies"))
	chunk(1)
	headings := dbtest.Rows[string](t, pool, "SELECT heading FROM news_chunk ORDER BY chunk_index")
	if !slices.Equal(headings, []string{"Only"}) {
		t.Errorf("headings after the change = %q, want only the new section", headings)
	}
}

func TestIntegration_OneBadEmbeddingLosesOnlyItself(t *testing.T) {
	pool := dbtest.Migrated(t)
	id := storeArticle(t, pool, &article{title: "News", source: "A", age: "1 hour"})
	chunks := make([]chunkItem, 0, 3)
	for i := range 3 {
		chunks = append(chunks, chunkItem{id: dbtest.Rows[uuid.UUID](t, pool, `
			INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text) VALUES ($1, $2, 'text') RETURNING id`, id, i)[0]})
	}
	vecs := [][]float32{make([]float32, 768), make([]float32, 3), make([]float32, 768)}

	stored, err := NewEmbedder(pool, nil, 0, 0).storeEmbeddings(t.Context(), chunks, vecs)
	if err == nil {
		t.Error("the refused vector was not reported")
	}

	got := dbtest.Rows[int](t, pool, "SELECT chunk_index FROM news_chunk WHERE embedding IS NOT NULL ORDER BY chunk_index")
	if stored != 2 || !slices.Equal(got, []int{0, 2}) {
		t.Errorf("reported %d stored embeddings, in the database are those of chunks %v; want 2 and [0 2]", stored, got)
	}
}

func TestIntegration_ReleaseStuckItems(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, row := range []struct {
		title, status, fetched, created string
		attempts                        int
	}{
		{"a fetching now", "fetching", "1 minute", "1 hour", 1},
		{"b interrupted", "fetching", "11 minutes", "1 hour", 1},
		{"c interrupted, last attempt", "fetching", "11 minutes", "1 hour", maxBodyAttempts},
		{"d pending, no attempts left", "pending", "1 hour", "6 days", maxBodyAttempts},
		{"e the same, but old", "pending", "1 hour", "8 days", maxBodyAttempts},
	} {
		id := storeArticle(t, pool, &article{title: row.title, source: "A", age: row.created})
		dbtest.Exec(t, pool, `
			UPDATE news_item SET body_fetch_status = $2, body_fetched_at = now() - $3::interval, body_fetch_attempts = $4
			WHERE id = $1`, id, row.status, row.fetched, row.attempts)
	}
	NewBodyFetcher(pool).releaseStuckItems(t.Context())
	got := dbtest.Rows[string](t, pool, "SELECT body_fetch_status FROM news_item ORDER BY title")
	if want := []string{"fetching", "pending", "skipped", "skipped", "pending"}; !slices.Equal(got, want) {
		t.Errorf("statuses = %q, want %q", got, want)
	}
}

// A feed entry whose text did not grow keeps the stored body and date, but a new
// title has to lead to new chunks and another download of the page.
func TestIntegration_FeedUpdateWithNewTitle(t *testing.T) {
	pool := dbtest.Migrated(t)
	id := storeArticle(t, pool, &article{title: "Old title", source: "A", age: "1 hour"})
	rawDoc := dbtest.Rows[uuid.UUID](t, pool, `
		INSERT INTO raw_document (source_id, url, fetch_status) SELECT source_id, 'u', 200 FROM news_item RETURNING id`)[0]
	dbtest.Exec(t, pool, `
		UPDATE news_item SET content_text = 'the long body', content_hash = 'old', summary_short = 'short',
			published_at = '2026-09-13Z', body_fetch_status = 'fetched', body_fetch_attempts = 1`)

	update := func(title string) string {
		t.Helper()
		entry := normalizedItem{
			guid: "a", link: "https://example.com/a", cURL: "https://example.com/a", title: title,
			contentHTML: "short", contentText: "short", summaryShort: "short", cHash: "new", simhash: 1, bodyStatus: "pending",
		}
		if _, err := (&RSSFetcher{pool: pool}).updateExistingItem(t.Context(), id, rawDoc, &entry); err != nil {
			t.Fatal(err)
		}
		return dbtest.Rows[string](t, pool, `
			SELECT concat_ws(' | ', content_text, content_hash, body_fetch_status, published_at AT TIME ZONE 'UTC') FROM news_item`)[0]
	}
	if got, want := update("Old title"), "the long body | old | fetched | 2026-09-13 00:00:00"; got != want {
		t.Errorf("after an unchanged entry: %s, want %s", got, want)
	}
	newHash := dbtest.Rows[string](t, pool, "SELECT md5('New titlethe long body')")[0]
	if got, want := update("New title"), "the long body | "+newHash+" | pending | 2026-09-13 00:00:00"; got != want {
		t.Errorf("after a new title: %s, want %s", got, want)
	}
}
