package pipeline

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	dedupLoadMatch    = "SELECT id, source_id, simhash"
	dedupVectorsMatch = "SELECT embedding::text"
	dedupNearMatch    = "SELECT id, simhash FROM news_item"
	dedupSimilarMatch = "nc.embedding <=>"
	dedupMarkMatch    = "UPDATE news_item SET quality_score ="
)

// dedupRow is an unchecked item. Items with a higher n are newer.
func dedupRow(n int, simhash any) []any {
	return []any{scriptedID(n), scriptedID(90), simhash, nil, "2026-10-0" + string(rune('0'+n)) + " 12:00:00+00"}
}

func dedupRows(rows ...[]any) scriptedAnswer {
	return scriptedAnswer{
		oids: []uint32{pgtype.UUIDOID, pgtype.UUIDOID, pgtype.Int8OID, pgtype.TimestamptzOID, pgtype.TimestamptzOID},
		rows: rows,
	}
}

func TestDedupBatch_Stages(t *testing.T) {
	simhashes := func(values ...int64) scriptedAnswer {
		answer := scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.Int8OID}}
		for i, v := range values {
			answer.rows = append(answer.rows, []any{scriptedID(20 + i), v})
		}
		return answer
	}
	noVectors := scriptedAnswer{oids: []uint32{pgtype.TextOID}}
	vectors := scriptedAnswer{oids: []uint32{pgtype.TextOID}, rows: [][]any{{"[1]"}, {"[2]"}, {"[3]"}, {"[4]"}}}
	for name, tc := range map[string]struct {
		item    []any
		near    scriptedAnswer
		vectors scriptedAnswer
		similar map[string]scriptedAnswer
		mark    string
		want    DedupResult
	}{
		"simhash at the threshold": {
			item: dedupRow(1, 0), near: simhashes(0b1111, 0b0111), vectors: vectors,
			mark: "quality_score = -0.5, ", want: DedupResult{NearDups: 1},
		},
		"simhash over the threshold": {
			item: dedupRow(1, 0), near: simhashes(0b1111), vectors: noVectors,
			want: DedupResult{NewItems: 1},
		},
		"half of the chunks match one article": {
			item: dedupRow(1, nil), vectors: vectors,
			similar: map[string]scriptedAnswer{"'[1]'": scriptedIDs(20, 20), "'[3]'": scriptedIDs(21, 20)},
			mark:    "quality_score = -0.3, ", want: DedupResult{SemanticDups: 1},
		},
		"half of the chunks match, but different articles": {
			item: dedupRow(1, nil), vectors: vectors,
			similar: map[string]scriptedAnswer{"'[1]'": scriptedIDs(20), "'[3]'": scriptedIDs(21)},
			want:    DedupResult{NewItems: 1},
		},
		"failed lookups do not hide an item": {
			item: dedupRow(1, 0), near: scriptedFailed, vectors: vectors,
			similar: map[string]scriptedAnswer{"'[1]'": scriptedFailed, "'[2]'": scriptedFailed, "'[3]'": scriptedFailed, "'[4]'": scriptedFailed},
			want:    DedupResult{NewItems: 1},
		},
		"vectors cannot be read": {
			item: dedupRow(1, nil), vectors: scriptedFailed, want: DedupResult{NewItems: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(
				t,
				onSQL(dedupLoadMatch, dedupRows(tc.item)),
				onSQL(dedupVectorsMatch, tc.vectors),
				onSQL(dedupNearMatch, tc.near),
				scriptedRule{dedupSimilarMatch, func(sql string) scriptedAnswer {
					for vector, answer := range tc.similar {
						if strings.Contains(sql, vector) {
							return answer
						}
					}
					return scriptedIDs()
				}},
				onSQL(dedupMarkMatch, scriptedOK),
			)
			got, err := NewDedupChecker(pool).CheckBatch(t.Context(), 6)
			if wantErr := name == "failed lookups do not hide an item" || name == "vectors cannot be read"; (err != nil) != wantErr {
				t.Fatalf("error = %v, want one: %v", err, wantErr)
			}
			tc.want.Checked, tc.want.Status = 1, "ok"
			if *got != tc.want {
				t.Errorf("result = %+v, want %+v", *got, tc.want)
			}
			script.wantCount(t, 1, dedupLoadMatch, "LIMIT '6'")
			if tc.mark == "" {
				script.wantCount(t, 0, dedupMarkMatch)
				return
			}
			script.wantCount(t, 1, dedupMarkMatch)
			script.wantCount(t, 1, tc.mark, scriptedID(1).String())
		})
	}
}

// Of three copies in one batch the oldest must stay visible. Items are marked
// one after the other, so the older ones have to be decided first.
func TestDedupBatch_ChecksOldestFirst(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(dedupLoadMatch, dedupRows(dedupRow(3, 0), dedupRow(2, 0), dedupRow(1, 0))),
		onSQL(dedupVectorsMatch, scriptedAnswer{oids: []uint32{pgtype.TextOID}}),
		onSQL(dedupNearMatch, scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.Int8OID}}),
	)
	if _, err := NewDedupChecker(pool).CheckBatch(t.Context(), 5); err != nil {
		t.Fatal(err)
	}
	lookups := script.find(dedupNearMatch)
	if len(lookups) != 3 {
		t.Fatalf("got %d lookups, want 3: %q", len(lookups), lookups)
	}
	for i, sql := range lookups {
		if id := scriptedID(i + 1).String(); !strings.Contains(sql, id) {
			t.Errorf("lookup %d = %s, want the one for item %s", i, sql, id)
		}
	}
}

func TestDedupBatch_QueryFailure(t *testing.T) {
	broken := dedupRows(dedupRow(1, 0))
	broken.fails = true
	pool, script := newScriptedDB(t, onSQL(dedupLoadMatch, broken))
	if got, err := NewDedupChecker(pool).CheckBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, dedupMarkMatch)
}
