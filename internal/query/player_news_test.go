package query

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// One lookup, one name check and one search cover the whole list.
func TestGetPlayerNewsGroupsItemsPerPlayer(t *testing.T) {
	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		switch {
		case strings.Contains(s.sql, "HAVING"):
			return svcWireReply{types: []uint32{pgtype.TextOID}, rows: [][]string{{"josh allen"}}}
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
		case strings.Contains(s.sql, "news_item"):
			return svcWireReply{
				types: []uint32{
					pgtype.Int8OID, pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID,
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				},
				rows: [][]string{{
					"2", "01a055e4-71ea-71ab-852b-33960d3baa45", "Injury report", "https://x.test/1",
					"2026-12-20 14:00:00+02", "ESPN", svcWireNull, "Bijan Robinson is out.",
				}},
			}
		}
		return svcWireReply{}
	})

	entries, err := New(wire.pool, nil, nil).GetPlayerNews(t.Context(), []string{"4046", "9999", "8136"}, 7, 500, false)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetPlayerNews", entries, []map[string]any{
		{"player_id": "4046", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "shared_name": true, "items": []any{}},
		{"player_id": "9999", "found": false},
		{"player_id": "8136", "full_name": "Bijan Robinson", "position": "RB", "team": "ATL", "items": []map[string]any{{
			"id": "01a055e4-71ea-71ab-852b-33960d3baa45", "title": "Injury report", "url": "https://x.test/1",
			"published_at": "2026-12-20T12:00:00Z", "source": "ESPN", "excerpt": "Bijan Robinson is out.",
		}}},
	})

	searches := wire.statements("news_item")
	if len(searches) != 1 {
		t.Fatalf("issued %d news queries, want 1 for the list", len(searches))
	}
	if args := searches[0].args; len(args) != 3 || args[1] != "7" || args[2] != "10" {
		t.Errorf("arguments = %q, want 7 days and the limit capped at 10", args)
	}
}

func TestGetPlayerNewsRejectsMoreThanTheLimit(t *testing.T) {
	if _, err := New(nil, nil, nil).GetPlayerNews(
		t.Context(), make([]string, maxNewsPlayers+1), 0, 0, false); !errors.Is(err, errTooManyPlayerIDs) {
		t.Errorf("err = %v, want errTooManyPlayerIDs", err)
	}
}

func TestNamePattern(t *testing.T) {
	for name, want := range map[string]string{
		"Josh Allen": `\mj[oóòôöõ]sh` + nameGap + `[aáàâäãå]ll[eéèêë][nñ]\M`,
		"DJ Moore":   `\md\.?\s?j\.?` + nameGap + `m[oóòôöõ][oóòôöõ]r[eéèêë]\M`,
		" - ":        "",
		"(*":         "",
	} {
		if got := namePattern(name); got != want {
			t.Errorf("namePattern(%q) = %q, want %q", name, got, want)
		}
	}
}
