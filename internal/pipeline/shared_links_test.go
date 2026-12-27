package pipeline

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// playerNote renders a feed entry the way Rotowire does: every note about a
// player links to the player's page. A zero time leaves out the date.
func playerNote(guid, player, headline, text string, published time.Time) string {
	date := ""
	if !published.IsZero() {
		date = "<pubDate>" + published.UTC().Format(time.RFC1123Z) + "</pubDate>"
	}
	return fmt.Sprintf(`<item><guid>%s</guid><link>https://notes.test/player/%s</link><title>%s: %s</title>
		<description>%s</description>%s</item>`, guid, strings.ToLower(player), player, headline, text, date)
}

func fetchNotes(t *testing.T, pool *db.Pool, items ...string) {
	t.Helper()
	dbtest.Exec(t, pool, "INSERT INTO source (name, url) VALUES ('Notes', $1) ON CONFLICT (name) DO NOTHING", rssFeedURL)
	var req *http.Request
	fetcher := &RSSFetcher{pool: pool, client: feedClient(http.StatusOK, http.Header{}, rssFeed(items...), &req)}
	if _, err := fetcher.Fetch(t.Context(), rssFeedURL, 45); err != nil {
		t.Fatal(err)
	}
}

func checkRows(t *testing.T, pool *db.Pool, sql string, want ...string) {
	t.Helper()
	if got := dbtest.Rows[string](t, pool, sql); !slices.Equal(got, want) {
		t.Errorf("%s\n got %q\nwant %q", sql, got, want)
	}
}

func TestIntegration_FeedKeepsNotesThatShareALink(t *testing.T) {
	pool := dbtest.Migrated(t)
	now := time.Now().Truncate(time.Second)
	notes := []string{ // newest first, like the feed
		playerNote("n4", "Smith", "Limited in practice", "Smith (elbow) was limited at practice Wednesday.", now),
		playerNote("n3", "Smith", "Back in the game", "Smith (left elbow) returned to Saturday's game.", now.Add(-94*time.Hour)),
		playerNote("n2", "Smith", "Heads to locker room", "Smith seemed to injure his left arm.", now.Add(-95*time.Hour)),
		playerNote("n1", "Smith", "Limited in practice", "Smith did individual drills only.", now.Add(-8*24*time.Hour)),
	}
	for range 2 { // the second fetch finds all of them again
		fetchNotes(t, pool, notes...)
		checkRows(t, pool, "SELECT external_id || ' ' || title FROM news_item ORDER BY published_at",
			"n1 Smith: Limited in practice", "n2 Smith: Heads to locker room", "n3 Smith: Back in the game", "n4 Smith: Limited in practice")
	}
}

// A feed that changes its ids must not store its articles again, and later
// updates have to find them by the new id.
func TestIntegration_FeedFindsArticleByNewID(t *testing.T) {
	for name, published := range map[string]time.Time{"with a date": time.Now().Add(-time.Hour), "without a date": {}} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.Migrated(t)
			fetchNotes(t, pool, playerNote("old-1", "Smith", "Signs", "Smith signed today.", published))
			fetchNotes(t, pool, playerNote("new-1", "Smith", "Signs", "Smith signed today.", published))
			checkRows(t, pool, "SELECT external_id || ' ' || title FROM news_item", "new-1 Smith: Signs")
			fetchNotes(t, pool, playerNote("new-1", "Smith", "Signs for two years", "Smith signed today.", published))
			checkRows(t, pool, "SELECT external_id || ' ' || title FROM news_item WHERE is_news", "new-1 Smith: Signs for two years")
		})
	}
}

// Notes in stock phrases differ in little more than the name. Only the headline
// tells another player's note from one that the feed repeats.
func TestIntegration_DedupHidesOnlyRepeatedNotes(t *testing.T) {
	pool := dbtest.Migrated(t)
	const text = " (ankle) practiced in full Friday and does not have an injury designation for Sunday's game, his coach said."
	now := time.Now()
	fetchNotes(t, pool, playerNote("a1", "Adams", "Full practice Friday", "Adams"+text, now.Add(-2*time.Hour)))
	fetchNotes(t, pool, playerNote("b1", "Baker", "Ready for Sunday", "Baker"+text, now.Add(-time.Hour)))
	fetchNotes(t, pool, playerNote("a2", "Adams", "Full practice Friday", "Adams"+text, now))
	dbtest.Exec(t, pool, "UPDATE news_item SET is_relevant = true") // like new versions of relevant articles
	if _, err := NewDedupChecker(pool).CheckBatch(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	checkRows(t, pool, "SELECT external_id FROM news_item WHERE quality_score < 0", "a2")
	checkRows(t, pool, "SELECT external_id FROM news_item WHERE NOT is_relevant", "a2") // or it would get facts and a summary
}
