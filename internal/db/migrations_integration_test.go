package db_test

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

const appliedSQL = "SELECT version || ' ' || applied_at FROM schema_migrations ORDER BY version"

// released002 puts back what 002_pipeline created in every release up to
// v1.2.0, before it was rewritten. 009 has to repair that.
const released002 = `
	DROP FUNCTION hamming_distance(bigint, bigint);
	CREATE FUNCTION hamming_distance(a bigint, b bigint) RETURNS integer AS $$
	DECLARE
		x bigint;
		c integer;
	BEGIN
		x := a # b;
		c := 0;
		WHILE x > 0 LOOP
			c := c + 1;
			x := x & (x - 1);
		END LOOP;
		RETURN c;
	END;
	$$ LANGUAGE plpgsql IMMUTABLE;
	CREATE TABLE fp_note_check (
		slug            text PRIMARY KEY,
		player_name     text,
		ecr             integer,
		last_checked_at timestamptz NOT NULL DEFAULT now(),
		has_note        boolean NOT NULL DEFAULT false
	);
	CREATE INDEX idx_fp_note_check_due ON fp_note_check (last_checked_at)`

// schemaOf describes the tables, indexes, constraints and functions of a
// database, one per line.
func schemaOf(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	return dbtest.Rows[string](t, pool, `
		SELECT line FROM (
			SELECT concat_ws(' ', 'column', table_name, column_name, udt_name, is_nullable, column_default) AS line
			FROM information_schema.columns WHERE table_schema = 'public'
			UNION ALL
			SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
			UNION ALL
			SELECT concat_ws(' ', 'constraint', conrelid::regclass, conname, pg_get_constraintdef(oid))
			FROM pg_constraint WHERE connamespace = 'public'::regnamespace
			UNION ALL
			SELECT 'function ' || pg_get_functiondef(oid) FROM pg_proc
			WHERE proname IN ('uuid_v7', 'hamming_distance')
		) AS objects ORDER BY line COLLATE "C"
	`)
}

func TestIntegration_MigrationsOnEmptyDatabase(t *testing.T) {
	pool := dbtest.Migrated(t)

	first := dbtest.Rows[string](t, pool, appliedSQL)
	if want := db.MigrationVersions(t); len(first) != len(want) {
		t.Fatalf("applied %q, want %q", first, want)
	}
	schema := schemaOf(t, pool)

	// The daemon runs them again on every start.
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if second := dbtest.Rows[string](t, pool, appliedSQL); !slices.Equal(second, first) {
		t.Errorf("the second run changed schema_migrations from %q to %q", first, second)
	}
	if !slices.Equal(schemaOf(t, pool), schema) {
		t.Error("the second run changed the schema")
	}

	// This pool connected before the vector extension existed. Unless it learned
	// the type since then, the embedding comes back as a string.
	want := pgvector.NewVector(make([]float32, 768))
	got, ok := dbtest.Rows[any](t, pool, "SELECT $1::vector", want)[0].(pgvector.Vector)
	if !ok || !slices.Equal(got.Slice(), want.Slice()) {
		t.Error("the pool that ran the migrations does not return an embedding as a vector")
	}
}

func TestIntegration_ConcurrentMigrations(t *testing.T) {
	pool := dbtest.Empty(t)
	other := dbtest.Connect(t, pool.Config().ConnString())

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, p := range []*db.Pool{pool, other} {
		wg.Go(func() { errs[i] = p.RunMigrations(t.Context()) })
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("run %d: %v", i, err)
		}
	}
	if got, want := len(dbtest.Rows[string](t, pool, appliedSQL)), len(db.MigrationVersions(t)); got != want {
		t.Errorf("%d migrations recorded, want %d", got, want)
	}
}

// A database that stopped at any older migration ends up with the schema of a
// new one and keeps its data, also when it predates schema_migrations.
func TestIntegration_UpgradeFromOlderMigration(t *testing.T) {
	want := schemaOf(t, dbtest.Migrated(t))
	versions := db.MigrationVersions(t)

	upgrade := func(t *testing.T, done int, tracked bool) {
		t.Helper()
		pool := dbtest.Empty(t)
		pool.RunFirstMigrations(t, done)
		if done >= 2 && done <= 8 { // 002 has run, 009 has not
			dbtest.Exec(t, pool, released002)
		}
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, title, published_at)
			SELECT id, 'kept', '2025-09-07 17:00Z' FROM source LIMIT 1`)
		dbtest.Exec(t, pool, `
			INSERT INTO fact (news_item_id, fact_text, occurred_at)
			SELECT id, 'kept too', published_at FROM news_item`)
		if !tracked {
			dbtest.Exec(t, pool, "DROP TABLE schema_migrations")
		}

		if err := pool.RunMigrations(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := dbtest.Rows[string](t, pool, "SELECT version FROM schema_migrations ORDER BY version"); !slices.Equal(got, versions) {
			t.Errorf("recorded migrations = %q, want %q", got, versions)
		}
		kept := dbtest.Rows[string](t, pool, "SELECT title || ', ' || fact_text FROM news_item JOIN fact ON news_item_id = news_item.id")
		if !slices.Equal(kept, []string{"kept, kept too"}) {
			t.Errorf("stored item and fact after the upgrade = %q", kept)
		}
		got := schemaOf(t, pool)
		for _, line := range got {
			if !slices.Contains(want, line) {
				t.Errorf("only in the upgraded database: %s", line)
			}
		}
		for _, line := range want {
			if !slices.Contains(got, line) {
				t.Errorf("missing in the upgraded database: %s", line)
			}
		}
	}

	for done := 1; done < len(versions); done++ {
		t.Run("tracked, "+versions[done-1], func(t *testing.T) { upgrade(t, done, true) })
	}
	// Every release of the daemon tracks its migrations. Only a database from
	// before the daemon is untracked, and that has none later than 008.
	for done := 1; done <= 8; done++ {
		t.Run("untracked, "+versions[done-1], func(t *testing.T) { upgrade(t, done, false) })
	}
}

// Facts could once be stored without a date.
func TestIntegration_UpgradeDatesOldFacts(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, 1)
	dbtest.Exec(t, pool, "ALTER TABLE fact ALTER COLUMN occurred_at DROP NOT NULL")
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, title, published_at, created_at)
		SELECT id, item.title, item.published_at::timestamptz, '2025-01-02Z'
		FROM (SELECT id FROM source LIMIT 1) AS source,
		     (VALUES ('dated', '2025-01-01Z'), ('undated', NULL)) AS item (title, published_at)`)
	dbtest.Exec(t, pool, "INSERT INTO fact (news_item_id, fact_text) SELECT id, title FROM news_item")

	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := dbtest.Rows[time.Time](t, pool, "SELECT occurred_at FROM fact ORDER BY fact_text")
	want := []time.Time{time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("fact dates = %v, want the publication date, or else the creation date: %v", got, want)
	}
	// Items that already have facts are not sent to the LLM again.
	if n := dbtest.Rows[int](t, pool, "SELECT count(*) FROM news_item WHERE facts_extracted_at IS NULL"); n[0] != 0 {
		t.Errorf("%d items with facts are queued for extraction again", n[0])
	}
}

func TestIntegration_FailedMigrationLeavesNothing(t *testing.T) {
	pool := dbtest.Migrated(t)
	// Its own SQL succeeds, recording it does not.
	err := pool.RunMigrationSQL(t.Context(), "900_broken",
		"CREATE TABLE half_done (id int); ALTER TABLE schema_migrations ADD CHECK (version <> '900_broken')")
	if err == nil {
		t.Fatal("a failing migration reported success")
	}
	if n := dbtest.Rows[int](t, pool, "SELECT count(*) FROM pg_class WHERE relname = 'half_done'"); n[0] != 0 {
		t.Error("the table of the failed migration still exists")
	}
	if err := pool.RunMigrationSQL(t.Context(), "900_broken", "CREATE TABLE half_done (id int)"); err != nil {
		t.Errorf("run the corrected migration: %v", err)
	}
	dbtest.Exec(t, pool, "TABLE half_done") // the corrected migration was not skipped
}

func TestIntegration_HammingDistance(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, tt := range []struct {
		name string
		a, b int64
		want int
	}{
		{"equal", -5, -5, 0},
		{"low bits", 0b1011, 0b0001, 2},
		{"sign bit", math.MinInt64, 0, 1},
		{"all bits", -1, 0, 64},
	} {
		var got int
		if err := pool.QueryRow(t.Context(), "SELECT hamming_distance($1::bigint, $2::bigint)", tt.a, tt.b).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("%s: hamming_distance(%d, %d) = %d, want %d", tt.name, tt.a, tt.b, got, tt.want)
		}
	}
}

// A feed that updated an article once changed only its headline, link and date.
// Text, rating and summary of the first version stayed.
func TestIntegration_UpgradeRedoesOutdatedArticles(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, slices.Index(db.MigrationVersions(t), "016_outdated_articles"))
	for _, row := range []struct {
		id, published, processed string
		shown                    bool
	}{
		{"updated yesterday", "1 day", "100 days", true},
		{"updated last month", "30 days", "100 days", true},
		{"up to date", "25 hours", "24.9 hours", true},
		{"tracker", "1 day", "100 days", false},
	} {
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, external_id, url, title, summary_short, content_text, content_hash, chunked_content_hash,
				published_at, created_at, body_fetch_status, body_fetched_at, is_news, is_relevant, quality_score,
				facts_extracted_at, news_story, news_story_generated_at)
			SELECT id, $1, 'https://example.com', $1, '<p>New text.</p>', 'Old text.', 'h', 'h', now() - $2::interval, now() - $3::interval,
				'fetched', now() - $3::interval, $4, $4, 0.7, now(), 'Old summary.', now() - $3::interval
			FROM source LIMIT 1`, row.id, row.published, row.processed, row.shown)
	}
	dbtest.Exec(t, pool, "INSERT INTO news_chunk (news_item_id, chunk_index, chunk_text) SELECT id, 0, 'Old text.' FROM news_item")
	dbtest.Exec(t, pool, "INSERT INTO fact (news_item_id, fact_text, occurred_at) SELECT id, title, created_at FROM news_item")

	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' | ', external_id, trim(content_text), body_fetch_status, COALESCE(news_story, news_story_model, 'summary to do'),
			CASE WHEN facts_extracted_at IS NULL THEN 'facts to do' ELSE 'facts done' END, COALESCE('rated ' || quality_score, 'not rated'),
			(SELECT count(*) FROM news_chunk WHERE news_item_id = ni.id) || ' chunks', extract(day FROM now() - created_at) || ' days')
		FROM news_item ni WHERE is_relevant ORDER BY published_at`)
	want := []string{
		"updated last month | New text. | skipped | skipped:outdated | facts done | rated 0.7 | 0 chunks | 30 days",
		"up to date | Old text. | fetched | Old summary. | facts done | rated 0.7 | 1 chunks | 1 days",
		"updated yesterday | New text. | pending | summary to do | facts to do | not rated | 0 chunks | 1 days",
	}
	if !slices.Equal(got, want) {
		t.Errorf("shown articles\n got %q\nwant %q", got, want)
	}
	hidden := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' | ', fact_text, news_story, chunk_text) FROM news_item ni
		JOIN fact ON fact.news_item_id = ni.id LEFT JOIN news_chunk nc ON nc.news_item_id = ni.id
		WHERE NOT is_news ORDER BY fact_text`)
	if want := []string{"tracker | Old summary. | Old text.", "updated last month", "updated yesterday"}; !slices.Equal(hidden, want) {
		t.Errorf("facts, summaries and chunks of hidden articles = %q, want %q", hidden, want)
	}
}

func TestIntegration_UpgradeRebuildsStories(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, slices.Index(db.MigrationVersions(t), "017_story_rules"))
	dbtest.Exec(t, pool, "INSERT INTO story_cluster (cluster_key) VALUES ('since August')")
	dbtest.Exec(t, pool, `INSERT INTO news_item (source_id, title, cluster_id)
		SELECT source.id, 'Article', story_cluster.id FROM source, story_cluster LIMIT 1`)
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := dbtest.Rows[string](t, pool, `
		SELECT title || ', in a story: ' || (cluster_id IS NOT NULL) || ', stories: ' || (SELECT count(*) FROM story_cluster) FROM news_item`)
	if want := []string{"Article, in a story: false, stories: 0"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestIntegration_UpgradeRedoesSummariesWithoutContent(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, slices.Index(db.MigrationVersions(t), "018_empty_summaries"))
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, title, news_story, news_story_generated_at, news_story_model)
		SELECT source.id, a.title, a.text, now(), 'm' FROM (SELECT id FROM source LIMIT 1) AS source, (VALUES
			('tracker', 'No blurb can be written from the inputs provided.'),
			('ratings', 'The article body and Atomic Facts are both empty.'),
			('news', 'Josh Allen was limited in practice.'),
			('skipped', NULL)
		) AS a (title, text)`)
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	queued := dbtest.Rows[string](t, pool, `
		SELECT title FROM news_item
		WHERE news_story IS NULL AND news_story_generated_at IS NULL AND news_story_model IS NULL ORDER BY title`)
	if want := []string{"ratings", "tracker"}; !slices.Equal(queued, want) {
		t.Errorf("%q get a new summary, want %q", queued, want)
	}
	if kept := dbtest.Rows[int](t, pool, "SELECT count(*)::int FROM news_item WHERE news_story_generated_at IS NOT NULL"); kept[0] != 2 {
		t.Errorf("%d articles are unchanged, want 2", kept[0])
	}
}

// Rotowire's feed has links such as https://www.rotowire.com//football/player/…,
// which an article with a new id is looked up by.
func TestIntegration_UpgradeCleansLinks(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, slices.Index(db.MigrationVersions(t), "019_single_slashes"))
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, title, url, canonical_url, canonical_url_hash)
		SELECT source.id, a.title, a.url, a.canonical, 'old' FROM (SELECT id FROM source LIMIT 1) AS source, (VALUES
			('note 1', 'https://A.test//player/b/', 'https://a.test//player/b'),
			('note 2', 'https://A.test//player/b/', 'https://a.test//player/b'),
			('clean', 'https://a.test/c?next=//d', 'https://a.test/c?next=//d'),
			('query', 'https://a.test/x//y?next=//d#e//f', 'https://a.test/x//y?next=//d'),
			('inner address', 'https://a.test/2026/https://b.test/', 'https://a.test/2026/https://b.test'),
			('no link', NULL, NULL)
		) AS a (title, url, canonical)`)
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	hash := func(link string) string {
		sum := sha256.Sum256([]byte(link))
		return hex.EncodeToString(sum[:])
	}
	got := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' | ', title, url, canonical_url, canonical_url_hash) FROM news_item ORDER BY title`)
	want := []string{
		"clean | https://a.test/c?next=//d | https://a.test/c?next=//d | old",
		"inner address | https://a.test/2026/https://b.test/ | https://a.test/2026/https://b.test | old",
		"no link | old",
		"note 1 | https://A.test/player/b/ | https://a.test/player/b | " + hash("https://a.test/player/b"),
		"note 2 | https://A.test/player/b/ | https://a.test/player/b | " + hash("https://a.test/player/b"),
		"query | https://a.test/x/y?next=//d#e//f | https://a.test/x/y?next=//d | " + hash("https://a.test/x/y?next=//d"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("links\n got %q\nwant %q", got, want)
	}
}

func TestIntegration_UpgradeForgetsTradeValuesOfZero(t *testing.T) {
	pool := dbtest.Empty(t)
	pool.RunFirstMigrations(t, slices.Index(db.MigrationVersions(t), "020_unknown_trade_values"))
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id) VALUES ('1'), ('2'), ('3'), ('4') RETURNING id, sleeper_player_id
		)
		INSERT INTO player_ranking (player_id, trade_value, sf_trade_value)
		SELECT p.id, r.one_qb, r.superflex FROM p JOIN (VALUES
			('1', 7000, 9000), ('2', 0, 0), ('3', 0, 1439), ('4', 5, NULL)
		) AS r (player, one_qb, superflex) ON r.player = p.sleeper_player_id`)
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' ', sleeper_player_id, COALESCE(trade_value::text, '-'), COALESCE(sf_trade_value::text, '-'))
		FROM player_ranking JOIN player ON player.id = player_id ORDER BY 1`)
	if want := []string{"1 7000 9000", "2 - -", "3 - 1439", "4 5 -"}; !slices.Equal(got, want) {
		t.Errorf("the values are %q, want %q", got, want)
	}
}
