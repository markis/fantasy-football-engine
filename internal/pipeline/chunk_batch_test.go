package pipeline

import (
	"slices"
	"strings"
	"testing"
)

const (
	chunkFindMatch   = "SELECT ni.id FROM news_item ni"
	chunkLoadMatch   = "SELECT title, content_html, content_text, content_hash"
	chunkDeleteMatch = "DELETE FROM news_chunk"
	chunkInsertMatch = "INSERT INTO news_chunk"
	chunkDoneMatch   = "SET chunked_content_hash ="
)

func TestChunkBatch_ReplacesChunksInOneTransaction(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(chunkFindMatch, scriptedIDs(1)),
		onSQL(chunkLoadMatch, scriptedTexts("Week 5", "<p>Intro.</p><h2>Injuries</h2><p>Allen; out.</p>", "ignored", "hash-1")),
		onSQL(chunkDeleteMatch, scriptedOK),
		onSQL(chunkInsertMatch, scriptedOK),
		onSQL(chunkDoneMatch, scriptedOK),
	)
	got, err := NewChunker(pool).ChunkBatch(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if want := (ChunkResult{ItemsChecked: 1, ChunksCreated: 2, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	script.wantCount(t, 1, chunkFindMatch, "LIMIT '7'")
	id := "'" + scriptedID(1).String() + "'"
	order := script.find("")[2:]
	for i, want := range [][]string{
		{"begin"},
		{chunkDeleteMatch, id},
		{chunkInsertMatch, id + " , '0' , '' , 'Week 5 Intro.'"},
		{chunkInsertMatch, id + " , '1' , 'Injuries' , 'Week 5 > Injuries Allen; out.'"},
		{chunkDoneMatch, "'hash-1'", id},
		{"commit"},
	} {
		if i >= len(order) || slices.ContainsFunc(want, func(part string) bool { return !strings.Contains(order[i], part) }) {
			t.Fatalf("statement %d of %q does not contain %q", i, order, want)
		}
	}
}

// An item without usable text must be recorded too, or it comes back in every
// batch and takes the place of others.
func TestChunkBatch_RecordsItemWithoutChunks(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(chunkFindMatch, scriptedIDs(1)),
		onSQL(chunkLoadMatch, scriptedTexts(nil, "<div></div>", nil, "hash-1")),
		onSQL(chunkDeleteMatch, scriptedOK),
		onSQL(chunkDoneMatch, scriptedOK),
	)
	got, err := NewChunker(pool).ChunkBatch(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := (ChunkResult{ItemsChecked: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	script.wantCount(t, 1, chunkDoneMatch, "'hash-1'")
	script.wantCount(t, 1, "commit")
}

func TestChunkBatch_FailedItemIsRolledBackAndSkipped(t *testing.T) {
	for name, failing := range map[string]string{
		"load": chunkLoadMatch, "delete": chunkDeleteMatch, "insert": chunkInsertMatch, "record": chunkDoneMatch,
	} {
		t.Run(name, func(t *testing.T) {
			// Only the first statement of the kind fails, which is the one for item 1.
			failed := false
			failOnce := scriptedRule{failing, func(string) scriptedAnswer {
				if failed {
					if failing == chunkLoadMatch {
						return scriptedTexts("Title", nil, "Body text.", "hash")
					}
					return scriptedOK
				}
				failed = true
				return scriptedFailed
			}}
			pool, script := newScriptedDB(
				t,
				onSQL(chunkFindMatch, scriptedIDs(1, 2)),
				failOnce,
				onSQL(chunkLoadMatch, scriptedTexts("Title", nil, "Body text.", "hash")),
				onSQL(chunkDeleteMatch, scriptedOK),
				onSQL(chunkInsertMatch, scriptedOK),
				onSQL(chunkDoneMatch, scriptedOK),
			)
			got, err := NewChunker(pool).ChunkBatch(t.Context(), 5)
			if err != nil {
				t.Fatal(err)
			}
			if want := (ChunkResult{ItemsChecked: 1, ChunksCreated: 1, Errors: 1, Status: "ok"}); *got != want {
				t.Errorf("result = %+v, want %+v", *got, want)
			}
			script.wantCount(t, 1, "commit")
			if failing != chunkLoadMatch {
				script.wantCount(t, 1, "rollback")
			}
		})
	}
}

func TestChunkBatch_QueryFailure(t *testing.T) {
	broken := scriptedIDs(1)
	broken.fails = true
	pool, _ := newScriptedDB(t, onSQL(chunkFindMatch, broken))
	if got, err := NewChunker(pool).ChunkBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
}
