package pipeline

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
	"ff-engine/internal/embed"
)

const (
	clusterFindMatch   = "WHERE cluster_id IS NULL"
	clusterLookupMatch = "HAVING max(lead_embedding"
	clusterStoreMatch  = "UPDATE news_item SET"

	// storyList has one row per story with the headlines of its articles.
	storyList = `
		SELECT string_agg(title, ', ' ORDER BY published_at DESC) FROM news_item
		WHERE cluster_id IS NOT NULL GROUP BY cluster_id ORDER BY max(published_at) DESC`
)

// storyArticle is an article whose description gives the direction of its vector
// in degrees. Articles up to 38 degrees apart are similar enough for one story.
type storyArticle struct {
	title, description string
	hoursOld           int
}

// directionEmbedder returns an embedder for storyArticles. It cannot embed a text
// that does not end with a number.
func directionEmbedder(t *testing.T) *Embedder {
	t.Helper()
	type entry struct {
		Embedding []float64 `json:"embedding"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		var response struct {
			Data []entry `json:"data"`
		}
		for _, text := range request.Input {
			degrees, err := strconv.ParseFloat(text[strings.LastIndexAny(text, " \n")+1:], 64)
			if err != nil {
				http.Error(w, "bad text", http.StatusBadRequest)
				return
			}
			vector := make([]float64, 768)
			vector[1], vector[0] = math.Sincos(degrees * math.Pi / 180)
			response.Data = append(response.Data, entry{vector})
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return NewEmbedder(nil, embed.New(server.URL, "test"), 0, 0)
}

func storeStoryArticles(t *testing.T, pool *db.Pool, articles ...storyArticle) {
	t.Helper()
	for _, a := range articles {
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, title, summary_short, published_at, created_at, is_relevant)
			SELECT id, $1, $2, now() - make_interval(hours => $3), now() - make_interval(hours => $3), true FROM source LIMIT 1`,
			a.title, a.description, a.hoursOld)
	}
}

func TestIntegration_StoriesHoldSimilarArticlesOfOneWeek(t *testing.T) {
	for name, tc := range map[string]struct {
		articles []storyArticle
		want     []string
	}{
		"similar articles": {
			[]storyArticle{{"Allen out", "0", 1}, {"Allen hurt", "30", 2}, {"Trade", "90", 3}},
			[]string{"Allen out, Allen hurt", "Trade"},
		},
		"similar to all, not only to one": {
			[]storyArticle{{"First", "0", 1}, {"Between", "35", 2}, {"Other subject", "70", 3}},
			[]string{"First, Between", "Other subject"},
		},
		"the more similar story": {
			[]storyArticle{{"First", "0", 1}, {"Second", "60", 2}, {"Closer to first", "25", 3}},
			[]string{"First, Closer to first", "Second"},
		},
		"the same headline in the next week": {
			[]storyArticle{{"Rankings", "0", 1}, {"Rankings", "0", 8 * 24}},
			[]string{"Rankings", "Rankings"},
		},
		"no story lasts longer than a week": {
			[]storyArticle{{"Today", "0", 1}, {"Four days ago", "0", 4 * 24}, {"Eight days ago", "0", 8 * 24}},
			[]string{"Today, Four days ago", "Eight days ago"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.Migrated(t)
			storeStoryArticles(t, pool, tc.articles...)
			result, err := NewClusterer(pool, directionEmbedder(t)).AssignBatch(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			all, stories := len(tc.articles), len(tc.want)
			if want := (ClusterResult{ItemsAssigned: all, ClustersCreated: stories, ClustersReused: all - stories, Status: "ok"}); *result != want {
				t.Errorf("result = %+v, want %+v", *result, want)
			}
			checkRows(t, pool, storyList, tc.want...)
		})
	}
}

func TestIntegration_NewArticleJoinsStoryOfEarlierRun(t *testing.T) {
	pool := dbtest.Migrated(t)
	clusterer := NewClusterer(pool, directionEmbedder(t))
	for _, article := range []storyArticle{{"Allen hurt", "0", 5}, {"Allen out", "10", 1}, {"Allen hurt before", "5", 9}} {
		storeStoryArticles(t, pool, article)
		if _, err := clusterer.AssignBatch(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
	}
	checkRows(t, pool, storyList, "Allen out, Allen hurt, Allen hurt before")
}

func TestIntegration_OnlyShownArticlesFormStories(t *testing.T) {
	pool := dbtest.Migrated(t)
	storeStoryArticles(t, pool, storyArticle{"Shown", "0", 1}, storyArticle{"Not relevant", "0", 1}, storyArticle{"Old version", "0", 1},
		storyArticle{"Copy", "0", 1}, storyArticle{"", "0", 1}, storyArticle{"Text that cannot be embedded", "x", 1})
	dbtest.Exec(t, pool, `UPDATE news_item SET is_relevant = title <> 'Not relevant', is_news = title <> 'Old version',
		quality_score = CASE WHEN title = 'Copy' THEN -0.5 END`)
	if _, err := NewClusterer(pool, directionEmbedder(t)).AssignBatch(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	checkRows(t, pool, storyList, "Shown")
}

func clusterItems(ns ...int) scriptedAnswer {
	answer := scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID}}
	for _, n := range ns {
		answer.rows = append(answer.rows, []any{scriptedID(n), "Allen out", "0", "2026-12-26 12:00:00+00"})
	}
	return answer
}

// An article whose lookup failed may belong to a story, so it must not start one.
func TestClusterBatch_FailedLookupWaitsForNextRun(t *testing.T) {
	lookups := 0
	pool, script := newScriptedDB(t,
		onSQL(clusterFindMatch, clusterItems(1, 2)),
		scriptedRule{clusterLookupMatch, func(string) scriptedAnswer {
			lookups++
			return scriptedAnswer{oids: []uint32{pgtype.UUIDOID}, fails: lookups == 1}
		}},
		onSQL(clusterStoreMatch, scriptedOK))
	result, err := NewClusterer(pool, directionEmbedder(t)).AssignBatch(t.Context(), 0)
	if want := (ClusterResult{ItemsAssigned: 1, ClustersCreated: 1, Status: "ok"}); err != nil || *result != want {
		t.Errorf("result = %+v, %v, want %+v", result, err, want)
	}
	script.wantCount(t, 1, clusterStoreMatch)
	script.wantCount(t, 1, clusterStoreMatch, scriptedID(2).String())
	script.wantCount(t, 1, clusterFindMatch, "LIMIT '200'") // never unbounded
}

func TestClusterBatch_FailedStoreIsNotCounted(t *testing.T) {
	joins := scriptedIDs(70)
	for name, lookup := range map[string]scriptedAnswer{"new story": scriptedOK, "known story": joins} {
		pool, _ := newScriptedDB(t, onSQL(clusterFindMatch, clusterItems(1)), onSQL(clusterLookupMatch, lookup),
			onSQL(clusterStoreMatch, scriptedFailed))
		result, err := NewClusterer(pool, directionEmbedder(t)).AssignBatch(t.Context(), 5)
		if want := (ClusterResult{Status: "ok"}); err == nil || *result != want {
			t.Errorf("%s: result = %+v, %v, want an error and %+v", name, result, err, want)
		}
	}
}

func TestClusterBatch_ReportsOutage(t *testing.T) {
	broken := clusterItems(1)
	broken.fails = true
	pool, _ := newScriptedDB(t, onSQL(clusterFindMatch, broken))
	if got, err := NewClusterer(pool, directionEmbedder(t)).AssignBatch(t.Context(), 5); err == nil {
		t.Errorf("without the list of articles: got %+v, want an error", got)
	}
	// Without vectors, no statement follows the first.
	pool, _ = newScriptedDB(t, onSQL(clusterFindMatch, clusterItems(1, 2)))
	noVectors := NewEmbedder(nil, embedStub(t, http.StatusBadRequest), 0, 0)
	if _, err := NewClusterer(pool, noVectors).AssignBatch(t.Context(), 5); err == nil || !strings.Contains(err.Error(), "all 2 failed") {
		t.Errorf("without vectors: error = %v, want the failure of both articles", err)
	}
}
