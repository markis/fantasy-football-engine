package pipeline

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mmcdole/gofeed/v2"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
)

// batchJob is a job with two items in its queue.
type batchJob struct {
	queue scriptedRule
	first string // the first statement about an item
	run   func(ctx context.Context, pool *db.Pool) error
}

func batchJobs(t *testing.T) map[string]batchJob {
	t.Helper()
	noChat := llm.New(llm.ProviderAgentgateway, "http://127.0.0.1:1", "m", "", time.Second)
	noEmbeddings := embed.New("http://127.0.0.1:1", "m")
	articles := newStubSiteClient(t, func(http.ResponseWriter, *http.Request) { t.Error("requested an article") })
	return map[string]batchJob{
		"bodies": {
			onSQL(bodyLoadMatch, pendingBodies(
				[]any{scriptedID(1), "https://a.example/1", nil, nil, nil}, []any{scriptedID(2), "https://a.example/2", nil, nil, nil})),
			bodyClaimMatch,
			func(ctx context.Context, pool *db.Pool) error {
				_, err := (&BodyFetcher{pool: pool, client: articles}).FetchBatch(ctx, 5)
				return err
			},
		},
		"chunk": {onSQL(chunkFindMatch, scriptedIDs(1, 2)), chunkLoadMatch, func(ctx context.Context, pool *db.Pool) error {
			_, err := NewChunker(pool).ChunkBatch(ctx, 5)
			return err
		}},
		"dedup": {
			onSQL(dedupLoadMatch, dedupRows(dedupRow(1, "a", nil), dedupRow(2, "b", nil))), dedupVectorsMatch,
			func(ctx context.Context, pool *db.Pool) error {
				_, err := NewDedupChecker(pool).CheckBatch(ctx, 5)
				return err
			},
		},
		"enrich": {onSQL(enrichFindMatch, scriptedIDs(1, 2)), enrichLoadMatch, func(ctx context.Context, pool *db.Pool) error {
			_, err := NewEnricher(pool, noChat, 1).EnrichBatch(ctx, 5)
			return err
		}},
		"cluster": {onSQL(clusterFindMatch, scriptedIDs(1, 2)), clusterItemMatch, func(ctx context.Context, pool *db.Pool) error {
			_, err := NewClusterer(pool).AssignBatch(ctx, 5)
			return err
		}},
		"facts": {onSQL(factsFindMatch, scriptedIDs(1, 2)), factsLoadMatch, func(ctx context.Context, pool *db.Pool) error {
			_, err := NewFactExtractor(pool, noChat, noEmbeddings).ExtractBatch(ctx, 5)
			return err
		}},
		"stories": {onSQL(storyFindMatch, scriptedIDs(1, 2)), storyLoadMatch, func(ctx context.Context, pool *db.Pool) error {
			_, err := NewStoryGenerator(pool, noChat).GenerateBatch(ctx, 5)
			return err
		}},
	}
}

func TestBatches_FailWhenEveryItemFails(t *testing.T) {
	for name, job := range batchJobs(t) {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(t, onSQL(bodyReleaseMatch, scriptedOK), job.queue,
				onSQL(job.first, scriptedFailed), onSQL(dedupExactMatch, scriptedOK))
			err := job.run(t.Context(), pool)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || !strings.Contains(err.Error(), "all 2 failed") {
				t.Errorf("error = %v, want the database error of both items", err)
			}
			script.wantCount(t, 2, job.first)
		})
	}
}

func TestBatches_StopWhenContextEnds(t *testing.T) {
	for name, job := range batchJobs(t) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pool, script := newScriptedDB(t, onSQL(bodyReleaseMatch, scriptedOK), job.queue, onSQL(dedupExactMatch, scriptedOK),
				scriptedRule{job.first, func(string) scriptedAnswer {
					cancel()
					return scriptedFailed
				}})
			if err := job.run(ctx, pool); !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
			script.wantCount(t, 1, job.first)
		})
	}
}

func TestEmbedBatch_ReportsOutageAndCancellation(t *testing.T) {
	chunks := scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.TextOID}, rows: [][]any{{scriptedID(1), "a"}, {scriptedID(2), "b"}}}
	const find, store = "SELECT id, chunk_text FROM news_chunk", "UPDATE news_chunk SET embedding"
	outage := newScriptedEmbedder(t, func(int) int { return -1 })

	t.Run("outage", func(t *testing.T) {
		pool, _ := newScriptedDB(t, onSQL(find, chunks))
		result, err := NewEmbedder(pool, outage, 8, 1).EmbedChunkBatch(t.Context(), 5)
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Errorf("error = %v, want the 503", err)
		}
		if result == nil || result.Errors != 2 {
			t.Errorf("result = %+v, want 2 errors", result)
		}
	})
	t.Run("nothing can be stored", func(t *testing.T) {
		pool, _ := newScriptedDB(t, onSQL(find, chunks), onSQL(store, scriptedFailed))
		if _, err := NewEmbedder(pool, newScriptedEmbedder(t, oneVectorEach), 8, 1).EmbedChunkBatch(t.Context(), 5); err == nil {
			t.Error("the failed writes were not reported")
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requests := 0
		canceling := newScriptedEmbedder(t, func(int) int {
			requests++
			cancel()
			return -1
		})
		pool, _ := newScriptedDB(t, onSQL(find, chunks))
		if _, err := NewEmbedder(pool, canceling, 1, 1).EmbedChunkBatch(ctx, 5); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
		if requests != 1 {
			t.Errorf("%d requests, want 1", requests)
		}
	})
	t.Run("cut-off queue", func(t *testing.T) {
		broken := chunks
		broken.fails = true
		pool, script := newScriptedDB(t, onSQL(find, broken))
		if _, err := NewEmbedder(pool, outage, 8, 1).EmbedChunkBatch(t.Context(), 5); err == nil {
			t.Error("the failed query was not reported")
		}
		script.wantCount(t, 0, store)
	})
}

// An answer that the model got wrong says nothing about the service.
func TestBatches_UnusableAnswersAreNotAnOutage(t *testing.T) {
	model, _ := newScriptedLLM(t, func(string) string { return "[{broken" })
	pool, _ := newScriptedDB(t,
		onSQL(factsFindMatch, scriptedIDs(1)), onSQL(factsLoadMatch, factsItem("T", "Text.", nil, time.Hour)),
		onSQL(storyFindMatch, scriptedIDs(1)), onSQL(storyLoadMatch, scriptedTexts("T", "Summary", "Text")),
		onSQL(storyFactsMatch, storyFacts()), onSQL(storySkipMatch, scriptedOK))
	facts, err := NewFactExtractor(pool, model, nil).ExtractBatch(t.Context(), 5)
	if err != nil || facts.Errors != 1 {
		t.Errorf("facts: %+v, %v; want 1 error in a job that worked", facts, err)
	}
	stories, err := NewStoryGenerator(pool, model).GenerateBatch(t.Context(), 5)
	if err != nil || stories.Errors != 1 {
		t.Errorf("stories: %+v, %v; want 1 error in a job that worked", stories, err)
	}
}

// The second article is never requested, so skipping it does not mean that the
// sites work.
func TestBodyBatch_SiteOutage(t *testing.T) {
	pool, script := newScriptedDB(t,
		onSQL(bodyReleaseMatch, scriptedOK),
		onSQL(bodyLoadMatch, pendingBodies([]any{scriptedID(1), "https://a.example/1", nil, nil, nil},
			[]any{scriptedID(2), "https://www.espn.com/2", nil, nil, nil})),
		onSQL(bodyClaimMatch, bodyAttempts(1)),
		onSQL("SET body_fetch_status =", scriptedOK))
	site := newStubSiteClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := (&BodyFetcher{pool: pool, client: site}).FetchBatch(t.Context(), 5); !errors.Is(err, errBodyUnavailable) {
		t.Errorf("error = %v, want errBodyUnavailable", err)
	}
	script.wantCount(t, 1, bodyPendingMatch)
}

// Another run can claim an item between the query and the claim.
func TestBodyBatch_ItemsClaimedByAnotherRunAreNoFailure(t *testing.T) {
	pool, _ := newScriptedDB(t,
		onSQL(bodyReleaseMatch, scriptedOK),
		onSQL(bodyLoadMatch, pendingBodies([]any{scriptedID(1), "https://a.example/1", nil, nil, nil})),
		onSQL(bodyClaimMatch, scriptedAnswer{oids: []uint32{pgtype.Int4OID}}))
	if _, err := (&BodyFetcher{pool: pool}).FetchBatch(t.Context(), 5); err != nil {
		t.Errorf("error = %v, want none", err)
	}
}

// --- Feeds ---

// With the new validators the server would answer 304 from now on, and the entry
// that was not stored would never be offered again.
func TestFeedFetch_KeepsOldValidatorsWhenAnEntryFails(t *testing.T) {
	url := newFeedServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Last-Modified", "Tue, 08 Sep 2026 12:00:00 GMT")
		_, _ = io.WriteString(w, feedDocument(
			feedEntry("bad", "/bad", "Bad", time.Hour), feedEntry("good", "/good", "Good", time.Hour)))
	})
	const oldDate = "Mon, 07 Sep 2026 12:00:00 GMT"
	for name, tc := range map[string]struct {
		failing string
		wantErr bool
	}{
		"one entry fails":    {"'bad'", false},
		"every entry fails":  {feedInsertMatch, true},
		"lookup by id fails": {feedByGUIDMatch, true},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(t,
				onSQL(feedSourceMatch, feedSource(`"v1"`, oldDate)),
				onSQL(feedRawMatch, scriptedIDs(9)),
				onSQL(tc.failing, scriptedFailed),
				onSQL(feedByGUIDMatch, scriptedIDs()), onSQL(feedByURLMatch, scriptedIDs()),
				onSQL(feedInsertMatch, scriptedOK), onSQL(feedPollMatch, scriptedOK))
			got, err := newFeedTestFetcher(pool).Fetch(t.Context(), url, 7)
			if (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %v", err, tc.wantErr)
			}
			if got == nil || got.Status == "ok" {
				t.Errorf("result = %+v, want a status other than ok", got)
			}
			script.wantCount(t, 1, feedPollMatch)
			script.wantCount(t, 1, feedPollMatch, `"v1"`, oldDate)
		})
	}
}

// An entry that cannot be looked up may be stored already, so it is not new.
func TestFeedFetch_FailedLookupDoesNotInsert(t *testing.T) {
	for _, failing := range []string{feedByGUIDMatch, feedByURLMatch} {
		pool, script := newScriptedDB(t, onSQL(failing, scriptedFailed),
			onSQL(feedByGUIDMatch, scriptedIDs()), onSQL(feedInsertMatch, scriptedOK))
		entry := &gofeed.Item{ID: "guid", Link: "https://a.example/1", Title: "Title"}
		if _, _, err := newFeedTestFetcher(pool).upsertNewsItem(t.Context(), scriptedID(1), "rss", entry, scriptedID(2)); err == nil {
			t.Errorf("%s: no error, want the database error", failing)
		}
		script.wantCount(t, 0, feedInsertMatch)
	}
}

// --- FantasyPros news ---

func TestFPNewsFetch_CountsStoredNotesOnly(t *testing.T) {
	const notes = `{"news":[{"id":"1","title":"Stored","desc":"Allen is out."},{"title":"No id","desc":"Text."},
		{"id":"3","title":"NBA note","desc":"The NBA finals."},{"id":"4","title":"Broken","desc":"Cook is out."}]}`
	pool, _ := newScriptedDB(t,
		onSQL(fpSourceMatch, scriptedIDs(90)), onSQL("'Broken'", scriptedFailed),
		onSQL(fpLookupMatch, scriptedIDs()), onSQL(fpInsertMatch, scriptedOK))
	fetcher := newFPNewsTestFetcher(t, pool, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, notes) })
	got, err := fetcher.Fetch(t.Context())
	if err != nil || got.Ingested != 1 {
		t.Errorf("got %+v, %v; want 1 note", got, err)
	}
}

func TestFPNewsFetch_FailsWhenNothingCanBeStored(t *testing.T) {
	const notes = `{"news":[{"id":"1","title":"A","desc":"Allen is out."},{"id":"2","title":"B","desc":"Cook is out."}]}`
	for name, failing := range map[string]string{"insert": fpInsertMatch, "lookup": fpLookupMatch, "source": fpSourceMatch} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(t,
				onSQL(failing, scriptedFailed), onSQL(fpSourceMatch, scriptedIDs(90)),
				onSQL(fpLookupMatch, scriptedIDs()), onSQL(fpInsertMatch, scriptedOK))
			fetcher := newFPNewsTestFetcher(t, pool, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, notes) })
			if got, err := fetcher.Fetch(t.Context()); err == nil {
				t.Errorf("got %+v, want the database error", got)
			}
			if failing != fpInsertMatch {
				script.wantCount(t, 0, fpInsertMatch)
			}
			script.wantCount(t, 0, fpNewSourceMatch)
		})
	}
}

// --- Clusters, stories and duplicates ---

func TestClusterBatch_FailedLookupDoesNotCreateCluster(t *testing.T) {
	pool, script := newScriptedDB(t,
		onSQL(clusterFindMatch, scriptedIDs(1)), onSQL(clusterItemMatch, clusterItem("Allen out")),
		onSQL(clusterVectorsMatch, clusterVectors("[1]", "[2]")),
		onSQL("'[1]'", nearestCluster(51, 0.9)), onSQL(clusterNearestMatch, scriptedFailed),
		onSQL(clusterCreateMatch, scriptedIDs(70)))
	if got, err := NewClusterer(pool).AssignBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, clusterCreateMatch)
}

func TestStoryBatch_NeedsAllFacts(t *testing.T) {
	cutOff := storyFacts("Fact one.")
	cutOff.fails = true
	for name, facts := range map[string]scriptedAnswer{"query fails": scriptedFailed, "query is cut off": cutOff} {
		t.Run(name, func(t *testing.T) {
			model, script := newScriptedLLM(t, func(string) string { return usableStory })
			pool, statements := newScriptedDB(t,
				onSQL(storyFindMatch, scriptedIDs(1)), onSQL(storyLoadMatch, scriptedTexts("T", "Summary", "Text")),
				onSQL(storyFactsMatch, facts), onSQL(storyStoreMatch, scriptedOK))
			if got, err := NewStoryGenerator(pool, model).GenerateBatch(t.Context(), 5); err == nil {
				t.Errorf("got %+v, want the database error", got)
			}
			if prompts := script.received(); len(prompts) != 0 {
				t.Errorf("asked the model without all the facts: %q", prompts)
			}
			statements.wantCount(t, 0, storyStoreMatch)
			statements.wantCount(t, 0, storySkipMatch)
		})
	}
}

func TestDedupBatch_CountsMarkedDuplicatesOnly(t *testing.T) {
	sameHash := scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.Int8OID}, rows: [][]any{{scriptedID(20), 0}}}
	for name, item := range map[string][]any{
		"exact": dedupRow(1, "url", nil), "near": dedupRow(1, nil, 0), "semantic": dedupRow(1, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := newScriptedDB(t,
				onSQL(dedupLoadMatch, dedupRows(item)),
				onSQL(dedupVectorsMatch, scriptedTexts("[1]")),
				onSQL(dedupExactMatch, scriptedIDs(20)), onSQL(dedupNearMatch, sameHash), onSQL(dedupSimilarMatch, scriptedIDs(20)),
				onSQL(dedupMarkMatch, scriptedFailed))
			got, err := NewDedupChecker(pool).CheckBatch(t.Context(), 5)
			if err == nil {
				t.Error("the failed update was not reported")
			}
			if got == nil || got.ExactDups+got.NearDups+got.SemanticDups != 0 {
				t.Errorf("result = %+v, want no duplicates", got)
			}
		})
	}
}

func TestDedupBatch_ReportsCutOffNearDuplicates(t *testing.T) {
	cutOff := scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.Int8OID}, rows: [][]any{{scriptedID(20), 0b1111}}, fails: true}
	pool, script := newScriptedDB(t,
		onSQL(dedupLoadMatch, dedupRows(dedupRow(1, nil, 0))),
		onSQL(dedupVectorsMatch, scriptedAnswer{oids: []uint32{pgtype.TextOID}}),
		onSQL(dedupNearMatch, cutOff))
	if got, err := NewDedupChecker(pool).CheckBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, dedupMarkMatch)
}
