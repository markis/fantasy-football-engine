package query

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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

// The opt-in small response (one item, no generated story) stays under the
// payload budget for a starting lineup.
func TestGetPlayerNewsOptInFitsTheBudget(t *testing.T) {
	const (
		players    = 12
		excerptLen = 240
	)
	ids := make([]string, 0, players)
	playerRows := make([][]string, 0, players)
	newsRows := make([][]string, 0, players)
	for i := range players {
		id := strconv.Itoa(5000 + i)
		ids = append(ids, id)
		playerRows = append(playerRows, svcPlayerRow(id, fmt.Sprintf("Player Number %d", i), "WR", "SF", 27, 4))
		newsRows = append(newsRows, []string{
			strconv.Itoa(i + 1), "0b0e9c3c-7f3f-4c57-9d52-6f3f3a2f1a10",
			fmt.Sprintf("Player Number %d has a knee issue", i), "https://news.test/" + id,
			"2026-12-24 12:00:00+00", "Rotowire Fantasy News", strings.Repeat("s", 500),
			strings.Repeat("x", excerptLen),
		})
	}

	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		switch {
		case strings.Contains(s.sql, "HAVING"):
			return svcWireReply{types: []uint32{pgtype.TextOID}}
		case strings.Contains(s.sql, "FROM player p"):
			return svcWireReply{
				types: []uint32{
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
					pgtype.BoolOID, pgtype.Int4OID, pgtype.Int4OID,
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				},
				rows: playerRows,
			}
		default:
			return svcWireReply{
				types: []uint32{
					pgtype.Int8OID, pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID,
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				},
				rows: newsRows,
			}
		}
	})
	// limit=1 and include_story=false are the opt-in small response.
	got, err := New(wire.pool, nil, nil).GetPlayerNews(t.Context(), ids, 0, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= 10*1024 {
		t.Errorf("%d players with one %d-char excerpt each is %d bytes, want under 10 KiB",
			players, excerptLen, len(raw))
	}
	if strings.Contains(string(raw), `"story"`) {
		t.Error("include_story=false must leave the generated story out")
	}
	if !strings.Contains(string(raw), strings.Repeat("x", excerptLen)) {
		t.Error("the excerpt must still be there")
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
