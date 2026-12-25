package query

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/embed"
	"ff-engine/internal/sleeper"
)

// newPlayerNewsService serves two players and answers every news search with
// two items. It records the text it embeds, so a test can see the queries.
func newPlayerNewsService(t *testing.T) (*Service, *svcWireDB, *[]string) {
	t.Helper()
	var embedded []string
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		embedded = append(embedded, req.Input...)
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.5]}]}`)
	}))
	t.Cleanup(embedServer.Close)

	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		switch {
		case strings.Contains(s.sql, "FROM player p"):
			return svcWireReply{
				types: []uint32{
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
					pgtype.BoolOID, pgtype.Int4OID, pgtype.Int4OID,
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				},
				rows: [][]string{
					svcPlayerRow("4046", "Josh Allen", "QB", "BUF", 30, 8),
					svcPlayerRow("8136", "Bijan Robinson", "RB", "ATL", 24, 3),
				},
			}
		case strings.Contains(s.sql, "news_chunk"):
			return svcWireReply{
				types: []uint32{
					pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID,
					pgtype.TextOID, pgtype.Float8OID, pgtype.TextOID,
				},
				rows: [][]string{
					{
						"01a055e4-71ea-71ab-852b-33960d3baa45", "Allen limited", "https://x.test/1",
						"2026-12-20 14:00:00+02", "ESPN", "0.75", svcWireNull,
					},
					{
						"01a055e4-71ea-71ab-852b-33960d3baa46", "Allen starts", "https://x.test/2",
						"2026-12-19 14:00:00+02", "CBS", "0.70", svcWireNull,
					},
				},
			}
		}
		return svcWireReply{}
	})
	service := New(wire.pool, embed.New(embedServer.URL, "test"), sleeper.New("http://127.0.0.1:1"))
	return service, wire, &embedded
}

func TestGetPlayerNewsSearchesOncePerPlayer(t *testing.T) {
	service, wire, embedded := newPlayerNewsService(t)

	entries, err := service.GetPlayerNews(context.Background(),
		[]string{"4046", "9999", "8136"}, new(7), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want one per requested ID", len(entries))
	}
	if entries[0]["full_name"] != "Josh Allen" {
		t.Errorf("first entry = %v, want Josh Allen", entries[0])
	}
	if items, _ := entries[0]["items"].([]map[string]any); len(items) != 2 {
		t.Errorf("items = %v, want the two news items", entries[0]["items"])
	}
	if entries[1]["found"] != false {
		t.Errorf("unknown player = %v, want found=false", entries[1])
	}

	// One embedding and one news query per known player, and no query for the
	// player the table does not know.
	if len(*embedded) != 2 || !strings.Contains((*embedded)[0], "Josh Allen") ||
		!strings.Contains((*embedded)[0], "QB") {
		t.Errorf("embedded %q, want one query per known player with its name and position", *embedded)
	}
	if statements := wire.statements("news_chunk"); len(statements) != 2 {
		t.Errorf("issued %d news queries, want one per known player", len(statements))
	}
}

func TestGetPlayerNewsRejectsMoreThanTheLimit(t *testing.T) {
	service, _, _ := newPlayerNewsService(t)

	ids := make([]string, maxNewsPlayers+1)
	for i := range ids {
		ids[i] = "p" + string(rune('a'+i))
	}
	if _, err := service.GetPlayerNews(context.Background(), ids, nil, 3); err == nil {
		t.Error("got no error, want the request refused")
	}
}
