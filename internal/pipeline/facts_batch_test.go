package pipeline

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	factsFindMatch   = "SELECT ni.id FROM news_item ni"
	factsLoadMatch   = "SELECT title, content_text, summary_short, published_at, created_at"
	factsInsertMatch = "INSERT INTO fact"
	factsMarkMatch   = "SET facts_extracted_at = now()"

	twoFacts = `[{"fact":"Josh Allen (BUF) was limited in practice.","confidence":"high","entities":["Josh Allen"],"topics":["injury"]},
		{"fact":"James Cook (BUF) signed an extension.","confidence":"certain"}, {"fact":"too short"}]`
)

func factsItem(title, content, summary any, age time.Duration) scriptedAnswer {
	const layout = "2006-01-02 15:04:05Z07:00"
	return scriptedAnswer{
		oids: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID},
		rows: [][]any{{title, content, summary, "2026-10-04 17:00:00Z", time.Now().UTC().Add(-age).Format(layout)}},
	}
}

func oneVectorEach(inputs int) int { return inputs }

func TestFactsBatch_StoresFacts(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(factsFindMatch, scriptedIDs(1)),
		onSQL(factsLoadMatch, factsItem("Bills notes", "Body of the article.", "Summary", time.Hour)),
		onSQL(factsInsertMatch, scriptedOK),
		onSQL(factsMarkMatch, scriptedOK),
	)
	client, chat := newScriptedLLM(t, func(string) string { return twoFacts })
	got, err := NewFactExtractor(pool, client, newScriptedEmbedder(t, oneVectorEach)).ExtractBatch(t.Context(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if want := (FactsResult{Processed: 1, FactsExtracted: 2, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	if prompt := chat.received()[0]; !strings.Contains(prompt, "Bills notes") || !strings.Contains(prompt, "Body of the article.") {
		t.Errorf("prompt lacks the article: %q", prompt)
	}
	script.wantCount(t, 1, factsFindMatch, "LIMIT '4'")
	script.wantCount(t, 2, factsInsertMatch)
	// Each fact goes with its own vector, and the article date.
	script.wantCount(t, 1, factsInsertMatch, "limited in practice", "Josh Allen", "injury", "'high'", "'[1,0.5]'", "2026-10-04 17:00:00")
	script.wantCount(t, 1, factsInsertMatch, "signed an extension", "'{}' , '{}'", "null", "'[2,0.5]'", "2026-10-04 17:00:00")
	script.wantCount(t, 1, factsMarkMatch, scriptedID(1).String())
}

// facts_extracted_at takes an item out of the queue for good, so it may only be
// set when another try would not give more.
func TestFactsBatch_MarksOnlyFinishedItems(t *testing.T) {
	recent, old := time.Hour, factsRetryWindow+time.Hour
	for name, tc := range map[string]struct {
		item    scriptedAnswer
		answer  string
		vectors func(int) int
		insert  func(sql string) scriptedAnswer
		marked  int
		want    FactsResult
	}{
		"no facts in the article": {
			item: factsItem("T", "Body", nil, recent), answer: "There are no actionable facts here.",
			marked: 1, want: FactsResult{Processed: 1},
		},
		"only unusable facts": {
			item: factsItem("T", "Body", nil, recent), answer: `[{"fact":"short"}]`,
			marked: 1, want: FactsResult{Processed: 1},
		},
		"no text at all": {
			item: factsItem(" ", nil, nil, recent), marked: 1, want: FactsResult{Processed: 1},
		},
		"LLM outage":           {item: factsItem("T", "Body", nil, old), want: FactsResult{Errors: 1}},
		"bad answer, new item": {item: factsItem("T", "Body", nil, recent), answer: `[{"fact":`, want: FactsResult{Errors: 1}},
		"bad answer, old item": {item: factsItem("T", "Body", nil, old), answer: `[{"fact":`, marked: 1, want: FactsResult{Errors: 1}},
		"item cannot be read":  {item: scriptedFailed, want: FactsResult{Errors: 1}},
		"embedding outage": {
			item: factsItem("T", "Body", nil, old), answer: twoFacts,
			vectors: func(int) int { return -1 }, want: FactsResult{Errors: 1},
		},
		"a vector is missing": {
			item: factsItem("T", "Body", nil, old), answer: twoFacts,
			vectors: func(n int) int { return n - 1 }, want: FactsResult{Errors: 1},
		},
		"no fact can be stored": {
			item: factsItem("T", "Body", nil, old), answer: twoFacts,
			insert: func(string) scriptedAnswer { return scriptedFailed }, want: FactsResult{Errors: 1},
		},
		"one fact can be stored": {
			item: factsItem("T", "Body", nil, recent), answer: twoFacts,
			insert: func(sql string) scriptedAnswer {
				return scriptedAnswer{fails: strings.Contains(sql, "limited in practice")}
			},
			marked: 1, want: FactsResult{Processed: 1, FactsExtracted: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.vectors == nil {
				tc.vectors = oneVectorEach
			}
			if tc.insert == nil {
				tc.insert = func(string) scriptedAnswer { return scriptedOK }
			}
			pool, script := newScriptedDB(
				t,
				onSQL(factsFindMatch, scriptedIDs(1)),
				onSQL(factsLoadMatch, tc.item),
				scriptedRule{factsInsertMatch, tc.insert},
				onSQL(factsMarkMatch, scriptedOK),
			)
			client, _ := newScriptedLLM(t, func(string) string { return tc.answer })
			got, err := NewFactExtractor(pool, client, newScriptedEmbedder(t, tc.vectors)).ExtractBatch(t.Context(), 5)
			if wantErr := tc.want.Errors > 0 && !strings.HasPrefix(name, "bad answer"); (err != nil) != wantErr {
				t.Fatalf("error = %v, want one: %v", err, wantErr)
			}
			tc.want.Status = "ok"
			if *got != tc.want {
				t.Errorf("result = %+v, want %+v", *got, tc.want)
			}
			script.wantCount(t, tc.marked, factsMarkMatch)
		})
	}
}

func TestFactsSource_TextFallbacks(t *testing.T) {
	for name, tc := range map[string]struct {
		item scriptedAnswer
		want string
	}{
		"body":    {factsItem("Title", "Body", "Summary", 0), "Body"},
		"summary": {factsItem("Title", nil, "Summary", 0), "Summary"},
		"title":   {factsItem("Title", "", nil, 0), "Title"},
		"cut":     {factsItem("Title", "a"+strings.Repeat("ä", maxBodyChars), nil, 0), "a" + strings.Repeat("ä", (maxBodyChars-1)/2)},
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := newScriptedDB(t, onSQL(factsLoadMatch, tc.item))
			got, err := NewFactExtractor(pool, nil, nil).loadFactSource(t.Context(), scriptedID(1))
			if err != nil {
				t.Fatal(err)
			}
			if got.body != tc.want {
				t.Errorf("body = %.40q (%d bytes), want %.40q (%d bytes)", got.body, len(got.body), tc.want, len(tc.want))
			}
		})
	}
}

func TestFactsBatch_QueryFailure(t *testing.T) {
	broken := scriptedIDs(1)
	broken.fails = true
	pool, script := newScriptedDB(t, onSQL(factsFindMatch, broken))
	if got, err := NewFactExtractor(pool, nil, nil).ExtractBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, factsLoadMatch)
}
