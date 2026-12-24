package pipeline

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// batchingDedupFixture is the one unchecked item of a dedup run and what the database
// finds for it.
type batchingDedupFixture struct {
	urlHash, simhash string   // of the item, or batchingWireNull
	exactMatch       bool     // an earlier item has the same URL
	nearSimhashes    []string // of the earlier items in the time window
	chunkVectors     []string // of the item
	distances        []string // to the closest other article, one per chunk vector
}

const (
	batchingDedupExactSQL    = "canonical_url_hash = $2"
	batchingDedupNearSQL     = "simhash IS NOT NULL"
	batchingDedupSemanticSQL = "AS distance"
	batchingDedupMarkSQL     = "UPDATE news_item SET quality_score"
	batchingDedupCreatedAt   = "2026-09-10 12:00:00+00"
)

func (f *batchingDedupFixture) serve(t *testing.T, itemID, sourceID string) *batchingWireDB {
	t.Helper()
	other := uuid.NewString()
	return newBatchingWireDB(t, func(s batchingWireStmt) batchingWireReply {
		switch {
		case strings.Contains(s.sql, "WHERE quality_score IS NULL"):
			return batchingWireReply{
				types: []uint32{
					pgtype.UUIDOID, pgtype.UUIDOID, pgtype.TextOID, pgtype.Int8OID, pgtype.TimestamptzOID, pgtype.TimestamptzOID,
				},
				rows: [][]string{{itemID, sourceID, f.urlHash, f.simhash, batchingDedupCreatedAt, batchingDedupCreatedAt}},
			}
		case strings.Contains(s.sql, "SELECT embedding::text"):
			reply := batchingWireReply{types: []uint32{pgtype.TextOID}}
			for _, vec := range f.chunkVectors {
				reply.rows = append(reply.rows, []string{vec})
			}
			return reply
		case strings.Contains(s.sql, batchingDedupExactSQL):
			reply := batchingWireReply{types: []uint32{pgtype.UUIDOID}}
			if f.exactMatch {
				reply.rows = [][]string{{other}}
			}
			return reply
		case strings.Contains(s.sql, batchingDedupNearSQL):
			reply := batchingWireReply{types: []uint32{pgtype.UUIDOID, pgtype.Int8OID}}
			for _, simhash := range f.nearSimhashes {
				reply.rows = append(reply.rows, []string{other, simhash})
			}
			return reply
		case strings.Contains(s.sql, batchingDedupSemanticSQL):
			reply := batchingWireReply{types: []uint32{pgtype.UUIDOID}}
			for i, vec := range f.chunkVectors {
				if vec == s.args[0] && batchingIsCloser(t, f.distances[i], s.args[6]) {
					reply.rows = [][]string{{other}}
				}
			}
			return reply
		}
		return batchingWireReply{}
	})
}

// batchingIsCloser compares distances the way the query's WHERE clause does.
func batchingIsCloser(t *testing.T, distance, limit string) bool {
	t.Helper()
	if distance == batchingWireNull {
		return false
	}
	got, err := strconv.ParseFloat(distance, 64)
	if err != nil {
		t.Errorf("distance: %v", err)
	}
	maximum, err := strconv.ParseFloat(limit, 64)
	if err != nil {
		t.Errorf("distance limit: %v", err)
	}
	return got < maximum
}

func TestBatchingDedupCheckBatchStages(t *testing.T) {
	const itemSimhash = "0"
	tests := []struct {
		name string
		item batchingDedupFixture
		want DedupResult
		mark string   // quality score that hides the item, "" when it stays
		skip []string // queries of later stages that must not run
	}{
		{
			name: "same URL",
			item: batchingDedupFixture{
				urlHash: "u1", simhash: itemSimhash, exactMatch: true,
				nearSimhashes: []string{"0"}, chunkVectors: []string{"[1]"}, distances: []string{"0"},
			},
			want: DedupResult{ExactDups: 1},
			mark: "= -1 ",
			skip: []string{batchingDedupNearSQL, batchingDedupSemanticSQL},
		},
		{
			name: "simhash three bits apart",
			item: batchingDedupFixture{
				urlHash: "u1", simhash: itemSimhash,
				nearSimhashes: []string{"255", "7"}, chunkVectors: []string{"[1]"}, distances: []string{"0"},
			},
			want: DedupResult{NearDups: 1},
			mark: "= -0.5 ",
			skip: []string{batchingDedupSemanticSQL},
		},
		{
			name: "simhash four bits apart",
			item: batchingDedupFixture{urlHash: "u1", simhash: itemSimhash, nearSimhashes: []string{"15"}},
			want: DedupResult{NewItems: 1},
		},
		{
			name: "half of the chunks close to another source's",
			item: batchingDedupFixture{
				urlHash: batchingWireNull, simhash: batchingWireNull,
				chunkVectors: []string{"[1]", "[2]"}, distances: []string{"0.5", "0.119"},
			},
			want: DedupResult{SemanticDups: 1},
			mark: "= -0.3 ",
			skip: []string{batchingDedupExactSQL, batchingDedupNearSQL},
		},
		{
			name: "chunks at the threshold or without a match",
			item: batchingDedupFixture{
				urlHash: "", simhash: batchingWireNull,
				chunkVectors: []string{"[1]", "[2]"}, distances: []string{"0.12", batchingWireNull},
			},
			want: DedupResult{NewItems: 1},
			skip: []string{batchingDedupExactSQL, batchingDedupNearSQL},
		},
		{
			name: "nothing to compare",
			item: batchingDedupFixture{urlHash: batchingWireNull, simhash: batchingWireNull},
			want: DedupResult{NewItems: 1},
			skip: []string{batchingDedupExactSQL, batchingDedupNearSQL, batchingDedupSemanticSQL},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, source := uuid.NewString(), uuid.NewString()
			wire := tt.item.serve(t, id, source)

			got, err := NewDedupChecker(wire.pool).CheckBatch(context.Background(), 10)
			if err != nil {
				t.Fatal(err)
			}
			tt.want.Checked, tt.want.Status = 1, "ok"
			if *got != tt.want {
				t.Errorf("result = %+v, want %+v", *got, tt.want)
			}

			marks := wire.applied(batchingDedupMarkSQL)
			switch {
			case tt.mark == "" && len(marks) != 0:
				t.Errorf("new item was hidden: %+v", marks)
			case tt.mark != "" && (len(marks) != 1 || !strings.Contains(marks[0].sql, tt.mark) || marks[0].args[0] != id):
				t.Errorf("marks = %+v, want item %s set to %q", marks, id, tt.mark)
			}
			for _, fragment := range tt.skip {
				if n := len(wire.statements(fragment)); n != 0 {
					t.Errorf("ran %d queries with %q, want none", n, fragment)
				}
			}
		})
	}
}

// The near-duplicate search covers the item's own source and the hours before it.
func TestBatchingDedupNearSearchIsBoundToItem(t *testing.T) {
	id, source := uuid.NewString(), uuid.NewString()
	item := batchingDedupFixture{urlHash: batchingWireNull, simhash: "0"}
	wire := item.serve(t, id, source)
	if _, err := NewDedupChecker(wire.pool).CheckBatch(context.Background(), 10); err != nil {
		t.Fatal(err)
	}

	near := wire.statements(batchingDedupNearSQL)
	if len(near) != 1 {
		t.Fatalf("ran %d near-duplicate searches, want 1", len(near))
	}
	args := near[0].args
	if args[0] != source || args[1] != id || !strings.HasPrefix(args[2], "2026-09-10 ") || args[3] != strconv.Itoa(timeWindowHours) {
		t.Errorf("arguments = %q, want the item's source, id, creation time and %d hours", args, timeWindowHours)
	}
}

func TestBatchingDedupCheckBatchReportsFailedQuery(t *testing.T) {
	item := batchingDedupFixture{}
	wire := item.serve(t, uuid.NewString(), uuid.NewString())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := NewDedupChecker(wire.pool).CheckBatch(ctx, 10); err == nil {
		t.Fatalf("result = %+v without an error, want the canceled context reported", got)
	}
}
