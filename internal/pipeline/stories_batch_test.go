package pipeline

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	storyFindMatch  = "SELECT id FROM news_item WHERE news_story IS NULL"
	storyLoadMatch  = "SELECT title, summary_short, content_text"
	storyFactsMatch = "SELECT fact_text FROM fact"
	storyStoreMatch = "SET news_story ="
	storySkipMatch  = "SET news_story_generated_at = now(), news_story_model ="

	usableStory = "Josh Allen was limited in practice, so Bills managers should watch the final injury report."
	noFactsLine = "- (no atomic facts extracted)"
)

func storyFacts(facts ...any) scriptedAnswer {
	answer := scriptedAnswer{oids: []uint32{pgtype.TextOID}}
	for _, fact := range facts {
		answer.rows = append(answer.rows, []any{fact})
	}
	return answer
}

func TestStoryBatch_RecordsOutcome(t *testing.T) {
	article := scriptedTexts("Bills notes", "Allen was limited.", "The body.")
	for name, tc := range map[string]struct {
		item    scriptedAnswer
		facts   scriptedAnswer
		answer  string
		store   scriptedAnswer
		stored  int
		skipped string
		prompt  []string // what the prompt contains; nil when the LLM must not be asked
		want    StoryResult
	}{
		"story": {
			item: article, facts: storyFacts("Allen was limited.", strings.Repeat("y", maxFactChars+1)), answer: `"` + usableStory + `"`,
			stored: 1, prompt: []string{"Bills notes", "The body.", "- Allen was limited.\n- " + strings.Repeat("y", maxFactChars-1) + "…\n"},
			want: StoryResult{Processed: 1, StoriesGenerated: 1},
		},
		"no facts": {
			item: scriptedTexts(nil, nil, "The body."), facts: storyFacts(), answer: usableStory,
			stored: 1, prompt: []string{"(untitled)", "(no summary)", noFactsLine}, want: StoryResult{Processed: 1, StoriesGenerated: 1},
		},
		"nothing to write about": {
			item: scriptedTexts("Title", " ", nil), skipped: "'skipped:empty'", want: StoryResult{Processed: 1},
		},
		"model finds nothing": {
			item: article, facts: storyFacts(), answer: "NONE",
			skipped: "'skipped:nothing'", prompt: []string{}, want: StoryResult{Processed: 1},
		},
		"unusable answer": {
			item: article, facts: storyFacts(), answer: "No story.",
			skipped: "'skipped:invalid'", prompt: []string{}, want: StoryResult{Errors: 1},
		},
		"LLM outage": {
			item: article, facts: storyFacts(), prompt: []string{}, want: StoryResult{Errors: 1},
		},
		"store fails": {
			item: article, facts: storyFacts(), answer: usableStory, store: scriptedFailed,
			stored: 1, prompt: []string{}, want: StoryResult{Errors: 1},
		},
		"item cannot be read": {item: scriptedFailed, want: StoryResult{Errors: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(
				t,
				onSQL(storyFindMatch, scriptedIDs(1)),
				onSQL(storyLoadMatch, tc.item),
				onSQL(storyFactsMatch, tc.facts),
				onSQL(storyStoreMatch, tc.store),
				onSQL(storySkipMatch, scriptedOK),
			)
			client, chat := newScriptedLLM(t, func(string) string { return tc.answer })
			got, err := NewStoryGenerator(pool, client).GenerateBatch(t.Context(), 3)
			if wantErr := tc.want.Errors > 0 && name != "unusable answer"; (err != nil) != wantErr {
				t.Fatalf("error = %v, want one: %v", err, wantErr)
			}
			tc.want.Candidates, tc.want.Status = 1, "ok"
			if *got != tc.want {
				t.Errorf("result = %+v, want %+v", *got, tc.want)
			}
			script.wantCount(t, 1, storyFindMatch, "LIMIT '3'")
			script.wantCount(t, tc.stored, storyStoreMatch, "'"+usableStory+"'", "'agentgateway:test-model'", scriptedID(1).String())
			// Nothing is recorded after an outage, so that the item is tried again.
			if tc.skipped == "" {
				script.wantCount(t, 0, storySkipMatch)
			} else {
				script.wantCount(t, 1, storySkipMatch, tc.skipped, scriptedID(1).String())
			}
			prompts := chat.received()
			if tc.prompt == nil {
				if len(prompts) != 0 {
					t.Errorf("the LLM was asked: %q", prompts)
				}
				return
			}
			if len(prompts) != 1 {
				t.Fatalf("the LLM was asked %d times, want once", len(prompts))
			}
			for _, part := range tc.prompt {
				if !strings.Contains(prompts[0], part) {
					t.Errorf("prompt lacks %q: %q", part, prompts[0])
				}
			}
		})
	}
}

func TestFoundNothing(t *testing.T) {
	for answer, want := range map[string]bool{
		"NONE":                 true,
		" None.\n":             true,
		"```\nNONE\n```":       true,
		"NONE - betting picks": true,
		"No verifiable facts were provided, so no blurb can be written.":                     true,
		"The article body and atomic facts are both empty, leaving no details to summarize.": true,
		"None of the Bills receivers practiced, so managers should look elsewhere.":          false,
		usableStory: false,
		"":          false,
	} {
		if got := foundNothing(answer); got != want {
			t.Errorf("foundNothing(%q) = %v, want %v", answer, got, want)
		}
	}
}

func TestStoryBatch_QueryFailure(t *testing.T) {
	broken := scriptedIDs(1)
	broken.fails = true
	pool, script := newScriptedDB(t, onSQL(storyFindMatch, broken))
	if got, err := NewStoryGenerator(pool, nil).GenerateBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, storyLoadMatch)
}

func TestStoryTruncate_SmallLimits(t *testing.T) {
	for limit, want := range map[int]string{-1: "", 0: "", 1: "…", 2: "a…", 3: "a b"} {
		if got := truncate(" a \n b ", limit); got != want {
			t.Errorf("limit %d: got %q, want %q", limit, got, want)
		}
	}
}
