package pipeline

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	clusterFindMatch    = "WHERE ni.cluster_id IS NULL"
	clusterItemMatch    = "SELECT title, source_id"
	clusterVectorsMatch = "SELECT embedding::text"
	clusterNearestMatch = "SELECT sc.id, nc.embedding"
	clusterAssignMatch  = "UPDATE news_item SET cluster_id ="
	clusterTouchMatch   = "UPDATE story_cluster SET last_seen_at = now()"
	clusterCreateMatch  = "INSERT INTO story_cluster"
	clusterStatsMatch   = "SELECT array_length(sc.item_ids, 1)"
	clusterScoreMatch   = "SET importance_score ="
)

func clusterItem(title any) scriptedAnswer {
	return scriptedAnswer{oids: []uint32{pgtype.TextOID, pgtype.UUIDOID}, rows: [][]any{{title, scriptedID(90)}}}
}

func nearestCluster(cluster int, distance float64) scriptedAnswer {
	return scriptedAnswer{oids: []uint32{pgtype.UUIDOID, pgtype.Float8OID}, rows: [][]any{{scriptedID(cluster), distance}}}
}

func clusterStats(items, ageSeconds, sources any) scriptedAnswer {
	return scriptedAnswer{
		oids: []uint32{pgtype.Int4OID, pgtype.Float8OID, pgtype.Int4OID},
		rows: [][]any{{items, ageSeconds, sources}},
	}
}

func clusterVectors(vectors ...any) scriptedAnswer {
	answer := scriptedAnswer{oids: []uint32{pgtype.TextOID}}
	for _, v := range vectors {
		answer.rows = append(answer.rows, []any{v})
	}
	return answer
}

func TestClusterBatch_JoinsNearestClusterOrCreatesOne(t *testing.T) {
	// A cluster is joined up to a distance of 0.22, which is a similarity of 0.78.
	for name, tc := range map[string]struct {
		vectors scriptedAnswer
		nearest map[string]scriptedAnswer
		joins   int // 0: a new cluster
	}{
		"best chunk decides": {
			vectors: clusterVectors("[1]", "[2]", "[3]"),
			nearest: map[string]scriptedAnswer{
				"'[1]'": nearestCluster(51, 0.32), "'[2]'": nearestCluster(52, 0.12), "'[3]'": nearestCluster(53, 0.17),
			},
			joins: 52,
		},
		"too far away": {
			vectors: clusterVectors("[1]"),
			nearest: map[string]scriptedAnswer{"'[1]'": nearestCluster(51, 0.23)},
		},
		"no recent cluster": {vectors: clusterVectors("[1]"), nearest: map[string]scriptedAnswer{"'[1]'": scriptedOK}},
		"no usable vectors": {vectors: clusterVectors(nil, "")},
		"just close enough": {
			vectors: clusterVectors("[1]", "[2]"),
			nearest: map[string]scriptedAnswer{"'[1]'": scriptedOK, "'[2]'": nearestCluster(52, 0.21)},
			joins:   52,
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool, script := newScriptedDB(
				t,
				onSQL(clusterFindMatch, scriptedIDs(1)),
				onSQL(clusterItemMatch, clusterItem("Allen out")),
				onSQL(clusterVectorsMatch, tc.vectors),
				scriptedRule{clusterNearestMatch, func(sql string) scriptedAnswer {
					for vector, answer := range tc.nearest {
						if strings.Contains(sql, vector) {
							return answer
						}
					}
					return scriptedFailed
				}},
				onSQL(clusterCreateMatch, scriptedIDs(70)),
				onSQL(clusterAssignMatch, scriptedOK),
				onSQL(clusterTouchMatch, scriptedOK),
				onSQL(clusterStatsMatch, clusterStats(4, 3.5*86400, 2)),
				onSQL(clusterScoreMatch, scriptedOK),
			)
			got, err := NewClusterer(pool).AssignBatch(t.Context(), 9)
			if err != nil {
				t.Fatal(err)
			}
			want := ClusterResult{ItemsAssigned: 1, ClustersReused: 1, Status: "ok"}
			cluster := scriptedID(tc.joins)
			if tc.joins == 0 {
				want = ClusterResult{ItemsAssigned: 1, ClustersCreated: 1, Status: "ok"}
				cluster = scriptedID(70)
				script.wantCount(t, 1, clusterCreateMatch, "'"+clusterKeyHash("Allen out", "")+"'", "'Allen out'", scriptedID(1).String())
			} else {
				script.wantCount(t, 0, clusterCreateMatch)
			}
			if *got != want {
				t.Errorf("result = %+v, want %+v", *got, want)
			}
			script.wantCount(t, 1, clusterFindMatch, "LIMIT '9'")
			script.wantCount(t, 1, clusterAssignMatch, cluster.String(), scriptedID(1).String())
			script.wantCount(t, 1, clusterTouchMatch, cluster.String(), scriptedID(1).String())
			// 0.4*(0.3+0.2*log2(4)) + 0.3*(1-3.5/7) + 0.3*(0.3+0.25*log2(2))
			script.wantCount(t, 1, clusterScoreMatch, "importance_score = '0.595'", cluster.String())
		})
	}
}

func TestClusterBatch_FailedItemsAreNotCounted(t *testing.T) {
	for name, failing := range map[string]string{
		"item": clusterItemMatch, "vectors": clusterVectorsMatch, "create": clusterCreateMatch, "assign": clusterAssignMatch,
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := newScriptedDB(
				t,
				onSQL(clusterFindMatch, scriptedIDs(1)),
				onSQL(failing, scriptedFailed),
				onSQL(clusterItemMatch, clusterItem(nil)),
				onSQL(clusterVectorsMatch, clusterVectors()),
				onSQL(clusterCreateMatch, scriptedIDs(70)),
			)
			got, err := NewClusterer(pool).AssignBatch(t.Context(), 5)
			if err == nil {
				t.Error("the failure of the only item was not reported")
			}
			if want := (ClusterResult{Status: "ok"}); *got != want {
				t.Errorf("result = %+v, want %+v", *got, want)
			}
		})
	}
}

func TestClusterBatch_FailedJoinDoesNotCreateCluster(t *testing.T) {
	pool, script := newScriptedDB(
		t,
		onSQL(clusterFindMatch, scriptedIDs(1)),
		onSQL(clusterItemMatch, clusterItem("Allen out")),
		onSQL(clusterVectorsMatch, clusterVectors("[1]")),
		onSQL(clusterNearestMatch, nearestCluster(51, 0.01)),
		onSQL(clusterAssignMatch, scriptedFailed),
	)
	got, err := NewClusterer(pool).AssignBatch(t.Context(), 5)
	if err == nil || got.ItemsAssigned != 0 {
		t.Errorf("got %+v with error %v, want an error and no assigned item", got, err)
	}
	script.wantCount(t, 0, clusterCreateMatch)
}

func TestClusterBatch_IsAlwaysBounded(t *testing.T) {
	pool, script := newScriptedDB(t, onSQL(clusterFindMatch, scriptedIDs()))
	if _, err := NewClusterer(pool).AssignBatch(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	script.wantCount(t, 1, clusterFindMatch, "LIMIT '200'")
}

func TestClusterBatch_QueryFailure(t *testing.T) {
	broken := scriptedIDs(1)
	broken.fails = true
	pool, script := newScriptedDB(t, onSQL(clusterFindMatch, broken))
	if got, err := NewClusterer(pool).AssignBatch(t.Context(), 5); err == nil {
		t.Errorf("got %+v, want the database error", got)
	}
	script.wantCount(t, 0, clusterItemMatch)
}

func TestClusterImportanceScore_Limits(t *testing.T) {
	for name, tc := range map[string]struct {
		stats scriptedAnswer
		want  float64
	}{
		// 0.4*0.3 + 0.3*1 + 0.3*0.3: one fresh item from one source.
		"new cluster":          {clusterStats(1, 0, 1), 0.51},
		"unknown":              {clusterStats(nil, nil, nil), 0.51},
		"huge but a month old": {clusterStats(1024, 30*86400, 1024), 0.7},
		"huge, seen just now":  {clusterStats(1024, 0, 1024), 1},
		"no items or sources":  {clusterStats(0, 7*86400, 0), 0.21},
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := newScriptedDB(t, onSQL(clusterStatsMatch, tc.stats))
			if got := NewClusterer(pool).computeImportanceScore(t.Context(), scriptedID(70)); got != tc.want {
				t.Errorf("score = %v, want %v", got, tc.want)
			}
		})
	}
}
