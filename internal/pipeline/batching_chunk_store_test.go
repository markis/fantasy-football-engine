package pipeline

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// batchingChunkCandidates answers ChunkBatch's queries for the ids of the items to
// chunk and for one item, and reports whether s is one of them. Each row is id, title,
// content_html, content_text and content_hash.
func batchingChunkCandidates(s *batchingWireStmt, rows ...[]string) (batchingWireReply, bool) {
	switch {
	case strings.Contains(s.sql, "FROM news_item ni"):
		reply := batchingWireReply{types: []uint32{pgtype.UUIDOID}}
		for _, row := range rows {
			reply.rows = append(reply.rows, row[:1])
		}
		return reply, true
	case strings.Contains(s.sql, "SELECT title, content_html"):
		reply := batchingWireReply{types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID}}
		for _, row := range rows {
			if row[0] == s.args[0] {
				reply.rows = append(reply.rows, row[1:])
			}
		}
		return reply, true
	}
	return batchingWireReply{}, false
}

// batchingLongArticle returns the HTML of an article with n sections.
func batchingLongArticle(n int) string {
	var sb strings.Builder
	for i := range n {
		sb.WriteString("<h2>Section " + strconv.Itoa(i) + "</h2><p>Body of section " + strconv.Itoa(i) + ".</p>")
	}
	return sb.String()
}

func TestBatchingChunkBatchStoresEverySectionInBatches(t *testing.T) {
	const sections = chunkInsertBatchSize + 1
	id := uuid.NewString()
	wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		reply, _ := batchingChunkCandidates(&s, []string{id, "Week 1 Notes", batchingLongArticle(sections), batchingWireNull, "hash-1"})
		return reply
	})

	got, err := NewChunker(wire.pool).ChunkBatch(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if want := (ChunkResult{ItemsChecked: 1, ChunksCreated: sections, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	if limit := wire.statements("FROM news_item ni")[0].args; len(limit) != 1 || limit[0] != "7" {
		t.Errorf("candidate query arguments = %v, want the limit 7", limit)
	}

	inserts := wire.applied("INSERT INTO news_chunk")
	if len(inserts) != sections {
		t.Fatalf("stored %d chunks, want %d", len(inserts), sections)
	}
	perTrip := make(map[int]int)
	for i, s := range inserts {
		perTrip[s.roundTrip]++
		n := strconv.Itoa(i)
		if s.args[0] != id || s.args[1] != n || s.args[2] != "Section "+n || !strings.Contains(s.args[3], "Body of section "+n+".") {
			t.Fatalf("chunk %d stored with the arguments %q", i, s.args)
		}
	}
	if len(perTrip) != 2 || perTrip[inserts[0].roundTrip] != chunkInsertBatchSize {
		t.Errorf("round trips = %v, want one of %d chunks and one with the rest", perTrip, chunkInsertBatchSize)
	}
}

// The old chunks go, the new ones arrive and the item is marked as chunked in a
// single transaction.
func TestBatchingChunkBatchReplacesChunksInOneTransaction(t *testing.T) {
	id := uuid.NewString()
	wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		reply, _ := batchingChunkCandidates(&s, []string{id, "Title", batchingLongArticle(1), batchingWireNull, "hash-1"})
		return reply
	})
	if _, err := NewChunker(wire.pool).ChunkBatch(context.Background(), 1); err != nil {
		t.Fatal(err)
	}

	want := []struct {
		sql  string
		args []string
	}{
		{"begin", nil},
		{"DELETE FROM news_chunk", []string{id}},
		{"INSERT INTO news_chunk", nil},
		{"UPDATE news_item SET chunked_content_hash", []string{"hash-1", id}},
		{"commit", nil},
	}
	got := wire.statements("")
	got = got[len(got)-len(want):]
	for i, w := range want {
		if !strings.Contains(got[i].sql, w.sql) {
			t.Errorf("statement %d = %q, want %q", i, got[i].sql, w.sql)
		}
		if got[i].inTx != (i > 0) {
			t.Errorf("%s: sent in a transaction = %v", w.sql, got[i].inTx)
		}
		if w.args != nil && strings.Join(got[i].args, ",") != strings.Join(w.args, ",") {
			t.Errorf("%s: arguments = %q, want %q", w.sql, got[i].args, w.args)
		}
	}
}

func TestBatchingChunkBatchFallsBackToContentText(t *testing.T) {
	id := uuid.NewString()
	wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		reply, _ := batchingChunkCandidates(&s, []string{id, "Title", "<div></div>", "Plain body.", "hash-1"})
		return reply
	})
	got, err := NewChunker(wire.pool).ChunkBatch(context.Background(), 1)
	if err != nil || got.ChunksCreated != 1 {
		t.Fatalf("result = %+v, %v, want one chunk", got, err)
	}
	if text := wire.applied("INSERT INTO news_chunk")[0].args[3]; text != "Title Plain body." {
		t.Errorf("chunk text = %q, want the title and the plain text", text)
	}
}

// A failure at any step rolls the item back, so its old chunks stay and it is
// picked up again. The other items are not affected.
func TestBatchingChunkBatchRollsBackFailedItem(t *testing.T) {
	for _, step := range []string{
		"DELETE FROM news_chunk", "INSERT INTO news_chunk", "UPDATE news_item SET chunked_content_hash", "commit",
	} {
		t.Run(step, func(t *testing.T) {
			bad, good := uuid.NewString(), uuid.NewString()
			begun := 0
			wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
				if reply, ok := batchingChunkCandidates(&s,
					[]string{bad, "Bad", batchingLongArticle(3), batchingWireNull, "hash-1"},
					[]string{good, "Good", batchingLongArticle(2), batchingWireNull, "hash-2"},
				); ok {
					return reply
				}
				switch {
				case s.sql == "begin":
					begun++
				case strings.Contains(s.sql, step) && begun == 1:
					return batchingWireReply{fail: "rejected"}
				}
				return batchingWireReply{}
			})

			got, err := NewChunker(wire.pool).ChunkBatch(context.Background(), 2)
			if err != nil {
				t.Fatal(err)
			}
			if want := (ChunkResult{ItemsChecked: 1, ChunksCreated: 2, Errors: 1, Status: "ok"}); *got != want {
				t.Errorf("result = %+v, want %+v", *got, want)
			}
			if n := len(wire.applied("commit")); n != 1 {
				t.Errorf("%d transactions committed, want only the good item's", n)
			}
			if n := len(wire.statements("rollback")); step != "commit" && n != 1 {
				t.Errorf("%d transactions rolled back, want the bad item's", n)
			}
		})
	}
}

func TestBatchingChunkBatchReportsFailedQuery(t *testing.T) {
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := NewChunker(wire.pool).ChunkBatch(ctx, 1); err == nil {
		t.Fatalf("result = %+v without an error, want the canceled context reported", got)
	}
}
