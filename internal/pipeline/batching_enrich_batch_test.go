package pipeline

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/llm"
)

// newBatchingRelevanceLLM is a chat server that answers "yes." to prompts containing
// "Mahomes" and "NO" to all others. It returns the prompts it got.
func newBatchingRelevanceLLM(t *testing.T) (*llm.Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		contents := make([]string, len(req.Messages))
		for i, m := range req.Messages {
			contents[i] = m.Content
		}
		prompt := strings.Join(contents, "\n")
		mu.Lock()
		prompts = append(prompts, prompt)
		mu.Unlock()
		answer := "NO"
		if strings.Contains(prompt, "Mahomes") {
			answer = "yes."
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"`+answer+`"}}]}`)
	}))
	t.Cleanup(srv.Close)
	return llm.New(llm.ProviderAgentgateway, srv.URL, "test", "", 10*time.Second), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(prompts)
	}
}

// batchingEnrichItem is a news_item row as enrichOne reads it.
type batchingEnrichItem struct{ id, title, summary, content string }

// newBatchingEnrichTable returns a database with the given unenriched items. Reading an
// item titled "Unreadable" and updating one titled "Unwritable" fail.
func newBatchingEnrichTable(t *testing.T, items ...batchingEnrichItem) *batchingWireDB {
	t.Helper()
	byID := func(id string) batchingEnrichItem {
		return items[slices.IndexFunc(items, func(it batchingEnrichItem) bool { return it.id == id })]
	}
	return newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		switch {
		case strings.Contains(s.sql, "WHERE quality_score IS NULL"):
			reply := batchingWireReply{types: []uint32{pgtype.UUIDOID}}
			for _, it := range items {
				reply.rows = append(reply.rows, []string{it.id})
			}
			return reply
		case strings.Contains(s.sql, "JOIN source s"):
			it := byID(s.args[0])
			if it.title == "Unreadable" {
				return batchingWireReply{fail: "rejected"}
			}
			return batchingWireReply{
				types: []uint32{
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID,
				},
				rows: [][]string{{it.title, it.summary, it.content, batchingWireNull, uuid.NewString(), "ESPN", batchingWireNull}},
			}
		case strings.Contains(s.sql, "UPDATE news_item") && byID(s.args[4]).title == "Unwritable":
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})
}

func TestBatchingEnrichBatchStoresClassification(t *testing.T) {
	relevant := batchingEnrichItem{
		uuid.NewString(), "Patrick Mahomes update", "Short summary",
		"The Chiefs QB has an ankle injury. " + strings.Repeat("x", 1000),
	}
	other := batchingEnrichItem{uuid.NewString(), "Stadium news", "The Packers sell naming rights", batchingWireNull}
	wire := newBatchingEnrichTable(t, relevant, other)
	client, _ := newBatchingRelevanceLLM(t)

	got, err := NewEnricher(wire.pool, client, 2).EnrichBatch(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EnrichResult{Enriched: 2, FantasyRelevant: 1, NotRelevant: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}

	// Without content the entities come from the summary.
	want := map[string]struct {
		relevant, quality string
		entities          []string
	}{
		relevant.id: {"true", "0.75", []string{"Kansas City Chiefs", "QB", "Patrick Mahomes"}},
		other.id:    {"false", "0.1", []string{"Green Bay Packers"}},
	}
	updates := wire.applied("UPDATE news_item")
	if len(updates) != len(want) {
		t.Fatalf("stored %d items, want %d", len(updates), len(want))
	}
	for _, s := range updates {
		w := want[s.args[4]]
		if !strings.HasPrefix(s.args[0], w.relevant[:1]) || s.args[3] != w.quality {
			t.Errorf("item %s: relevant = %s, quality = %s, want %s and %s", s.args[4], s.args[0], s.args[3], w.relevant, w.quality)
		}
		for _, entity := range w.entities {
			if !strings.Contains(s.args[1], entity) {
				t.Errorf("item %s: entities = %s, want %q among them", s.args[4], s.args[1], entity)
			}
		}
	}
}

func TestBatchingEnrichBatchSkipsFailedItems(t *testing.T) {
	good := batchingEnrichItem{uuid.NewString(), "Mahomes", batchingWireNull, batchingWireNull}
	wire := newBatchingEnrichTable(t,
		batchingEnrichItem{uuid.NewString(), "Unreadable", batchingWireNull, batchingWireNull},
		batchingEnrichItem{uuid.NewString(), "Unwritable", batchingWireNull, batchingWireNull},
		good,
	)
	client, _ := newBatchingRelevanceLLM(t)

	got, err := NewEnricher(wire.pool, client, 0).EnrichBatch(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EnrichResult{Enriched: 1, FantasyRelevant: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	if updates := wire.applied("UPDATE news_item"); len(updates) != 1 || updates[0].args[4] != good.id {
		t.Errorf("stored %+v, want only item %s", updates, good.id)
	}
}

func TestBatchingEnrichBatchReportsFailedQuery(t *testing.T) {
	wire := newBatchingEnrichTable(t)
	client, _ := newBatchingRelevanceLLM(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := NewEnricher(wire.pool, client, 1).EnrichBatch(ctx, 5); err == nil {
		t.Fatalf("result = %+v without an error, want the canceled context reported", got)
	}
}

func TestBatchingClassificationPromptIsBounded(t *testing.T) {
	wire := newBatchingEnrichTable(t, batchingEnrichItem{uuid.NewString(), "Title", strings.Repeat("é", 600) + "END", batchingWireNull})
	client, prompts := newBatchingRelevanceLLM(t)
	if _, err := NewEnricher(wire.pool, client, 1).EnrichBatch(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	sent := prompts()
	if len(sent) != 1 {
		t.Fatalf("sent %d prompts, want 1", len(sent))
	}
	_, summary, _ := strings.Cut(sent[0], "\nSummary: ")
	if utf8.RuneCountInString(summary) > 500 || !strings.HasPrefix(summary, "éé") || strings.ContainsRune(summary, '\uFFFD') {
		t.Errorf("summary in the prompt = %q, want at most 500 characters and none cut", summary)
	}
}

func TestBatchingExtractEntitiesLimits(t *testing.T) {
	names := []string{
		"Aaron Ace", "Bob Bee", "Carl Cee", "Dan Dee", "Ed Eel", "Fred Fox", "Gus Gun", "Hal Hen", "Ian Ink",
		"Jim Jay", "Kip Key", "Lee Log", "Max Mud", "Ned Net", "Oz Oak", "Pat Pen", "Quin Quo", "Rob Rye",
	}
	if got := extractEntities(strings.Join(names, ", "), "title"); len(got) != 15 {
		t.Errorf("got %d entities, want the 18 names cut to 15", len(got))
	}

	beyond := strings.Repeat("x ", maxEntityScanChars) + "Patrick Mahomes"
	if got := extractEntities(beyond, "title"); len(got) != 0 {
		t.Errorf("entities = %q, want none from beyond the scanned text", got)
	}
	if got := extractTopics(strings.Repeat("x ", maxEntityScanChars)+"injury", "title"); len(got) != 0 {
		t.Errorf("topics = %q, want none from beyond the scanned text", got)
	}
}
