package query

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// The value of a quarterback about doubles when a league can start two. A caller
// that does not say so has to get the right values all the same.
func TestLeagueToolsDetectSuperflex(t *testing.T) {
	const (
		oneQB     = `{"league_id":"9","roster_positions":["QB","RB","FLEX","BN"]}`
		superflex = `{"league_id":"9","roster_positions":["QB","RB","SUPER_FLEX","BN"]}`
		twoQB     = `{"league_id":"9","roster_positions":["QB","QB","RB","BN"]}`
	)
	yes, no := true, false
	for _, tt := range []struct {
		name       string
		format     *models.LeagueFormat // nil: the league is not configured
		league     string               // what Sleeper says about it
		explicit   *bool
		want       bool
		wantLookup bool
	}{
		{"Sleeper: superflex slot", nil, superflex, nil, true, true},
		{"Sleeper: two quarterback slots", nil, twoQB, nil, true, true},
		{"Sleeper: one quarterback", nil, oneQB, nil, false, true},
		{"caller says no", nil, superflex, &no, false, false},
		{"caller says yes", nil, oneQB, &yes, true, false},
		{"configured superflex", &models.LeagueFormat{NumQbs: 2}, oneQB, nil, true, false},
		{"configured one quarterback", &models.LeagueFormat{NumQbs: 1}, superflex, nil, false, false},
		{"configured without a number", &models.LeagueFormat{}, superflex, nil, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lookups atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := tt.league
				if strings.HasSuffix(r.URL.Path, "/rosters") {
					body = `[{"roster_id":1,"owner_id":"me","players":["1"]}]`
				} else {
					lookups.Add(1)
				}
				_, _ = w.Write([]byte(body))
			}))
			defer api.Close()
			var statement atomic.Value
			pool := newFakePool(t, func(sql string) fakeResult {
				statement.Store(sql)
				if strings.Contains(sql, "SELECT count(*)") {
					return fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"0"}}}
				}
				return fakeResult{}
			})
			svc := New(pool, nil, sleeper.New(api.URL))
			formats := map[string]models.LeagueFormat{}
			if tt.format != nil {
				formats["9"] = *tt.format
			}
			svc.SetLeagueFormats(formats)

			for tool, call := range map[string]func() error{
				"EvaluateTrade": func() error {
					_, err := svc.EvaluateTrade(t.Context(), []string{"allen"}, nil, "9", tt.explicit)
					return err
				},
				"EvaluateRoster": func() error {
					_, err := svc.EvaluateRoster(t.Context(), "9", "me", tt.explicit)
					return err
				},
				"GetFreeAgents": func() error {
					_, err := svc.GetFreeAgents(t.Context(), "9", nil, 5, 0, tt.explicit)
					return err
				},
			} {
				if err := call(); err != nil {
					t.Errorf("%s: %v", tool, err)
					continue
				}
				sql, ok := statement.Load().(string)
				if !ok || strings.Contains(sql, "r.sf_trade_value") != tt.want {
					t.Errorf("%s: superflex values = %v, want %v: %s", tool, !tt.want, tt.want, sql)
				}
			}
			if looked := lookups.Load() > 0; looked != tt.wantLookup {
				t.Errorf("asked Sleeper for the league = %v, want %v", looked, tt.wantLookup)
			}
		})
	}
}

// A market fixes the format, also for the free agents, whose values come from
// another source.
func TestFreeAgentsTakeSuperflexFromMarket(t *testing.T) {
	db := newStagedDB(t, `[]`,
		stagedReply{"SELECT count(*)", fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"0"}}}},
		stagedReply{"JOIN player_ranking r", fakeResult{}})
	db.svc.SetLeagueFormats(map[string]models.LeagueFormat{"9": {Market: new(2)}})
	if _, err := db.svc.GetFreeAgents(t.Context(), "9", nil, 5, 0, nil); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, []string{"r.sf_trade_value"}, nil)
}

// Guessing would turn the verdict around without a sign, so the caller is told
// to say what the format is.
func TestUnknownLeagueFormatIsAnError(t *testing.T) {
	for name, reply := range map[string]string{"no such league": "null", "no lineup": `{"league_id":"9"}`, "outage": "not JSON"} {
		db := newStagedDB(t, reply)
		got, err := db.svc.EvaluateTrade(t.Context(), []string{"allen"}, nil, "9", nil)
		if err == nil || !strings.Contains(err.Error(), "superflex") {
			t.Errorf("%s: got %v, %v, want an error that names the superflex argument", name, got, err)
		}
	}
	// Without a league there is nothing to look up.
	db := newStagedDB(t, "not JSON", stagedReply{"JOIN player_ranking r", fakeResult{}})
	if _, err := db.svc.EvaluateTrade(t.Context(), []string{"allen"}, nil, "", nil); err != nil {
		t.Errorf("no league: %v", err)
	}
}
