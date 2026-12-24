package pipeline

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
)

const (
	llmItemA = "00000000-0000-0000-0000-0000000000a1"
	llmItemB = "00000000-0000-0000-0000-0000000000b1"
	llmItemC = "00000000-0000-0000-0000-0000000000c1"
)

// chatStub is a chat server. It answers with the first answer whose key is in
// the user prompt, and with status 500 if there is none.
type chatStub struct {
	client  *llm.Client
	mu      sync.Mutex
	prompts []string
}

func newChatStub(t *testing.T, answers map[string]string) *chatStub {
	t.Helper()
	stub := &chatStub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]string `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || req.Messages[0]["role"] != "system" {
			t.Errorf("request %+v (%v), want a system and a user message", req, err)
			return
		}
		prompt := req.Messages[1]["content"]
		stub.mu.Lock()
		stub.prompts = append(stub.prompts, prompt)
		stub.mu.Unlock()
		for key, answer := range answers {
			if strings.Contains(prompt, key) {
				content, err := json.Marshal(answer)
				if err != nil {
					t.Errorf("encode answer: %v", err)
				}
				_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, content)
				return
			}
		}
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	stub.client = llm.New(llm.ProviderOpenAI, server.URL, "blurb-1", "", time.Minute)
	return stub
}

// embedStub returns the vector [n] for the n-th text of a request.
func embedStub(t *testing.T, status int) *embed.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		}
		w.WriteHeader(status)
		vectors := make([]string, len(req.Input))
		for i := range vectors {
			vectors[i] = fmt.Sprintf(`{"embedding":[%d]}`, i+1)
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(vectors, ","))
	}))
	t.Cleanup(server.Close)
	return embed.New(server.URL, "m")
}

// --- Enricher ---

func enrichRow(title, summary, content string) [][]string {
	return [][]string{{title, summary, content, sqlNull, rssSourceID, "Source", "https://news.test/a"}}
}

func TestEnrichBatchFlow_StoresClassification(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t,
		scriptedReply{match: "WHERE quality_score IS NULL", rows: [][]string{{llmItemA}, {llmItemB}, {llmItemC}}},
		scriptedReply{match: "WHERE ni.id = '" + llmItemA, rows: enrichRow("Saquon Barkley limited", "Knee injury", strings.Repeat("a ", 200))},
		scriptedReply{match: "WHERE ni.id = '" + llmItemB, rows: enrichRow("Stadium news", sqlNull, sqlNull)},
		scriptedReply{match: "WHERE ni.id = '" + llmItemC, fails: true},
	)
	chat := newChatStub(t, map[string]string{"Barkley": " yes.", "Stadium": "NO"})

	result, err := NewEnricher(pool, chat.client, 2).EnrichBatch(t.Context(), 30)
	if err != nil || *result != (EnrichResult{Enriched: 2, FantasyRelevant: 1, NotRelevant: 1, Status: "ok"}) {
		t.Fatalf("EnrichBatch() = %+v, %v", result, err)
	}
	pg.wantOne(t, "WHERE quality_score IS NULL", "LIMIT '30'")
	pg.wantOne(t, "is_relevant = 't'", "entities = '{\"Saquon Barkley\"}'", "topics = '{injury}'", "quality_score = '0.5'", llmItemA)
	pg.wantOne(t, "is_relevant = 'f'", "quality_score = '0.1'", llmItemB)
	pg.wantNone(t, "UPDATE news_item", llmItemC)
}

func TestEnrichBatchFlow_FailedUpdateIsNotCounted(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t,
		scriptedReply{match: "WHERE quality_score IS NULL", rows: [][]string{{llmItemA}}},
		scriptedReply{match: "WHERE ni.id =", rows: enrichRow("Barkley", "", "")},
		scriptedReply{match: "UPDATE news_item", fails: true},
	)
	chat := newChatStub(t, map[string]string{"Barkley": "YES"})
	result, err := NewEnricher(pool, chat.client, 0).EnrichBatch(t.Context(), 5)
	if err == nil || *result != (EnrichResult{Status: "ok"}) {
		t.Errorf("EnrichBatch() = %+v, %v, want an error and nothing enriched", result, err)
	}
}

// A limit of 0 would block errgroup forever, so the constructor replaces it.
func TestNewEnricher_ConcurrencyIsPositive(t *testing.T) {
	t.Parallel()
	for given, want := range map[int]int{-1: 1, 0: 1, 1: 1, 6: 6} {
		if got := NewEnricher(nil, nil, given).maxConcurrency; got != want {
			t.Errorf("concurrency for %d = %d, want %d", given, got, want)
		}
	}
}

// --- FactExtractor ---

const barkleyFacts = "Here you go:\n" + `[
	{"fact": " Saquon Barkley (PHI) was limited in practice. ", "confidence": "high", "entities": ["Saquon Barkley"], "topics": ["injury"]},
	{"fact": "Too short", "confidence": "high"},
	{"fact": "Will Shipley (PHI) took first-team snaps.", "confidence": "certain"}]`

func TestExtractBatch_StoresFactsWithEmbeddings(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t,
		scriptedReply{match: "SELECT ni.id FROM news_item ni", rows: [][]string{{llmItemA}, {llmItemB}}},
		scriptedReply{match: "FROM news_item WHERE id = '" + llmItemA, rows: [][]string{
			{"Practice report", "Barkley was limited.", "Summary", "2026-11-05 12:00:00+00", "2026-11-06 12:00:00+00"},
		}},
		scriptedReply{match: "FROM news_item WHERE id = '" + llmItemB, fails: true},
	)
	chat := newChatStub(t, map[string]string{"Barkley": barkleyFacts})

	result, err := NewFactExtractor(pool, chat.client, embedStub(t, http.StatusOK)).ExtractBatch(t.Context(), 10)
	if err != nil || *result != (FactsResult{Processed: 1, FactsExtracted: 2, Errors: 1, Status: "ok"}) {
		t.Fatalf("ExtractBatch() = %+v, %v", result, err)
	}
	published := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	want := factsUserPrompt(&factSource{title: "Practice report", body: "Barkley was limited.", publishedAt: &published})
	if len(chat.prompts) != 1 || chat.prompts[0] != want {
		t.Errorf("prompts = %q, want only %q", chat.prompts, want)
	}
	pg.wantOne(t, "INSERT INTO fact", "'Saquon Barkley (PHI) was limited in practice.'", "'high'", "'[1]'", "2026-11-05", llmItemA)
	// An unknown confidence is stored as NULL.
	pg.wantOne(t, "INSERT INTO fact", "'Will Shipley (PHI) took first-team snaps.'", "null , '[2]'")
	if inserts := pg.containing("INSERT INTO fact"); len(inserts) != 2 {
		t.Errorf("%d facts inserted, want 2", len(inserts))
	}
}

func TestExtractOne_PicksFirstNonEmptyText(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, title, content, summary, want string }{
		{"content", "Barkley title", "Barkley content", "Barkley summary", "Barkley content"},
		{"summary", "Barkley title", sqlNull, "Barkley summary", "Barkley summary"},
		{"title", "Barkley title", "", "", "Barkley title"},
		{"long content", "Barkley title", strings.Repeat("a", 2*maxBodyChars), "", strings.Repeat("a", maxBodyChars)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, _ := newScriptedPostgres(t, scriptedReply{
				match: "FROM news_item WHERE id =", rows: [][]string{{tt.title, tt.content, tt.summary, sqlNull, sqlNull}},
			})
			chat := newChatStub(t, map[string]string{"Barkley": "[]"})
			result := extractFacts(t, pool, chat, http.StatusOK)
			if result.err != nil || result.count != 0 {
				t.Errorf("extractOne() = %d, %v, want no facts", result.count, result.err)
			}
			if want := factsUserPrompt(&factSource{title: tt.title, body: tt.want}); len(chat.prompts) != 1 || chat.prompts[0] != want {
				t.Errorf("prompts = %q, want only %q", chat.prompts, want)
			}
		})
	}
}

type extractOutcome struct {
	count int
	err   error
}

func extractFacts(t *testing.T, pool *db.Pool, chat *chatStub, embedStatus int) extractOutcome {
	t.Helper()
	count, err := NewFactExtractor(pool, chat.client, embedStub(t, embedStatus)).extractOne(t.Context(), [16]byte{1})
	return extractOutcome{count, err}
}

func TestExtractOne_WithoutTextSkipsTheModel(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t, scriptedReply{
		match: "FROM news_item WHERE id =", rows: [][]string{{" ", sqlNull, sqlNull, sqlNull, sqlNull}},
	})
	chat := newChatStub(t, nil)
	if result := extractFacts(t, pool, chat, http.StatusOK); result.err != nil || result.count != 0 || len(chat.prompts) != 0 {
		t.Errorf("extractOne() = %+v with %d prompts, want none", result, len(chat.prompts))
	}
}

func TestExtractOne_ReportsServiceFailures(t *testing.T) {
	t.Parallel()
	row := [][]string{{"Title", "Barkley was limited.", "", sqlNull, sqlNull}}
	for _, tt := range []struct {
		name, want  string
		answers     map[string]string
		embedStatus int
	}{
		{"model", "llm: ", nil, http.StatusOK},
		{"embedder", "embed facts: ", map[string]string{"Barkley": barkleyFacts}, http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, pg := newScriptedPostgres(t, scriptedReply{match: "FROM news_item WHERE id =", rows: row})
			result := extractFacts(t, pool, newChatStub(t, tt.answers), tt.embedStatus)
			if result.err == nil || !strings.HasPrefix(result.err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", result.err, tt.want)
			}
			pg.wantNone(t, "INSERT INTO fact")
		})
	}
}

func TestExtractOne_CountsStoredFactsOnly(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t,
		scriptedReply{match: "FROM news_item WHERE id =", rows: [][]string{{"Title", "Barkley was limited.", "", sqlNull, sqlNull}}},
		scriptedReply{match: "Will Shipley", fails: true},
	)
	chat := newChatStub(t, map[string]string{"Barkley": barkleyFacts})
	if result := extractFacts(t, pool, chat, http.StatusOK); result.err != nil || result.count != 1 {
		t.Errorf("extractOne() = %+v, want 1 stored fact", result)
	}
}

// --- StoryGenerator ---

const barkleyStory = "Saquon Barkley was limited in practice, so managers should have a backup ready for Sunday."

func TestGenerateBatch_StoresStories(t *testing.T) {
	t.Parallel()
	pool, pg := newScriptedPostgres(t,
		scriptedReply{match: "WHERE news_story IS NULL", rows: [][]string{{llmItemA}, {llmItemB}, {llmItemC}}},
		scriptedReply{match: "content_text FROM news_item WHERE id = '" + llmItemA, rows: [][]string{
			{"Barkley limited", "Knee issue.", "The whole article."},
		}},
		scriptedReply{match: "content_text FROM news_item WHERE id = '" + llmItemB, rows: [][]string{{"Unusable", "Summary", ""}}},
		scriptedReply{match: "content_text FROM news_item WHERE id = '" + llmItemC, fails: true},
		scriptedReply{match: "FROM fact WHERE news_item_id = '" + llmItemA, rows: [][]string{
			{"Barkley was\nlimited."}, {strings.Repeat("long ", 100)},
		}},
	)
	chat := newChatStub(t, map[string]string{"Barkley": "```\n\"" + barkleyStory + "\"\n```", "Unusable": "No."})

	result, err := NewStoryGenerator(pool, chat.client).GenerateBatch(t.Context(), 10)
	if err != nil || *result != (StoryResult{Processed: 1, StoriesGenerated: 1, Errors: 2, Candidates: 3, Status: "ok"}) {
		t.Fatalf("GenerateBatch() = %+v, %v", result, err)
	}
	pg.wantOne(t, "UPDATE news_item SET news_story = '"+barkleyStory+"'", "news_story_model = '"+chat.client.ModelTag()+"'", llmItemA)
	pg.wantNone(t, "SET news_story = ", llmItemB)
	pg.wantOne(t, "'skipped:invalid'", llmItemB)

	longFact := "- " + strings.TrimSpace(strings.Repeat("long ", 43)) + " long…"
	want := "Item title: Barkley limited\nSummary: Knee issue.\nBody excerpt: The whole article.\n" +
		"Atomic facts:\n- Barkley was limited.\n" + longFact + "\n"
	if got := chat.prompts[0]; got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
}

func TestGenerateOne_UsesBodyWithoutSummary(t *testing.T) {
	t.Parallel()
	body := "Barkley was\nlimited. " + strings.Repeat("More. ", 400)
	pool, _ := newScriptedPostgres(t, scriptedReply{match: "content_text FROM news_item", rows: [][]string{{sqlNull, "  ", body}}})
	chat := newChatStub(t, map[string]string{"Barkley": barkleyStory})
	if _, err := NewStoryGenerator(pool, chat.client).generateOne(t.Context(), [16]byte{1}); err != nil {
		t.Fatal(err)
	}
	prompt := chat.prompts[0]
	for _, part := range []string{
		"Item title: (untitled)\n", "Body excerpt: Barkley was limited. More.", "Atomic facts:\n- (no atomic facts extracted)\n",
	} {
		if !strings.Contains(prompt, part) {
			t.Errorf("prompt %q lacks %q", prompt, part)
		}
	}
	if len(prompt) > maxBodyCharsStory+200 {
		t.Errorf("prompt has %d bytes: the body was not cut", len(prompt))
	}
}

func TestGenerateOne_ReportsFailures(t *testing.T) {
	t.Parallel()
	row := scriptedReply{match: "content_text FROM news_item", rows: [][]string{{"Barkley", "Summary", ""}}}
	pool, pg := newScriptedPostgres(t, row)
	if _, err := NewStoryGenerator(pool, newChatStub(t, nil).client).generateOne(t.Context(), [16]byte{1}); err == nil {
		t.Error("the model's failure was not reported")
	}
	pg.wantNone(t, "UPDATE news_item")

	pool, _ = newScriptedPostgres(t, row, scriptedReply{match: "UPDATE news_item", fails: true})
	chat := newChatStub(t, map[string]string{"Barkley": barkleyStory})
	if _, err := NewStoryGenerator(pool, chat.client).generateOne(t.Context(), [16]byte{1}); err == nil {
		t.Error("the failed update was not reported")
	}
}

// --- All batches ---

func TestBatches_ReportUnavailableDatabase(t *testing.T) {
	t.Parallel()
	pool, _ := newScriptedPostgres(t)
	pool.Close()
	for name, run := range map[string]func() error{
		"bodies":  func() error { _, err := NewBodyFetcher(pool).FetchBatch(t.Context(), 1); return err },
		"enrich":  func() error { _, err := NewEnricher(pool, nil, 1).EnrichBatch(t.Context(), 1); return err },
		"facts":   func() error { _, err := NewFactExtractor(pool, nil, nil).ExtractBatch(t.Context(), 1); return err },
		"stories": func() error { _, err := NewStoryGenerator(pool, nil).GenerateBatch(t.Context(), 1); return err },
	} {
		if err := run(); err == nil {
			t.Errorf("%s: no error on a closed pool", name)
		}
	}
}
