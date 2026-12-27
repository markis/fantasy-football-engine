package pipeline

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// finishSteps stores for every article what the steps after the import add.
func finishSteps(t *testing.T, pool *db.Pool) {
	t.Helper()
	dbtest.Exec(t, pool, "INSERT INTO story_cluster (representative_title) VALUES ('story')")
	dbtest.Exec(t, pool, `
		UPDATE news_item SET content_text = 'the long page', content_hash = 'page', chunked_content_hash = 'page',
			body_fetch_status = 'fetched', body_fetch_attempts = 3, is_relevant = true, quality_score = 0.7,
			facts_extracted_at = now(), news_story = 'old summary', news_story_generated_at = now(),
			cluster_id = (SELECT id FROM story_cluster LIMIT 1)`)
	dbtest.Exec(t, pool, "INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text) SELECT id, 0, 'the long page' FROM news_item")
	dbtest.Exec(t, pool, `
		INSERT INTO fact (news_item_id, fact_text, occurred_at) SELECT id, 'fact of ' || title, published_at FROM news_item`)
}

// shownArticles describes the articles that are not hidden and what the later
// steps have stored for them.
const shownArticles = `
	SELECT concat_ws(' | ', title, content_text, body_fetch_status || ' ' || body_fetch_attempts,
		CASE WHEN is_relevant THEN 'relevant' ELSE 'not relevant' END, COALESCE('rated ' || quality_score, 'not rated'),
		CASE WHEN facts_extracted_at IS NULL THEN 'facts to do' ELSE 'facts done' END,
		COALESCE(news_story, 'summary to do'), CASE WHEN cluster_id IS NULL THEN 'no story' ELSE 'in a story' END,
		(SELECT count(*) FROM news_chunk WHERE news_item_id = ni.id) || ' chunks')
	FROM news_item ni WHERE is_news ORDER BY published_at`

// fullTextItem is an entry of a feed that holds the whole article.
func fullTextItem(text string, published time.Time) string {
	return strings.Replace(rssItem("a", "Rankings", "Our rankings.", published), "</item>",
		`<content:encoded xmlns:content="http://purl.org/rss/1.0/modules/content/">`+text+`</content:encoded></item>`, 1)
}

func TestIntegration_ChangedEntryStartsOver(t *testing.T) {
	published := time.Now().Add(-10 * time.Hour).Truncate(time.Second)
	const finished = "Rankings | the long page | fetched 3 | relevant | rated 0.7 | facts done | old summary | in a story | 1 chunks"
	const startsOver = " | pending 0 | relevant | not rated | facts to do | summary to do | no story | 0 chunks"
	for name, tc := range map[string]struct {
		entry string
		want  string
		facts []string
	}{
		"unchanged":    {rssItem("a", "Rankings", "Week 1.", published), finished, []string{"fact of Rankings"}},
		"new headline": {rssItem("a", "Rankings for Week 2", "Week 1.", published), "Rankings for Week 2 | Week 1." + startsOver, nil},
		"new text":     {rssItem("a", "Rankings", "Week 2.", published), "Rankings | Week 2." + startsOver, nil},
		"new date":     {rssItem("a", "Rankings", "Week 1.", published.Add(time.Hour)), "Rankings | Week 1." + startsOver, nil},
		// Caches may still hold the version before.
		"older version": {rssItem("a", "First rankings", "Week 0.", published.Add(-time.Hour)), finished, []string{"fact of Rankings"}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.Migrated(t)
			fetchNotes(t, pool, rssItem("a", "Rankings", "Week 1.", published))
			finishSteps(t, pool)
			for range 2 { // the next fetch finds the new version unchanged
				fetchNotes(t, pool, tc.entry)
				checkRows(t, pool, shownArticles, tc.want)
			}
			checkRows(t, pool, "SELECT fact_text FROM fact", tc.facts...)
			checkRows(t, pool, "SELECT 'chunk of a hidden article' FROM news_chunk JOIN news_item ni ON ni.id = news_item_id WHERE NOT is_news")
		})
	}
}

func TestIntegration_RewrittenTextStartsOver(t *testing.T) {
	pool := dbtest.Migrated(t)
	published := time.Now().Add(-10 * time.Hour)
	ranking := func(week int) string {
		var text strings.Builder
		for rank := range 200 {
			fmt.Fprintf(&text, "Week %d, rank %d: player %d. ", week, rank, rank*week)
		}
		return text.String()
	}
	fetchNotes(t, pool, fullTextItem(ranking(3), published))
	finishSteps(t, pool)
	fetchNotes(t, pool, fullTextItem(ranking(3)+"Updated.", published)) // still nearly the same text
	checkRows(t, pool, "SELECT news_story FROM news_item", "old summary")
	fetchNotes(t, pool, fullTextItem(ranking(4), published))
	checkRows(t, pool, "SELECT left(content_text, 6) || COALESCE(news_story, ', to do') FROM news_item WHERE is_news", "Week 4, to do")
}

// Weekly articles keep their id. What they said weeks ago is still true of that
// week, so facts are only dropped when the new version repeats them.
func TestIntegration_NewVersionKeepsOldFacts(t *testing.T) {
	pool := dbtest.Migrated(t)
	fetchNotes(t, pool, rssItem("weekly", "Report for Week 1", "One.", time.Now().Add(-7*24*time.Hour)))
	fetchNotes(t, pool, rssItem("odds", "Odds", "One.", time.Now().Add(-7*time.Hour)))
	finishSteps(t, pool)
	fetchNotes(t, pool, rssItem("weekly", "Report for Week 2", "Two.", time.Now()), rssItem("odds", "New odds", "Two.", time.Now()))
	checkRows(t, pool, "SELECT fact_text FROM fact", "fact of Report for Week 1")
	checkRows(t, pool, "SELECT title FROM news_item WHERE is_news ORDER BY title", "New odds", "Report for Week 2")
}

func TestIntegration_HiddenVersionIsNotChunked(t *testing.T) {
	pool := dbtest.Migrated(t)
	fetchNotes(t, pool, rssItem("a", "First version", "One.", time.Now().Add(-time.Hour)))
	fetchNotes(t, pool, rssItem("a", "Second version", "Two.", time.Now()))
	if _, err := NewChunker(pool).ChunkBatch(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	checkRows(t, pool, "SELECT chunk_text FROM news_chunk", "Second version Two.")
}

// A new version must not be shown before it is rated if the old one was not.
func TestIntegration_NewVersionKeepsRelevance(t *testing.T) {
	pool := dbtest.Migrated(t)
	fetchNotes(t, pool, rssItem("a", "Stadium news", "One.", time.Now().Add(-time.Hour)))
	finishSteps(t, pool)
	dbtest.Exec(t, pool, "UPDATE news_item SET is_relevant = false")
	fetchNotes(t, pool, rssItem("a", "More stadium news", "One.", time.Now()))
	checkRows(t, pool, "SELECT title || ' ' || is_relevant FROM news_item WHERE is_news", "More stadium news false")
}

// Hidden trackers change all the time; that must not store one version after another.
func TestIntegration_EvergreenEntryStaysOneItem(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, "INSERT INTO source (name, url) VALUES ('Notes', $1)", rssFeedURL)
	for _, title := range []string{"Tracker on Monday", "Tracker on Tuesday"} {
		var req *http.Request
		body := rssFeed(rssItem("tracker-1", title, "Injuries.", time.Now()))
		fetcher := &RSSFetcher{pool: pool, evergreen: []string{"/tracker-"}, client: feedClient(http.StatusOK, http.Header{}, body, &req)}
		if _, err := fetcher.Fetch(t.Context(), rssFeedURL, 45); err != nil {
			t.Fatal(err)
		}
	}
	checkRows(t, pool, "SELECT external_id FROM news_item WHERE NOT is_news AND NOT is_relevant", "tracker-1")
	checkRows(t, pool, "SELECT external_id FROM news_item", "tracker-1")
}

// FantasyPros adds its advice to a note after publishing it.
func TestIntegration_ExtendedNoteStartsOver(t *testing.T) {
	pool := dbtest.Migrated(t)
	fetch := func(impact string) {
		t.Helper()
		var req *http.Request
		serveFPNews(t, `{"news":[{"id":"7","title":"Allen sat out","desc":"Allen sat out."`+impact+`,"created":"2026-10-04 17:00:00"}]}`, &req)
		if _, err := NewFPNewsFetcher(pool, fpNewsTestConfig(t, "k")).Fetch(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	fetch("")
	finishSteps(t, pool)
	dbtest.Exec(t, pool, "UPDATE news_item SET content_text = 'Allen sat out.', content_hash = $1", contentHash("Allen sat out."))
	fetch("")
	checkRows(t, pool, "SELECT content_text || ' | ' || news_story FROM news_item", "Allen sat out. | old summary")
	for range 2 {
		fetch(`,"impact":"Start Cook."`)
		checkRows(t, pool, shownArticles, "Allen sat out | Allen sat out.\n\nStart Cook. | fetched 0 | relevant | not rated"+
			" | facts to do | summary to do | no story | 0 chunks")
	}
}
