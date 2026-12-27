package query

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
)

const (
	svcLeagueWithMarket    = "lg-1" // FantasyCalc market 1
	svcLeagueWithoutMarket = "5"
)

// newSvcDigestDB holds two stories and two news items.
func newSvcDigestDB(t *testing.T, ids []string) *svcWireDB {
	t.Helper()
	return newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		if strings.Contains(s.sql, "FROM player p") || strings.Contains(s.sql, "FROM fact") {
			return svcWireReply{}
		}
		if strings.Contains(s.sql, "ni.summary_short") { // only the study material needs the text of the feed
			return svcWireReply{
				types: []uint32{
					pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID,
					pgtype.TextOID, pgtype.TextOID,
				},
				rows: [][]string{
					{ids[2], "", "Mahomes out", "https://x.test/1", "ESPN", "2026-09-10 14:00:00+02", "He is out.", ""},
					{ids[3], "", "Practice notes", "", "NFL", "2026-09-10 14:00:00+02", "", ""},
				},
			}
		}
		if strings.Contains(s.sql, "AS importance") {
			return svcWireReply{
				types: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.Float8OID, pgtype.TimestamptzOID, pgtype.TimestamptzOID, pgtype.Int8OID},
				rows: [][]string{
					{ids[0], "Big trade", "0.9", "2026-09-10 14:00:00+02", "2026-09-10 15:00:00+02", "4"},
					{ids[1], "Injury report", "0.5", "2026-09-10 14:00:00+02", "2026-09-10 15:00:00+02", "2"},
				},
			}
		}
		return svcWireReply{
			types: []uint32{
				pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
			},
			rows: [][]string{
				{ids[2], "Mahomes out", "https://x.test/1", "2026-09-10 14:00:00+02", "He is out.", "ESPN", "t"},
				{ids[3], "Practice notes", svcWireNull, svcWireNull, "", svcWireNull, "f"},
			},
		}
	})
}

func TestServiceStoriesAndRecentNewsResults(t *testing.T) {
	ids := newSvcIDs(4)
	wire := newSvcDigestDB(t, ids)
	service := newSvcWireService(t, wire, "")

	stories, err := service.GetStories(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetStories", stories[:1], []map[string]any{{
		"id": ids[0], "title": "Big trade", "importance_score": 0.9, "item_count": 4,
		"first_seen_at": "2026-09-10T12:00:00Z", "last_seen_at": "2026-09-10T13:00:00Z",
	}})
	if args := wire.statements("AS importance")[0].args; !slices.Equal(args, []string{"24", "5"}) {
		t.Errorf("story arguments = %q, want the defaults of 24 hours and 5 stories", args)
	}

	news, err := service.GetRecentNews(context.Background(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetRecentNews", news, []map[string]any{
		{
			"id": ids[2], "title": "Mahomes out", "url": "https://x.test/1", "source": "ESPN", "is_relevant": true,
			"published_at": "2026-09-10T12:00:00Z", "story": "He is out.",
		},
		{"id": ids[3], "title": "Practice notes", "url": "", "source": "", "is_relevant": false},
	})
	query := wire.statements("FROM news_item ni JOIN source")[0]
	if !slices.Equal(query.args, []string{"10"}) || strings.Contains(query.sql, "ni.is_relevant = true") {
		t.Errorf("news arguments = %q, want the default of 10 items, relevant or not:\n%s", query.args, query.sql)
	}
}

func TestServiceStudyMaterialDigest(t *testing.T) {
	wire := newSvcDigestDB(t, newSvcIDs(4))
	got, err := newSvcWireService(t, wire, "").GetStudyMaterial(context.Background(), &StudyOptions{Hours: 48, MaxStories: -1, MaxNews: -1})
	if err != nil {
		t.Fatal(err)
	}
	const want = `# Self-Study Material

_Generated for the last 48 hours._

## Top Stories

### Big trade
- Items: 4 | Importance: 0.9

### Injury report
- Items: 2 | Importance: 0.5

## Recent News

- **Mahomes out** (ESPN)
  > He is out.
- **Practice notes** (NFL)
`
	if got["digest"] != want {
		t.Errorf("digest:\n%s\nwant:\n%s", got["digest"], want)
	}
	if hours := wire.statements("AS importance")[0].args[0]; hours != "48" {
		t.Errorf("stories of the last %s hours, want 48", hours)
	}
	if sql := wire.statements("FROM news_item ni JOIN source")[0].sql; !strings.Contains(sql, "ni.is_relevant = true") {
		t.Errorf("the digest holds irrelevant news:\n%s", sql)
	}
}

func TestServiceStudyMaterialReportsLostDatabase(t *testing.T) {
	wire := newSvcDigestDB(t, newSvcIDs(4))
	wire.pool.Close()
	if got, err := newSvcWireService(t, wire, "").GetStudyMaterial(context.Background(), &StudyOptions{}); err == nil {
		t.Errorf("got %v without an error although the database is gone", got)
	}
}

func TestServicePlayerLookupArguments(t *testing.T) {
	ctx := context.Background()
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply { return svcWireReply{} })
	service := newSvcWireService(t, wire, "")

	position := "QB"
	if got, err := service.SearchPlayers(ctx, "Josh Allen", &position, 0); err != nil || len(got) != 0 {
		t.Errorf("SearchPlayers = %v, %v, want no players", got, err)
	}
	args := wire.statements("")[0].args
	if args[0] != "%josh allen%" || !slices.Contains(args, "QB") {
		t.Errorf("search arguments = %q, want the name in lower case and the position", args)
	}

	if got, err := service.GetPlayer(ctx, "4046"); !errors.Is(err, errPlayerNotFound) {
		t.Errorf("GetPlayer = %v, %v, want errPlayerNotFound for an unknown player", got, err)
	}
	if args := wire.statements("")[1].args; !slices.Contains(args, "{4046}") {
		t.Errorf("player arguments = %q, want the id", args)
	}
	// An id says whom it means: there is no name to look for.
	if n := len(wire.statements("")); n != 2 {
		t.Errorf("sent %d statements, want one for the search and one for the id", n)
	}
}

func TestServiceRankingsResults(t *testing.T) {
	wire := newSvcWireDB(t, func(stmt svcWireStmt) svcWireReply {
		if strings.Contains(stmt.sql, "SELECT count(*)") {
			return svcWireCount(2)
		}
		return svcWireReply{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"4046", "Patrick Mahomes", "QB", "KC", "7000", "3", "1"},
				{"1", svcWireNull, svcWireNull, svcWireNull, svcWireNull, svcWireNull, svcWireNull},
			},
		}
	})
	service := newSvcWireService(t, wire, "")
	position := "QB"
	got, err := service.GetRankings(context.Background(), &position, 0, 0, "", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetRankings", got, map[string]any{
		"items": []map[string]any{
			{
				"player_id": "4046", "full_name": "Patrick Mahomes", "position": "QB", "team": "KC",
				"trade_value": 7000, "overall_rank": 3, "position_rank": 1,
			},
			{"player_id": "1", "full_name": "", "position": "", "team": ""},
		},
		"total": 2, "offset": 0, "limit": 15, "has_more": false, "sort": "trade_value desc",
	})
	if args := wire.statements("")[0].args[:3]; !slices.Equal(args, []string{"FantasyCalc", "2", "QB"}) {
		t.Errorf("arguments = %q, want the default source, the market and the position", args)
	}
}

func TestServiceTradeValueColumn(t *testing.T) {
	for _, tt := range []struct {
		source    string
		superflex bool
		want      string
	}{
		{"FantasyCalc", false, "r.trade_value"},
		{"FantasyCalc", true, "r.trade_value"}, // its market says whether it is superflex
		{"Dynasty Daddy", false, "r.trade_value"},
		{"Dynasty Daddy", true, "r.sf_trade_value"},
	} {
		if got := tradeValueColumn(tt.source, tt.superflex); got != tt.want {
			t.Errorf("tradeValueColumn(%q, %v) = %q, want %q", tt.source, tt.superflex, got, tt.want)
		}
	}
}

func TestServiceFreeAgentResults(t *testing.T) {
	wire := newSvcWireDB(t, func(stmt svcWireStmt) svcWireReply {
		if strings.Contains(stmt.sql, "SELECT count(*)") {
			return svcWireCount(2)
		}
		return svcWireReply{
			types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID},
			rows:  [][]string{{"77", "Free Agent", "WR", "SF", "900"}, {"78", svcWireNull, svcWireNull, svcWireNull, svcWireNull}},
		}
	})
	position := "WR"
	got, err := newSvcWireService(t, wire, `[{"roster_id":1,"players":["1"],"taxi":["2"],"reserve":["3"]}]`).
		GetFreeAgents(context.Background(), svcLeagueWithoutMarket, &position, 2, 0, new(true))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetFreeAgents", got, map[string]any{
		"items": []map[string]any{
			{"player_id": "77", "full_name": "Free Agent", "position": "WR", "team": "SF", "trade_value": 900},
			{"player_id": "78", "full_name": "", "position": "", "team": ""},
		},
		"total": 2, "offset": 0, "limit": 2, "has_more": false, "sort": "sf_trade_value desc",
		"source": "Dynasty Daddy", "format": "superflex",
	})
	query := wire.statements("r.sf_trade_value DESC")[0]
	if !slices.Equal(query.args[:3], []string{"Dynasty Daddy", "14", "WR"}) {
		t.Errorf("arguments = %q, want the source and the position, best superflex value first:\n%s", query.args, query.sql)
	}
}

func TestServiceEvaluateTradeTotals(t *testing.T) {
	values := map[string]string{"4984": "7000", "8155": "6400", "11632": "6500"}
	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		reply := svcWireReply{types: playerMatchTypes}
		id := strings.Trim(s.args[1], "{}")
		if value, ok := values[id]; ok {
			row := svcPlayerMatch(0, id, "Player "+id, "WR", "NYG", 23, 3)
			row[len(row)-1] = value
			reply.rows = [][]string{row}
		}
		return reply
	})
	service := newSvcWireService(t, wire, "")
	service.SetLeagueFormats(map[string]models.LeagueFormat{svcLeagueWithMarket: {Market: new(1)}})
	for _, tt := range []struct {
		give, get string
		delta     int
		verdict   string
	}{
		{"4984", "8155", 600, "you're overpaying"},
		{"8155", "4984", -600, "good deal for you"},
		{"4984", "11632", 500, "fair"},
	} {
		give := []string{" " + tt.give + " ", ""}
		got, err := service.EvaluateTrade(context.Background(), give, []string{tt.get}, svcLeagueWithMarket, new(true))
		if err != nil {
			t.Fatal(err)
		}
		if got["value_delta"] != tt.delta || got["recommendation"] != tt.verdict {
			t.Errorf("%s for %s: delta %v, %v, want %d, %s", tt.give, tt.get, got["value_delta"], got["recommendation"], tt.delta, tt.verdict)
		}
	}
	// The league has its own FantasyCalc market.
	if args := wire.statements("JOIN player p")[0].args[3:5]; !slices.Equal(args, []string{"FantasyCalc", "1"}) {
		t.Errorf("values from %q, want FantasyCalc market 1", args)
	}

	got, err := service.EvaluateTrade(context.Background(), []string{"Nobody"}, []string{"8155"}, svcLeagueWithoutMarket, new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "unknown player", got["give"], []map[string]any{{"name": "Nobody", "found": false}})
	stmts := wire.statements("")
	if args := stmts[len(stmts)-1].args[3:5]; !slices.Equal(args, []string{"Dynasty Daddy", "14"}) {
		t.Errorf("values from %q, want Dynasty Daddy market 14 for a league without its own", args)
	}
}

func TestServiceEvaluateRosterResults(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":"other","players":["9"]},{"roster_id":2,"owner_id":"me","players":["4046","1","404"]}]`
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		return svcWireReply{
			types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
			rows: [][]string{
				{"1", "Unranked Player", "WR", "SF", svcWireNull, svcWireNull},
				{"4046", "Patrick Mahomes", "QB", "KC", "31", "7000"},
			},
		}
	})
	service := newSvcWireService(t, wire, rosters)
	service.SetLeagueFormats(map[string]models.LeagueFormat{svcLeagueWithMarket: {Market: new(1)}})
	got, err := service.EvaluateRoster(context.Background(), svcLeagueWithMarket, "me", new(false))
	if err != nil {
		t.Fatal(err)
	}
	// In roster order, with the player the database does not know.
	assertSameJSON(t, "EvaluateRoster", got, map[string]any{
		"league_id": svcLeagueWithMarket, "user_id": "me", "total_value": 7000, "player_count": 3,
		"source": "FantasyCalc", "format": "1QB",
		"win_now": 7000, "win_now_rank": 1, "future": 6300, "future_rank": 1, "teams": 2, "zone": "CONTENDER",
		"value_by_position": map[string]any{"QB": 7000, "WR": 0},
		"age_bands": []map[string]any{
			{"ages": "23 and under", "players": 0, "value": 0},
			{"ages": "24-26", "players": 0, "value": 0},
			{"ages": "27-29", "players": 0, "value": 0},
			{"ages": "30 and over", "players": 1, "value": 7000},
			{"ages": "unknown", "players": 1, "value": 0},
		},
		"roster": []map[string]any{
			{"player_id": "4046", "full_name": "Patrick Mahomes", "position": "QB", "team": "KC", "age": 31, "trade_value": 7000},
			{"player_id": "1", "full_name": "Unranked Player", "position": "WR", "team": "SF", "trade_value": 0},
			{"player_id": "404", "found": false},
		},
	})
	if args := wire.statements("FROM player p")[0].args; !slices.Equal(args, []string{"FantasyCalc", "1", "{9,4046,1,404}"}) {
		t.Errorf("arguments = %q, want the league's market and the players of the whole league", args)
	}

	_, err = service.EvaluateRoster(context.Background(), svcLeagueWithMarket, "stranger", new(false))
	if !errors.Is(err, errRosterNotFound) {
		t.Errorf("err = %v, want errRosterNotFound", err)
	}
}

// Without the rosters nobody knows who is a free agent or on the roster.
func TestServiceRosterToolsReportSleeperFailure(t *testing.T) {
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply { return svcWireReply{} })
	service := newSvcWireService(t, wire, `"unexpected"`)
	if got, err := service.GetFreeAgents(context.Background(), "1", nil, 0, 0, new(false)); err == nil {
		t.Errorf("GetFreeAgents = %v without an error", got)
	}
	if got, err := service.EvaluateRoster(context.Background(), "1", "me", new(false)); err == nil {
		t.Errorf("EvaluateRoster = %v without an error", got)
	}
	if n := len(wire.statements("")); n != 0 {
		t.Errorf("ran %d queries without the rosters", n)
	}
}
