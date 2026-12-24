package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	clusterItemA   = "aaaaaaaa-0000-0000-0000-000000000001"
	clusterItemB   = "bbbbbbbb-0000-0000-0000-000000000002"
	clusterSource  = "cccccccc-0000-0000-0000-000000000003"
	clusterNear    = "dddddddd-0000-0000-0000-000000000004"
	clusterFar     = "eeeeeeee-0000-0000-0000-000000000005"
	clusterCreated = "ffffffff-0000-0000-0000-000000000006"

	// Parts of the statements of a clustering run.
	sqlUnclustered   = "cluster_id IS NULL"
	sqlClusterTitle  = "SELECT title, source_id"
	sqlClusterVecs   = "SELECT embedding::text"
	sqlNearest       = "AS distance"
	sqlNewCluster    = "INSERT INTO story_cluster"
	sqlSetCluster    = "UPDATE news_item SET cluster_id"
	sqlClusterFigure = "array_length(sc.item_ids, 1)"
	sqlSetScore      = "SET importance_score"
)

// clusterRules is a database with the given unclustered items. Each has one
// chunk vector per entry of vectors.
func clusterRules(items, vectors []string, nearest func(sql string) writesReply) []writesRule {
	vecs := writesReply{types: []uint32{pgtype.TextOID}}
	for _, v := range vectors {
		vecs.rows = append(vecs.rows, []string{v})
	}
	return []writesRule{
		{sqlUnclustered, alwaysReply(uuidRowsReply(items...))},
		{sqlClusterTitle, alwaysReply(writesReply{
			types: []uint32{pgtype.TextOID, pgtype.UUIDOID}, rows: [][]string{{"Star back hurt", clusterSource}},
		})},
		{sqlClusterVecs, alwaysReply(vecs)},
		{sqlNearest, nearest},
		{sqlNewCluster, alwaysReply(uuidRowsReply(clusterCreated))},
		{sqlClusterFigure, alwaysReply(clusterFigures("1", "0", "1"))},
	}
}

func clusterFigures(items, ageSeconds, sources string) writesReply {
	return writesReply{
		types: []uint32{pgtype.Int4OID, pgtype.Float8OID, pgtype.Int8OID},
		rows:  [][]string{{items, ageSeconds, sources}},
	}
}

func nearestClusterReply(id, distance string) writesReply {
	return writesReply{types: []uint32{pgtype.UUIDOID, pgtype.Float8OID}, rows: [][]string{{id, distance}}}
}

func TestAssignBatch_ReusesNearestCluster(t *testing.T) {
	// The second chunk is the closer one, to another cluster than the first.
	database := newWritesDB(t, clusterRules([]string{clusterItemA}, []string{"[1,0]", "[0,1]", "[1,1]"}, func(sql string) writesReply {
		switch {
		case strings.Contains(sql, "[1,0]"):
			return nearestClusterReply(clusterFar, "0.21")
		case strings.Contains(sql, "[0,1]"):
			return nearestClusterReply(clusterNear, "0.05")
		default:
			return writesReply{fails: true} // one failed lookup must not hide the others
		}
	})...)
	result, err := NewClusterer(database.pool).AssignBatch(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.ClustersReused != 1 || result.ClustersCreated != 0 || result.ItemsAssigned != 1 {
		t.Errorf("result = %+v, want one reused cluster", *result)
	}
	if n := len(database.received(sqlSetCluster, clusterNear, clusterItemA)); n != 1 {
		t.Errorf("item was put into the nearest cluster %d times, want once: %q", n, database.received(sqlSetCluster))
	}
	if created := database.received(sqlNewCluster); len(created) != 0 {
		t.Errorf("a cluster was created as well: %q", created)
	}
	if n := len(database.received("array_append", clusterNear, clusterItemA)); n != 1 {
		t.Errorf("item was added to the cluster's list %d times, want once", n)
	}
}

func TestAssignBatch_CreatesClusterWithoutMatch(t *testing.T) {
	for name, tc := range map[string]struct {
		vectors []string
		nearest writesReply
	}{
		"no embeddings":       {nil, writesReply{}},
		"no clusters yet":     {[]string{"[1,0]"}, writesReply{}},
		"nearest is too far":  {[]string{"[1,0]"}, nearestClusterReply(clusterFar, "0.23")},
		"nearest is opposite": {[]string{"[1,0]"}, nearestClusterReply(clusterFar, "2")},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWritesDB(t, clusterRules([]string{clusterItemA}, tc.vectors, alwaysReply(tc.nearest))...)
			result, err := NewClusterer(database.pool).AssignBatch(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if result.ClustersCreated != 1 || result.ClustersReused != 0 || result.ItemsAssigned != 1 {
				t.Errorf("result = %+v, want one new cluster", *result)
			}
			if n := len(database.received(sqlNewCluster, "Star back hurt", clusterItemA)); n != 1 {
				t.Errorf("%d clusters inserted for the item, want 1", n)
			}
			if n := len(database.received(sqlSetCluster, clusterCreated, clusterItemA)); n != 1 {
				t.Errorf("item was put into its new cluster %d times, want once", n)
			}
		})
	}
}

func TestAssignBatch_GoesOnAfterFailedItem(t *testing.T) {
	for _, part := range []string{sqlClusterTitle, sqlNewCluster, sqlSetCluster} {
		t.Run(part, func(t *testing.T) {
			failsForA := writesRule{part, func(sql string) writesReply {
				switch {
				case strings.Contains(sql, clusterItemA):
					return writesReply{fails: true}
				case part == sqlClusterTitle:
					return writesReply{types: []uint32{pgtype.TextOID, pgtype.UUIDOID}, rows: [][]string{{"NULL", clusterSource}}}
				case part == sqlNewCluster:
					return uuidRowsReply(clusterCreated)
				default:
					return writesReply{}
				}
			}}
			rules := clusterRules([]string{clusterItemA, clusterItemB}, nil, alwaysReply(writesReply{}))
			database := newWritesDB(t, append([]writesRule{rules[0], failsForA}, rules[1:]...)...)
			result, err := NewClusterer(database.pool).AssignBatch(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if result.ItemsAssigned != 1 || result.ClustersCreated != 1 {
				t.Errorf("result = %+v, want only the second item assigned", *result)
			}
			if n := len(database.received(sqlSetCluster, clusterItemB)); n != 1 {
				t.Errorf("second item was assigned %d times, want once", n)
			}
		})
	}
}

// TestAssignBatch_CancelDuringLookup guards against duplicate clusters: a lookup
// that a shutdown cut short looks like "no match", so nothing may be written.
func TestAssignBatch_CancelDuringLookup(t *testing.T) {
	for name, answer := range map[string]writesReply{
		"no match": {}, "match": nearestClusterReply(clusterNear, "0.05"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			database := newWritesDB(t, clusterRules([]string{clusterItemA}, []string{"[1,0]"}, func(string) writesReply {
				cancel()
				return answer
			})...)
			result, err := NewClusterer(database.pool).AssignBatch(ctx, 0)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
			if result.ItemsAssigned != 0 {
				t.Errorf("result = %+v, want nothing assigned", *result)
			}
			if writes := append(database.received("UPDATE"), database.received("INSERT")...); len(writes) != 0 {
				t.Errorf("wrote after the job was canceled: %q", writes)
			}
		})
	}
}

// TestAssignBatch_CancelDuringWrites cancels the job at the first write. The
// statements after it belong to the same change and have to follow.
func TestAssignBatch_CancelDuringWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		vectors    []string
		firstWrite string
		cluster    string
	}{
		"new cluster":    {nil, sqlNewCluster, clusterCreated},
		"reused cluster": {[]string{"[1,0]"}, sqlSetCluster, clusterNear},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			canceling := writesRule{tc.firstWrite, func(string) writesReply {
				cancel()
				if tc.firstWrite == sqlNewCluster {
					return uuidRowsReply(clusterCreated)
				}
				return writesReply{}
			}}
			rules := clusterRules([]string{clusterItemA, clusterItemB}, tc.vectors, alwaysReply(nearestClusterReply(clusterNear, "0.05")))
			database := newWritesDB(t, append([]writesRule{rules[0], canceling}, rules[1:]...)...)
			result, err := NewClusterer(database.pool).AssignBatch(ctx, 0)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
			if result.ItemsAssigned != 1 {
				t.Errorf("result = %+v, want the first item finished and the second not begun", *result)
			}
			for _, part := range []string{sqlSetCluster, "array_append(item_ids", sqlSetScore} {
				if n := len(database.received(part, tc.cluster)); n != 1 {
					t.Errorf("%q ran %d times, want once", part, n)
				}
			}
			if late := database.received(sqlSetCluster, clusterItemB); len(late) != 0 {
				t.Errorf("a new item was begun after the cancellation: %q", late)
			}
		})
	}
}

func TestComputeImportanceScore(t *testing.T) {
	for name, tc := range map[string]struct {
		figures writesReply
		want    float64
	}{
		// 0.4*size + 0.3*recency + 0.3*diversity
		"new, one item":            {clusterFigures("1", "0", "1"), 0.51},            // 0.3, 1, 0.3
		"half a week, two sources": {clusterFigures("4", "302400", "2"), 0.595},      // 0.7, 0.5, 0.55
		"old and large":            {clusterFigures("1000", "9999999", "1000"), 0.7}, // 1, 0, 1
		"figures unknown":          {clusterFigures("NULL", "NULL", "NULL"), 0.51},
		"query failed":             {writesReply{fails: true}, 0.51},
	} {
		database := newWritesDB(t, writesRule{sqlClusterFigure, alwaysReply(tc.figures)})
		if got := NewClusterer(database.pool).computeImportanceScore(t.Context(), [16]byte{1}); got != tc.want {
			t.Errorf("%s: score %v, want %v", name, got, tc.want)
		}
	}
}
