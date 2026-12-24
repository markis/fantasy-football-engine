package pipeline

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	enrichFindMatch  = "SELECT id FROM news_item WHERE quality_score IS NULL"
	enrichLoadMatch  = "FROM news_item ni JOIN source s"
	enrichStoreMatch = "SET is_relevant ="
)

func enrichSource(title, summary, content any) scriptedAnswer {
	return scriptedAnswer{
		oids: []uint32{
			pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID,
		},
		rows: [][]any{{title, summary, content, nil, scriptedID(90), "Feed", nil}},
	}
}

func TestEnrichBatch_StoresClassification(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(enrichFindMatch, scriptedIDs(1, 2, 3, 4)),
		scriptedRule{enrichLoadMatch, func(sql string) scriptedAnswer {
			switch {
			case strings.Contains(sql, scriptedID(1).String()):
				return enrichSource("Relevant news", "S", strings.Repeat("The Bills punted. ", 20))
			case strings.Contains(sql, scriptedID(2).String()):
				return enrichSource("Stadium news", "The Jets get a new roof on the stadium, the owner says.", nil)
			case strings.Contains(sql, scriptedID(3).String()):
				return enrichSource("LLM outage", "S", "B")
			default:
				return scriptedFailed
			}
		}},
		onSQL(enrichStoreMatch, scriptedOK),
	)
	client, _ := newScriptedLLM(t, func(prompt string) string {
		switch {
		case strings.Contains(prompt, "Relevant news"):
			return " yes, it is."
		case strings.Contains(prompt, "Stadium news"):
			return "NO"
		default:
			return ""
		}
	})
	got, err := NewEnricher(pool, client, 3).EnrichBatch(t.Context(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EnrichResult{Enriched: 2, FantasyRelevant: 1, NotRelevant: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	script.wantCount(t, 1, enrichFindMatch, "LIMIT '8'")
	// An item that could not be classified keeps quality_score NULL, so it stays queued.
	script.wantCount(t, 2, enrichStoreMatch)
	script.wantCount(t, 1, enrichStoreMatch, "is_relevant = 't'", "Buffalo Bills", "quality_score = '0.5'", scriptedID(1).String())
	// Without a body, the summary gives the entities and the quality.
	script.wantCount(t, 1, enrichStoreMatch, "is_relevant = 'f'", "New York Jets", "quality_score = '0.3'", scriptedID(2).String())
}

func TestEnrichBatch_FailedStoreIsNotCounted(t *testing.T) {
	pool, _ := newScriptedDB(
		t,
		onSQL(enrichFindMatch, scriptedIDs(1)),
		onSQL(enrichLoadMatch, enrichSource("Bills news", nil, nil)),
		onSQL(enrichStoreMatch, scriptedFailed),
	)
	client, _ := newScriptedLLM(t, func(string) string { return "YES" })
	// A concurrency of 0 would block forever if it were used as it is.
	got, err := NewEnricher(pool, client, 0).EnrichBatch(t.Context(), 5)
	if err == nil {
		t.Error("the failure of the only item was not reported")
	}
	if want := (EnrichResult{Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
}

func TestEnrichBatch_QueryFailure(t *testing.T) {
	broken := scriptedIDs(1)
	broken.fails = true
	pool, _ := newScriptedDB(t, onSQL(enrichFindMatch, broken))
	client, chat := newScriptedLLM(t, func(string) string { return "YES" })
	if got, err := NewEnricher(pool, client, 1).EnrichBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	if prompts := chat.received(); len(prompts) != 0 {
		t.Errorf("the LLM was asked %d times after a failed query", len(prompts))
	}
}

// The scan limits must cut between runes, and leave out what comes after them.
func TestEnrich_LongTextIsCut(t *testing.T) {
	long := strings.Repeat("ä", maxEntityScanChars) + " Bills injury"
	if got := extractEntities(long, ""); len(got) != 0 {
		t.Errorf("entities after the limit: %q", got)
	}
	if got := extractTopics(long, ""); len(got) != 0 {
		t.Errorf("topics after the limit: %q", got)
	}
	client, chat := newScriptedLLM(t, func(string) string { return "NO" })
	relevant, err := NewEnricher(nil, client, 1).classifyRelevance(t.Context(), "Title", "a"+strings.Repeat("ä", 600)+"END")
	if err != nil || relevant {
		t.Errorf("got %v with error %v, want not relevant", relevant, err)
	}
	if prompt := chat.received()[0]; strings.Contains(prompt, "END") || strings.ContainsRune(prompt, '\uFFFD') {
		t.Errorf("summary was not cut cleanly: %q", prompt)
	}
}
