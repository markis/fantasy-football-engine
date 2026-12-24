package query

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/embed"
	"ff-engine/internal/sleeper"
)

// newSvcWireService returns a service on wire. Every text is embedded as [0.5,0.25],
// and the Sleeper API answers every request with sleeperBody.
func newSvcWireService(t *testing.T, wire *svcWireDB, sleeperBody string) *Service {
	t.Helper()
	serve := func(body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	return New(wire.pool, embed.New(serve(`{"data":[{"embedding":[0.5,0.25]}]}`), "test"), sleeper.New(serve(sleeperBody)))
}

// svcSemanticSearch is one of the searches that go to the vector index first and
// fall back to an exact search.
type svcSemanticSearch struct {
	name    string
	isExact func(sql string) bool
	reply   func(ids []string) svcWireReply // rows with these ids
	run     func(s *Service, limit int) ([]map[string]any, error)
}

func svcSemanticSearches() []svcSemanticSearch {
	return []svcSemanticSearch{
		{
			name:    "SearchNews",
			isExact: func(sql string) bool { return !strings.Contains(sql, "ORDER BY nc.embedding <=> $1::vector ASC") },
			reply: func(ids []string) svcWireReply {
				r := svcWireReply{types: []uint32{
					pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.Float8OID, pgtype.TextOID,
				}}
				for _, id := range ids {
					r.rows = append(r.rows, []string{id, "Title", "https://x.test/1", "2026-09-10 14:00:00+02", "ESPN", "0.75", svcWireNull})
				}
				return r
			},
			run: func(s *Service, limit int) ([]map[string]any, error) {
				return s.SearchNews(context.Background(), "injury", limit, nil, false)
			},
		},
		{
			name:    "SearchFacts",
			isExact: func(sql string) bool { return strings.Contains(sql, "+ 0") },
			reply: func(ids []string) svcWireReply {
				r := svcWireReply{types: []uint32{
					pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.Float8OID,
				}}
				for _, id := range ids {
					r.rows = append(r.rows, []string{id, "Fact", "high", "2026-09-10 14:00:00+02", "0.75"})
				}
				return r
			},
			run: func(s *Service, limit int) ([]map[string]any, error) {
				return s.SearchFacts(context.Background(), "injury", limit)
			},
		},
	}
}

func newSvcIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	return ids
}

func svcResultIDs(items []map[string]any) string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = fmt.Sprint(item["id"])
	}
	return strings.Join(ids, ",")
}

func TestServiceSemanticSearchFallsBackToExact(t *testing.T) {
	const limit = 3
	for _, search := range svcSemanticSearches() {
		for _, tt := range []struct {
			name    string
			indexed int // rows the index search finds
			queries int
		}{
			{"index finds enough", limit, 1},
			{"index finds too few", limit - 1, 2},
			{"index finds nothing", 0, 2},
		} {
			t.Run(search.name+"/"+tt.name, func(t *testing.T) {
				all := newSvcIDs(limit)
				wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
					if search.isExact(s.sql) {
						return search.reply(all)
					}
					return search.reply(all[:tt.indexed])
				})
				got, err := search.run(newSvcWireService(t, wire, ""), limit)
				if err != nil {
					t.Fatal(err)
				}
				if svcResultIDs(got) != strings.Join(all, ",") {
					t.Errorf("results = %v, want %v", svcResultIDs(got), all)
				}
				queries := wire.statements("")
				if len(queries) != tt.queries || search.isExact(queries[0].sql) {
					t.Errorf("ran %d queries, want %d with the index search first", len(queries), tt.queries)
				}
				for _, q := range queries {
					if q.args[0] != "[0.5,0.25]" || q.args[len(q.args)-1] != "3" {
						t.Errorf("arguments = %q, want the embedded query first and the limit last", q.args)
					}
				}
			})
		}
	}
}

// A search that breaks off must not pass for one that found little: the caller
// gets the error, and the slow exact search does not run on top.
func TestServiceSemanticSearchReportsFailures(t *testing.T) {
	for _, search := range svcSemanticSearches() {
		t.Run(search.name, func(t *testing.T) {
			wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
				reply := search.reply(newSvcIDs(1))
				reply.fail = "canceling statement due to statement timeout"
				return reply
			})
			got, err := search.run(newSvcWireService(t, wire, ""), 5)
			if err == nil || !strings.Contains(err.Error(), "statement timeout") {
				t.Errorf("got %v with error %v, want the database error", got, err)
			}
			if n := len(wire.statements("")); n != 1 {
				t.Errorf("ran %d queries, want 1", n)
			}

			service := newSvcWireService(t, wire, "")
			service.pool.Close()
			if got, err := search.run(service, 5); err == nil {
				t.Errorf("got %v without an error although the database is gone", got)
			}
		})
	}
}

func TestServiceSemanticSearchReportsEmbeddingFailure(t *testing.T) {
	for _, search := range svcSemanticSearches() {
		t.Run(search.name, func(t *testing.T) {
			wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply { return svcWireReply{} })
			service := newSvcWireService(t, wire, "")
			down := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(down.Close)
			service.embed = embed.New(down.URL, "test")
			if got, err := search.run(service, 5); err == nil {
				t.Errorf("got %v without an error although the query was not embedded", got)
			}
			if n := len(wire.statements("")); n != 0 {
				t.Errorf("ran %d queries without an embedding", n)
			}
		})
	}
}

func TestServiceSemanticSearchDefaultLimit(t *testing.T) {
	for _, search := range svcSemanticSearches() {
		t.Run(search.name, func(t *testing.T) {
			wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply { return search.reply(newSvcIDs(10)) })
			if _, err := search.run(newSvcWireService(t, wire, ""), 0); err != nil {
				t.Fatal(err)
			}
			queries := wire.statements("")
			if args := queries[0].args; len(queries) != 1 || args[len(args)-1] != "10" {
				t.Errorf("ran %d queries, the first with %q, want one with the limit 10", len(queries), args)
			}
		})
	}
}

func TestServiceSearchNewsResultFields(t *testing.T) {
	ids := newSvcIDs(2)
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		return svcWireReply{
			types: []uint32{
				pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.Float8OID, pgtype.TextOID,
			},
			rows: [][]string{
				{ids[0], "Title", "https://x.test/1", "2026-09-10 14:00:00+02", "ESPN", "0.75", "The story."},
				{ids[1], svcWireNull, svcWireNull, svcWireNull, svcWireNull, "0.5", ""},
			},
		}
	})
	days := 7
	got, err := newSvcWireService(t, wire, "").SearchNews(context.Background(), "q", 2, &days, true)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "SearchNews", got, []map[string]any{
		{
			"id": ids[0], "title": "Title", "url": "https://x.test/1", "source": "ESPN", "similarity": 0.75,
			"published_at": "2026-09-10T12:00:00Z", "story": "The story.",
		},
		{"id": ids[1], "title": "", "url": "", "source": "", "similarity": 0.5},
	})
	query := wire.statements("")[0]
	if !strings.Contains(query.sql, "ni.is_relevant = true") || strings.Join(query.args[1:], ",") != "100,7,2" {
		t.Errorf("filters are missing: arguments %q in\n%s", query.args, query.sql)
	}
}

func TestServiceSearchFactsResultFields(t *testing.T) {
	ids := newSvcIDs(2)
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		return svcWireReply{
			types: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.Float8OID},
			rows: [][]string{
				{ids[0], "Out for Week 1", "high", "2026-09-10 14:00:00+02", "0.75"},
				{ids[1], "Signed", svcWireNull, "2026-09-11 00:00:00+00", "0.5"},
			},
		}
	})
	got, err := newSvcWireService(t, wire, "").SearchFacts(context.Background(), "q", 2)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "SearchFacts", got, []map[string]any{
		{"id": ids[0], "fact_text": "Out for Week 1", "confidence": "high", "similarity": 0.75, "occurred_at": "2026-09-10T12:00:00Z"},
		{"id": ids[1], "fact_text": "Signed", "similarity": 0.5, "occurred_at": "2026-09-11T00:00:00Z"},
	})
}
