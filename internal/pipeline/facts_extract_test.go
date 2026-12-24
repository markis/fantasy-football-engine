package pipeline

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
)

const (
	factItemA = "aaaaaaaa-1111-0000-0000-000000000001"
	factItemB = "bbbbbbbb-1111-0000-0000-000000000002"

	sqlFactQueue  = "ni.is_relevant = true"
	sqlFactSource = "SELECT title, content_text, summary_short"
	sqlNewFact    = "INSERT INTO fact"

	twoFactsAnswer = `Here you go: [
		{"fact":"  Saquon Barkley (PHI) was limited in practice.  ","confidence":"high","entities":["Saquon Barkley"],"topics":["injury"]},
		{"fact":"too short","confidence":"high"},
		{"fact":"A.J. Brown (PHI) returned to full practice.","confidence":"certain"}]`
)

func factSourceRow(title, content, summary string) writesReply {
	return writesReply{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID},
		rows:  [][]string{{title, content, summary, "2026-10-04 12:30:00+00", "2026-10-05 00:00:00+00"}},
	}
}

func factRules(items []string, source writesReply) []writesRule {
	return []writesRule{{sqlFactQueue, alwaysReply(uuidRowsReply(items...))}, {sqlFactSource, alwaysReply(source)}}
}

// newFactExtractorFor returns an extractor whose LLM answers with facts. onEmbed
// runs on every embedding request; it may be nil. The prompts go to prompts.
func newFactExtractorFor(t *testing.T, database *writesDB, facts string, onEmbed func(w http.ResponseWriter) bool,
) (*FactExtractor, <-chan string) {
	t.Helper()
	prompts := make(chan string, 16)
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		prompts <- string(body)
		if facts == "" {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":`+strconv.Quote(facts)+`}}]}`)
	}))
	t.Cleanup(llmServer.Close)
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if onEmbed != nil && onEmbed(w) {
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.25,0.5]},{"embedding":[0.75,1]}]}`)
	}))
	t.Cleanup(embedServer.Close)
	return NewFactExtractor(database.pool,
		llm.New(llm.ProviderOpenAI, llmServer.URL, "test", "", 10*time.Second),
		embed.New(embedServer.URL, "test")), prompts
}

func TestExtractBatch_StoresValidFacts(t *testing.T) {
	database := newWritesDB(t, factRules([]string{factItemA}, factSourceRow("Practice report", "Full article text.", "NULL"))...)
	extractor, _ := newFactExtractorFor(t, database, twoFactsAnswer, nil)
	result, err := extractor.ExtractBatch(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 1 || result.FactsExtracted != 2 || result.Errors != 0 {
		t.Errorf("result = %+v, want 1 item with 2 facts", *result)
	}
	stored := database.received(sqlNewFact)
	if len(stored) != 2 {
		t.Fatalf("%d facts stored, want 2: %q", len(stored), stored)
	}
	// Each fact has to keep its own embedding, and the date of the article.
	for i, parts := range [][]string{
		{factItemA, "'Saquon Barkley (PHI) was limited in practice.'", "[0.25,0.5]", "'high'", "injury", "2026-10-04 12:30:00"},
		{factItemA, "'A.J. Brown (PHI) returned to full practice.'", "[0.75,1]", "2026-10-04 12:30:00"},
	} {
		for _, part := range parts {
			if !strings.Contains(stored[i], part) {
				t.Errorf("fact %d has no %s: %s", i, part, stored[i])
			}
		}
	}
	if strings.Contains(stored[1], "certain") {
		t.Errorf("an unknown confidence was stored: %s", stored[1])
	}
}

// TestExtractBatch_CancelBetweenInserts guards the write group: an item with one
// fact is never selected again, so the second fact would be lost for good.
func TestExtractBatch_CancelBetweenInserts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rules := append(factRules([]string{factItemA, factItemB}, factSourceRow("T", "Full article text.", "NULL")),
		writesRule{sqlNewFact, func(string) writesReply { cancel(); return writesReply{} }})
	database := newWritesDB(t, rules...)
	extractor, prompts := newFactExtractorFor(t, database, twoFactsAnswer, nil)
	result, err := extractor.ExtractBatch(ctx, 5)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if n := len(database.received(sqlNewFact, factItemA)); n != 2 {
		t.Errorf("%d facts of the item stored, want both", n)
	}
	if result.Processed != 1 || result.FactsExtracted != 2 || result.Errors != 0 {
		t.Errorf("result = %+v, want the first item finished and the second not begun", *result)
	}
	if n := len(prompts); n != 1 {
		t.Errorf("%d LLM requests, want none for the item after the cancellation", n-1)
	}
}

func TestExtractBatch_CancelBeforeInserts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	database := newWritesDB(t, factRules([]string{factItemA}, factSourceRow("T", "Full article text.", "NULL"))...)
	extractor, _ := newFactExtractorFor(t, database, twoFactsAnswer, func(http.ResponseWriter) bool { cancel(); return false })
	if _, err := extractor.ExtractBatch(ctx, 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if stored := database.received(sqlNewFact); len(stored) != 0 {
		t.Errorf("facts stored after the job was canceled: %q", stored)
	}
}

func TestExtractBatch_CountsFailures(t *testing.T) {
	failEmbedding := func(w http.ResponseWriter) bool {
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		http.Error(w, "down", http.StatusBadGateway)
		return true
	}
	source := factSourceRow("T", "Full article text.", "NULL")
	for name, tc := range map[string]struct {
		facts   string
		source  writesReply
		onEmbed func(http.ResponseWriter) bool
	}{
		"item unreadable": {twoFactsAnswer, writesReply{fails: true}, nil},
		"LLM fails":       {"", source, nil},
		"embeddings fail": {twoFactsAnswer, source, failEmbedding},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWritesDB(t, factRules([]string{factItemA, factItemB}, tc.source)...)
			extractor, _ := newFactExtractorFor(t, database, tc.facts, tc.onEmbed)
			result, err := extractor.ExtractBatch(t.Context(), 5)
			if err == nil {
				t.Error("a run without any success was not reported")
			}
			if result.Errors != 2 || result.Processed != 0 {
				t.Errorf("result = %+v, want both items counted as errors", *result)
			}
			if stored := database.received(sqlNewFact); len(stored) != 0 {
				t.Errorf("stored %q", stored)
			}
		})
	}
}

// A fact that the database refuses must not take the others with it.
func TestExtractBatch_GoesOnAfterFailedInsert(t *testing.T) {
	var inserts atomic.Int32
	rules := append(factRules([]string{factItemA}, factSourceRow("T", "Full article text.", "NULL")),
		writesRule{sqlNewFact, func(string) writesReply { return writesReply{fails: inserts.Add(1) == 1} }})
	database := newWritesDB(t, rules...)
	extractor, _ := newFactExtractorFor(t, database, twoFactsAnswer, nil)
	result, err := extractor.ExtractBatch(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if result.FactsExtracted != 1 || inserts.Load() != 2 {
		t.Errorf("result = %+v after %d inserts, want 1 fact of 2", *result, inserts.Load())
	}
}

// TestExtractBatch_ChoosesText checks which text of an item the LLM gets.
func TestExtractBatch_ChoosesText(t *testing.T) {
	long := strings.Repeat("x", maxBodyChars) + "TAIL"
	for name, tc := range map[string]struct {
		source      writesReply
		want, avoid string
	}{
		"article":    {factSourceRow("The title", "The article", "The summary"), "The article", "The summary"},
		"summary":    {factSourceRow("The title", "", "The summary"), "The summary", "no such text"},
		"title only": {factSourceRow("The title", "NULL", "NULL"), "The title", "no such text"},
		"long":       {factSourceRow("T", long, "NULL"), long[:maxBodyChars], "TAIL"},
		"nothing":    {factSourceRow("NULL", " ", "NULL"), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWritesDB(t, factRules([]string{factItemA}, tc.source)...)
			extractor, prompts := newFactExtractorFor(t, database, `[]`, nil)
			result, err := extractor.ExtractBatch(t.Context(), 5)
			if err != nil {
				t.Fatal(err)
			}
			if result.Processed != 1 || result.Errors != 0 || result.FactsExtracted != 0 {
				t.Errorf("result = %+v, want the item processed without facts", *result)
			}
			if asked := len(prompts) == 1; asked != (tc.want != "") {
				t.Fatalf("LLM asked = %v", asked)
			}
			if tc.want == "" {
				return
			}
			if prompt := <-prompts; !strings.Contains(prompt, tc.want) || strings.Contains(prompt, tc.avoid) {
				t.Errorf("wrong text in the prompt")
			}
		})
	}
}
