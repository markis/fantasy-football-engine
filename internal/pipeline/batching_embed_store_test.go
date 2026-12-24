package pipeline

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// newBatchingChunkTable returns a database whose chunks without an embedding have the
// given texts, and the ids of those chunks. It rejects storing the embedding of
// the chunk with the text rejected.
func newBatchingChunkTable(t *testing.T, texts []string, rejected string) (*batchingWireDB, []string) {
	t.Helper()
	ids := make([]string, len(texts))
	rows := make([][]string, len(texts))
	rejectedID := ""
	for i, text := range texts {
		ids[i] = uuid.NewString()
		rows[i] = []string{ids[i], text}
		if text == rejected {
			rejectedID = ids[i]
		}
	}
	wire := newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		switch {
		case strings.Contains(s.sql, "FROM news_chunk"):
			return batchingWireReply{types: []uint32{pgtype.UUIDOID, pgtype.TextOID}, rows: rows}
		case strings.Contains(s.sql, "UPDATE news_chunk") && s.args[1] == rejectedID:
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})
	return wire, ids
}

func batchingNumberTexts(n int) []string {
	texts := make([]string, n)
	for i := range texts {
		texts[i] = strconv.Itoa(i)
	}
	return texts
}

// batchingCheckStoredEmbeddings asserts that the chunks, except the skipped ones, are
// stored once and with their own vector, which the embedding stub derives from
// the chunk's text.
func batchingCheckStoredEmbeddings(t *testing.T, wire *batchingWireDB, ids, texts []string, skipped ...string) {
	t.Helper()
	stored := make(map[string][]string)
	for _, s := range wire.applied("UPDATE news_chunk") {
		stored[s.args[1]] = append(stored[s.args[1]], s.args[0])
	}
	for i, id := range ids {
		want := fmt.Sprintf("[[%s]]", texts[i])
		for _, text := range skipped {
			if texts[i] == text {
				want = "[]"
			}
		}
		if got := fmt.Sprint(stored[id]); got != want {
			t.Errorf("chunk %q is stored with the vectors %s, want %s", texts[i], got, want)
		}
	}
}

func TestBatchingEmbedChunkBatchStoresAllInBatches(t *testing.T) {
	texts := batchingNumberTexts(10)
	wire, ids := newBatchingChunkTable(t, texts, "")
	client, requests := newEmbedStub(t)

	got, err := NewEmbedder(wire.pool, client, 4, 2).EmbedChunkBatch(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EmbedResult{Embedded: 10, Total: 10, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	if n := requests.Load(); n != 3 {
		t.Errorf("sent %d embedding requests, want 3 for 10 chunks in batches of 4", n)
	}
	if args := wire.statements("FROM news_chunk")[0].args; len(args) != 1 || args[0] != "50" {
		t.Errorf("chunk query arguments = %v, want the limit 50", args)
	}
	trips := make(map[int]bool)
	for _, s := range wire.statements("UPDATE news_chunk") {
		trips[s.roundTrip] = true
	}
	if len(trips) != 3 {
		t.Errorf("stored the vectors in %d round trips, want 3", len(trips))
	}
	batchingCheckStoredEmbeddings(t, wire, ids, texts)
}

func TestBatchingEmbedChunkBatchRejectedUpdateOnlyLosesItself(t *testing.T) {
	texts := batchingNumberTexts(6)
	wire, ids := newBatchingChunkTable(t, texts, "2")
	client, _ := newEmbedStub(t)

	got, err := NewEmbedder(wire.pool, client, 6, 1).EmbedChunkBatch(context.Background(), 6)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EmbedResult{Embedded: 5, Errors: 1, Total: 6, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	batchingCheckStoredEmbeddings(t, wire, ids, texts, "2")
}

// An embedding server failure and a rejected update are both counted, and
// neither costs the other chunks of the batch their embedding.
func TestBatchingEmbedChunkBatchCountsBothKindsOfFailure(t *testing.T) {
	texts := []string{"0", "bad", "2", "3"}
	wire, ids := newBatchingChunkTable(t, texts, "3")
	client, _ := newEmbedStub(t)

	got, err := NewEmbedder(wire.pool, client, 4, 1).EmbedChunkBatch(context.Background(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EmbedResult{Embedded: 2, Errors: 2, Total: 4, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	batchingCheckStoredEmbeddings(t, wire, ids, texts, "bad", "3")
}

func TestBatchingEmbedChunkBatchStoresNothingWhenServerIsDown(t *testing.T) {
	wire, _ := newBatchingChunkTable(t, []string{"bad"}, "")
	client, _ := newEmbedStub(t)

	got, err := NewEmbedder(wire.pool, client, 4, 1).EmbedChunkBatch(context.Background(), 4)
	if err == nil {
		t.Error("the outage was not reported")
	}
	if want := (EmbedResult{Errors: 1, Total: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	if n := len(wire.statements("UPDATE news_chunk")); n != 0 {
		t.Errorf("sent %d updates without a vector", n)
	}
}

func TestBatchingEmbedChunkBatchWithoutChunksSendsNoRequest(t *testing.T) {
	wire, _ := newBatchingChunkTable(t, nil, "")
	client, requests := newEmbedStub(t)

	got, err := NewEmbedder(wire.pool, client, 4, 1).EmbedChunkBatch(context.Background(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if want := (EmbedResult{Status: "ok"}); *got != want || requests.Load() != 0 {
		t.Errorf("result = %+v after %d requests, want %+v and none", *got, requests.Load(), want)
	}
}

func TestBatchingEmbedChunkBatchReportsFailedQuery(t *testing.T) {
	wire, _ := newBatchingChunkTable(t, nil, "")
	client, _ := newEmbedStub(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := NewEmbedder(wire.pool, client, 4, 1).EmbedChunkBatch(ctx, 4); err == nil {
		t.Fatalf("result = %+v without an error, want the canceled context reported", got)
	}
}
