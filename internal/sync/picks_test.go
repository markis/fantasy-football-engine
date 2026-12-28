package sync

import (
	"net/http"
	"slices"
	"testing"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
	"ff-engine/internal/models"
	"ff-engine/internal/query"
)

// The rows of the feeds on 2026-12-26, cut down to the fields that matter here.
// Dynasty Daddy prices early, mid and late picks of the next three drafts and
// keeps the past one at 0. FantasyCalc has tiers for the next draft only, next to
// one price per round.
const (
	ddPickFeed = `[
		{"sleeper_id":"1","name_id":"joshallenqb","full_name":"Josh Allen","position":"QB","trade_value":7000,"sf_trade_value":9000},
		{"sleeper_id":null,"name_id":"2027early1stpi","full_name":"2027 Early 1st","position":"PI","trade_value":4796,"sf_trade_value":4043},
		{"sleeper_id":null,"name_id":"2027mid1stpi","full_name":"2027 Mid 1st","position":"PI","trade_value":3888,"sf_trade_value":3466},
		{"sleeper_id":null,"name_id":"2028late4thpi","full_name":"2028 Late 4th","position":"PI","trade_value":1129,"sf_trade_value":874},
		{"sleeper_id":null,"name_id":"2026mid1stpi","full_name":"2026 Mid 1st","position":"PI","trade_value":0,"sf_trade_value":0},
		{"sleeper_id":null,"name_id":"2026.1.9.pi","full_name":"2026 Pick 1.09","position":"PI","trade_value":0,"sf_trade_value":0},
		{"sleeper_id":null,"name_id":"2026pick101pi","full_name":"2026 pick101pi","position":"PI","trade_value":0,"sf_trade_value":0}]`
	fcPickFeed = `[
		{"player":{"name":"Josh Allen","sleeperId":"1","position":"QB"},"value":9500},
		{"player":{"name":"2027 1st (Early)","sleeperId":"FP_2027_early_0","position":"PICK"},"value":5244},
		{"player":{"name":"2027 1st (Mid)","sleeperId":"FP_2027_mid_0","position":"PICK"},"value":3453},
		{"player":{"name":"2027 1st","sleeperId":"FP_2027_1","position":"PICK"},"value":2910},
		{"player":{"name":"2028 1st","sleeperId":"FP_2028_1","position":"PICK"},"value":2390}]`
)

// syncPickFeeds runs both value syncs on the given feeds.
func syncPickFeeds(t *testing.T, pool *db.Pool, dynastyDaddy, fantasyCalc string) (*RankingsSyncResult, []FantasyCalcResult) {
	t.Helper()
	serveRankings(t, &ddURL, dynastyDaddy)
	rankings, err := NewRankingsSyncer(pool).Sync(t.Context(), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	serveRankings(t, &fcBase, fantasyCalc)
	formats, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rankings, formats
}

// The feeds have players that they know no value for at 0. That does not make them
// worthless: a trade that gives one away for a little more than nothing is no good deal.
func TestIntegration_PlayersAtZeroHaveNoValue(t *testing.T) {
	pool := dbtest.Migrated(t)
	storePlayers(t, pool, "1", "2", "3")
	// Yesterday, player 2 still had a value.
	dbtest.Exec(t, pool, `
		INSERT INTO player_ranking (player_id, trade_value, sf_trade_value)
		SELECT id, 500, 500 FROM player WHERE sleeper_player_id = '2'`)
	syncPickFeeds(t, pool, `[
		{"sleeper_id":"1","trade_value":7000,"sf_trade_value":9000},
		{"sleeper_id":"2","trade_value":0,"sf_trade_value":0},
		{"sleeper_id":"3","trade_value":"0","sf_trade_value":1439}]`, `[
		{"player":{"sleeperId":"1"},"value":9500},
		{"player":{"sleeperId":"2"},"value":0}]`)

	got := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' ', sleeper_player_id, source, COALESCE(trade_value::text, '-'), COALESCE(sf_trade_value::text, '-'))
		FROM player_ranking JOIN player ON player.id = player_id WHERE market IN (1, 14) ORDER BY 1`)
	want := []string{
		"1 Dynasty Daddy 7000 9000", "1 FantasyCalc 9500 -", "2 Dynasty Daddy - -", "2 FantasyCalc - -", "3 Dynasty Daddy - 1439",
	}
	if !slices.Equal(got, want) {
		t.Errorf("stored the values %q, want %q", got, want)
	}
	trade, err := query.New(pool, nil, nil).EvaluateTrade(t.Context(), []string{"2"}, []string{"3"}, "", new(true))
	if err != nil {
		t.Fatal(err)
	}
	if delta, ok := trade["value_delta"]; ok {
		t.Errorf("the trade has the difference %v and the verdict %q, want none without a value", delta, trade["recommendation"])
	}
}

func TestIntegration_TradePricesThePicksOfTheFeeds(t *testing.T) {
	pool := dbtest.Migrated(t)
	storePlayers(t, pool, "1")
	dbtest.Exec(t, pool, "UPDATE player SET full_name = 'Josh Allen'")
	syncPickFeeds(t, pool, ddPickFeed, fcPickFeed)

	svc := query.New(pool, nil, nil)
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"market": {Market: new(2)}, "superflex": {NumQbs: 2}, "1qb": {NumQbs: 1}})
	for _, tt := range []struct {
		leagueID, pick string
		value          int
		tier           string
		assumed        bool
	}{
		// Without a tier, a pick counts as one in the middle of its round.
		{"market", "2027 1st", 3453, "mid", true},
		{"superflex", "2027 1st", 3466, "mid", true},
		{"1qb", "2027 1st", 3888, "mid", true},
		{"market", "2027 early 1st", 5244, "early", false},
		{"superflex", "2027 Early 1st", 4043, "early", false},
		{"superflex", "2028 late 4th-round pick", 874, "late", false},
		// FantasyCalc has one price for a round of 2028, whatever the tier.
		{"market", "2028 1st", 2390, "any", false},
		{"market", "2028 early 1st", 2390, "any", false},
	} {
		got, err := svc.EvaluateTrade(t.Context(), []string{"Josh Allen"}, []string{tt.pick}, tt.leagueID, nil)
		if err != nil {
			t.Fatal(err)
		}
		items, _ := got["get"].([]map[string]any)
		if len(items) != 1 || items[0]["found"] != true || items[0]["trade_value"] != tt.value || items[0]["tier"] != tt.tier {
			t.Errorf("%s in league %s = %v, want %d as a pick of tier %s", tt.pick, tt.leagueID, items, tt.value, tt.tier)
			continue
		}
		if assumed := items[0]["tier_assumed"] == true; assumed != tt.assumed {
			t.Errorf("%s in league %s: tier_assumed = %v, want %v", tt.pick, tt.leagueID, assumed, tt.assumed)
		}
		if give, _ := got["give_total"].(int); got["get_total"] != tt.value || got["value_delta"] != give-tt.value {
			t.Errorf("%s in league %s: totals %v, want the pick to count", tt.pick, tt.leagueID, got)
		}
	}
}

func TestIntegration_PickValuesFollowTheFeed(t *testing.T) {
	pool := dbtest.Migrated(t)
	storePlayers(t, pool, "1")
	stored := func() []string {
		return dbtest.Rows[string](t, pool, `
			SELECT concat_ws(' ', source, market, season, round, tier, COALESCE(trade_value::text, '-'), COALESCE(sf_trade_value::text, '-'))
			FROM pick_value WHERE market IN (2, 14) ORDER BY source, season, round, tier`)
	}

	rankings, formats := syncPickFeeds(t, pool, ddPickFeed, fcPickFeed)
	want := []string{
		"Dynasty Daddy 14 2027 1 early 4796 4043", "Dynasty Daddy 14 2027 1 mid 3888 3466", "Dynasty Daddy 14 2028 4 late 1129 874",
		"FantasyCalc 2 2027 1 any 2910 -", "FantasyCalc 2 2027 1 early 5244 -", "FantasyCalc 2 2027 1 mid 3453 -",
		"FantasyCalc 2 2028 1 any 2390 -",
	}
	if got := stored(); !slices.Equal(got, want) {
		t.Errorf("stored picks = %q, want %q", got, want)
	}
	// Picks of a past draft are worth 0: they are gone.
	if rankings.Matched != 1 || rankings.Picks != 3 || rankings.SkippedPicks != 3 {
		t.Errorf("Dynasty Daddy: %+v, want 1 player, 3 picks and 3 without a value", *rankings)
	}
	if len(formats) != len(models.FormatCombos) || formats[0].Matched != 1 || formats[0].Picks != 4 || formats[0].Skipped != 0 {
		t.Errorf("FantasyCalc: %+v, want 1 player and 4 picks per format", formats)
	}

	// A new day: one value moved, and two picks left each feed.
	syncPickFeeds(t, pool,
		`[{"sleeper_id":"1","trade_value":7000},{"name_id":"2027mid1stpi","full_name":"2027 Mid 1st","trade_value":3900,"sf_trade_value":3500}]`,
		`[{"player":{"sleeperId":"1"},"value":9500},{"player":{"name":"2027 1st (Mid)","sleeperId":"FP_2027_mid_0"},"value":3500},
		  {"player":{"name":"2028 1st","sleeperId":"FP_2028_1"},"value":2400}]`)
	want = []string{"Dynasty Daddy 14 2027 1 mid 3900 3500", "FantasyCalc 2 2027 1 mid 3500 -", "FantasyCalc 2 2028 1 any 2400 -"}
	if got := stored(); !slices.Equal(got, want) {
		t.Errorf("stored picks = %q, want %q", got, want)
	}

	// A feed without picks says nothing about them, so the last values stay.
	syncPickFeeds(t, pool, `[{"sleeper_id":"1","trade_value":7000}]`, `[{"player":{"sleeperId":"1"},"value":9500}]`)
	if got := stored(); !slices.Equal(got, want) {
		t.Errorf("stored picks after a feed without any = %q, want %q", got, want)
	}
}

// The players are stored by then. The job still has to report that the picks are not.
func TestPickValuesThatCannotBeStoredAreAnError(t *testing.T) {
	serveRankingSource(t, &ddURL, answerRankingSource(ddPickFeed))
	serveRankingSource(t, &fcBase, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(fcPickFeed)) })
	pool, _ := newSyncPostgresScript(t, syncSQLReply{match: "INSERT INTO pick_value", fails: true})
	if got, err := NewRankingsSyncer(pool).Sync(t.Context(), 14, ""); err == nil {
		t.Errorf("Dynasty Daddy: got %+v, want an error", got)
	}
	if got, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context()); err == nil {
		t.Errorf("FantasyCalc: got %+v, want an error", got)
	}
}
