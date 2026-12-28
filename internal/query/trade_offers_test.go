package query

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// tradingSleeper is a fake Sleeper with the league of tradeLeagueFields. Like the real one, it
// keeps an offer and lists it from then on, whatever happens to its reply.
type tradingSleeper struct {
	*fakeGraphQL
	mu     sync.Mutex
	fields map[string]string // what is different in the league
	offers []map[string]any  // that it got

	answer   func(offer map[string]any) string // the reply to an offer, if not the offer itself
	withdraw string                            // the reply to a withdrawal, if it does not work
}

func (f *tradingSleeper) respond(query string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(query, "propose_trade("):
		calls := f.recorded()
		sent := calls[len(calls)-1].variables
		offer := map[string]any{
			"transaction_id": "987", "type": "trade", "status": "proposed", "creator": "100", "leg": 13, "settings": nil,
			"roster_ids": []int{1, 2}, // all offers in these tests go to alice
			"adds":       zipped(sent["k_adds"], sent["v_adds"]), "drops": zipped(sent["k_drops"], sent["v_drops"]),
			"draft_picks": sent["draft_picks"], "waiver_budget": sent["waiver_budget"],
		}
		f.offers = append(f.offers, offer)
		if f.answer != nil {
			return f.answer(maps.Clone(offer))
		}
		return transactionReply(offer)
	case strings.Contains(query, "reject_trade("):
		if f.withdraw != "" {
			return f.withdraw
		}
		f.offers = nil
		return transactionReply(map[string]any{"transaction_id": "987", "type": "trade", "status": "rejected"})
	default:
		fields := maps.Clone(f.fields)
		if len(f.offers) > 0 {
			fields = map[string]string{"open": toJSON(f.offers)}
		}
		return tradeLeagueReply(fields)
	}
}

func zipped(keys, values any) map[string]any {
	zip := map[string]any{}
	list, _ := values.([]any)
	for i, key := range keys.([]any) {
		zip[key.(string)] = list[i]
	}
	return zip
}

func toJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func transactionReply(txn map[string]any) string {
	return `{"data":{"transaction":` + toJSON(txn) + `}}`
}

// sent returns the variables of the requests that change something, by the name of the mutation.
func (f *tradingSleeper) sent() map[string][]map[string]any {
	sent := map[string][]map[string]any{}
	for _, call := range sentMutations(f.fakeGraphQL) {
		name := regexp.MustCompile(`transaction: (\w+)`).FindStringSubmatch(call.query)[1]
		sent[name] = append(sent[name], call.variables)
	}
	return sent
}

// newTradeService returns a service that knows the players of the two teams that trade, Owner
// and alice, and prices some picks.
func newTradeService(t *testing.T, fields map[string]string) (*Service, *tradingSleeper) {
	t.Helper()
	player := func(n int, id, name, position, team, value string) []string {
		return []string{
			id, name, position, team, "Active", "t", "26", "4", position, "NULL", "NULL", "NULL", strconv.Itoa(n), "t", value,
		}
	}
	pick := func(season, round, value string) stagedReply {
		return stagedReply{"r.season = '" + season + "' AND r.round = '" + round + "'", fakeResult{
			types: []uint32{pgtype.TextOID, pgtype.Int4OID}, rows: [][]string{{"mid", value}},
		}}
	}
	tier := func(tier, value string) stagedReply { // of a first in 2028
		return stagedReply{"r.season = '2028' AND r.round = '1' AND r.tier IN ( '" + tier + "'", fakeResult{
			types: []uint32{pgtype.TextOID, pgtype.Int4OID}, rows: [][]string{{tier, value}},
		}}
	}
	db := newStagedDB(t, "",
		stagedReply{"'{11,12,13,14,15,BUF}'", fakeResult{types: playerMatchTypes, rows: [][]string{
			player(0, "11", "D'Andre Swift", "RB", "CHI", "2100"),
			player(1, "12", "Justin Jefferson", "WR", "MIN", "8000"),
			player(2, "13", "Justin Jefferson", "LB", "CLE", "NULL"),
			player(3, "14", "Marvin Harrison", "WR", "ARI", "4000"),
			// 15 is so new that nobody knows them yet.
			player(5, "BUF", "Buffalo Bills", "DEF", "BUF", "NULL"),
		}}},
		stagedReply{"'{21,22,23,24}'", fakeResult{types: playerMatchTypes, rows: [][]string{
			player(0, "21", "Amon-Ra St. Brown", "WR", "DET", "7000"),
			player(1, "22", "Chase Brown", "RB", "CIN", "3500"),
			player(2, "23", "Ja'Marr Chase", "WR", "CIN", "9000"),
			player(3, "24", "Trebor Peña", "WR", "JAX", "NULL"),
		}}},
		tier("early", "5000"), tier("late", "2500"),
		pick("2027", "1", "2900"), pick("2027", "2", "1568"), pick("2027", "3", "1000"),
		pick("2029", "1", "2000"), pick("2029", "2", "1999"),
		stagedReply{"FROM pick_value r", fakeResult{types: []uint32{pgtype.TextOID, pgtype.Int4OID}}},
		stagedReply{"FROM player p WHERE p.sleeper_player_id = ANY(", fakeResult{types: playerRowTypes, rows: [][]string{
			player(0, "11", "D'Andre Swift", "RB", "CHI", "")[:len(playerRowTypes)],
			player(0, "21", "Amon-Ra St. Brown", "WR", "DET", "")[:len(playerRowTypes)],
			player(0, "31", "Drake Maye", "QB", "NE", "")[:len(playerRowTypes)],
		}}},
		stagedReply{"SELECT max(COALESCE(data_date", fakeResult{types: []uint32{pgtype.DateOID}, rows: [][]string{{"2026-12-28"}}}},
	)
	fake := &tradingSleeper{fields: fields}
	fake.fakeGraphQL = newFakeGraphQL(t, "tok", fake.respond)
	db.svc.SetSleeperGraphQL(fake.client)
	db.svc.SetLeagueFormats(map[string]models.LeagueFormat{"lg-1": {Market: new(2), NumQbs: 2}})
	return db.svc, fake
}

func tradeWith(partner, give, get string) *TradeOfferRequest {
	return &TradeOfferRequest{
		LeagueID: "lg-1", Partner: partner, Give: strings.Split(give, ", "), Get: strings.Split(get, ", "),
	}
}

func tradeWithAlice(give, get string) *TradeOfferRequest {
	return tradeWith("alice", give, get)
}

// preview returns the preview of an offer, and copies its code to the request.
func preview(t *testing.T, svc *Service, req *TradeOfferRequest) map[string]any {
	t.Helper()
	got, err := svc.PreviewTrade(t.Context(), req)
	if err != nil {
		t.Fatalf("%v for %v: %v", req.Give, req.Get, err)
	}
	req.PreviewCode = strField(got, "preview_code")
	return got
}

func TestPreviewTradeNamesEverything(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("d'andre swift, 2027 1st", "21, 2027 2nd (bob)")
	req.LeagueID, req.Partner = " lg-1 ", " ALICE "
	got := preview(t, svc, req)
	if !regexp.MustCompile(`^[0-9a-f]{10}$`).MatchString(req.PreviewCode) {
		t.Errorf("got the code %q", req.PreviewCode)
	}
	delete(got, "preview_code")
	assertSameJSON(t, "preview", got, map[string]any{
		"league_id": "lg-1", "league": "Test Dynasty", "you": "Owner", "partner": "alice",
		"give": []map[string]any{
			{"player_id": "11", "full_name": "D'Andre Swift", "position": "RB", "team": "CHI", "trade_value": 2100},
			{"name": "2027 1st (alice)", "original_owner": "alice", "tier": "mid", "tier_assumed": true, "trade_value": 2900},
		},
		"get": []map[string]any{
			{"player_id": "21", "full_name": "Amon-Ra St. Brown", "position": "WR", "team": "DET", "trade_value": 7000},
			{"name": "2027 2nd (Bob)", "original_owner": "Bob", "tier": "mid", "tier_assumed": true, "trade_value": 1568},
		},
		"give_total": 5000, "get_total": 8568, "value_delta": -3568, "recommendation": "good deal for you",
		"source": "FantasyCalc", "format": "superflex", "as_of": "2026-12-28",
	})
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("a preview sent %v", sent)
	}

	// The code stands for the trade, not for how the caller writes it.
	same := tradeWithAlice("2027 1st (Alice's (Aces)), 11", "2027 2nd (roster 3), St. Brown")
	preview(t, svc, same)
	if same.PreviewCode != req.PreviewCode {
		t.Errorf("got the codes %s and %s for the same trade", req.PreviewCode, same.PreviewCode)
	}
}

func TestPreviewTradeFindsPlayersOfTheTeam(t *testing.T) {
	svc, _ := newTradeService(t, nil)
	for ref, want := range map[string]string{
		"11": "11", "D'Andre Swift": "11", " dandre SWIFT ": "11", "Swift": "11", "D'Andre": "11",
		"Marvin Harrison Jr.": "14", "BUF": "BUF", "buf": "BUF", "Buffalo Bills": "BUF", "bills": "BUF",
		"13": "13", // the id tells the two called Justin Jefferson apart
	} {
		got := preview(t, svc, tradeWithAlice(ref, "21"))
		if items, _ := got["give"].([]map[string]any); len(items) != 1 || items[0][colPlayerID] != want {
			t.Errorf("%q: got %v, want player %s", ref, items, want)
		}
	}
	for ref, want := range map[string]string{
		"St. Brown": "21", "amon ra": "21", "JaMarr Chase": "23", "jamarr": "23", "Trebor Pena": "24", "Chase Brown": "22",
	} {
		got := preview(t, svc, tradeWithAlice("11", ref))
		if items, _ := got["get"].([]map[string]any); len(items) != 1 || items[0][colPlayerID] != want {
			t.Errorf("%q: got %v, want player %s", ref, items, want)
		}
	}
}

func TestPreviewTradeRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		req  *TradeOfferRequest
		want []string // parts of the error
	}{
		"player of the other team": {tradeWithAlice("Amon-Ra St. Brown", "22"), []string{"Owner", `"Amon-Ra St. Brown"`}},
		"id of the other team":     {tradeWithAlice("11", "12"), []string{"alice", `"12"`}},
		"name that two have":       {tradeWithAlice("Justin Jefferson", "21"), []string{"WR, MIN, id 12", "LB, CLE, id 13"}},
		"part of two names":        {tradeWithAlice("11", "Brown"), []string{"Amon-Ra St. Brown", "Chase Brown"}},
		"part of a word":           {tradeWithAlice("Swi", "21"), []string{`"Swi"`}},
		"pick in other words":      {tradeWithAlice("alice's 2027 1st", "21"), []string{`"2027 2nd (alice)"`}}, // how to write one
		"no letters":               {tradeWithAlice("?", "21"), []string{`"?"`}},
		"player without a name":    {tradeWithAlice("15", "21"), []string{"15", "name"}},
		"player twice":             {tradeWithAlice("11, 14, D'Andre Swift", "21"), []string{"D'Andre Swift", "twice"}},
		"pick twice":               {tradeWithAlice("2027 1st, 2027 1st (alice)", "21"), []string{"2027 1st (alice)", "twice"}},
		"pick of another team":     {tradeWithAlice("2027 1st (Bob)", "21"), []string{"Owner", "2027 1st (Bob)"}},
		"one of several picks":     {tradeWithAlice("11", "2027 2nd"), []string{`"2027 2nd (alice)"`, `"2027 2nd (Bob)"`}},
		"own team":                 {tradeWith("Home Team", "11", "14"), []string{"own team"}},
		"unknown partner":          {tradeWith("dave", "11", "14"), []string{`"dave"`, "alice"}},
	} {
		svc, fake := newTradeService(t, nil)
		got, err := svc.PreviewTrade(t.Context(), tc.req)
		if err == nil {
			t.Errorf("%s: got %v, want an error", name, got)
			continue
		}
		for _, part := range tc.want {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: got the error %q, want one with %s", name, err, part)
			}
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

// What is missing in the request shows without asking Sleeper.
func TestTradeOfferValidation(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	for name, tc := range map[string]struct {
		change func(*TradeOfferRequest)
		want   error
	}{
		"no league":     {func(req *TradeOfferRequest) { req.LeagueID = " " }, errGraphQLLeagueID},
		"no partner":    {func(req *TradeOfferRequest) { req.Partner = "" }, errOfferPartnerRequired},
		"nothing given": {func(req *TradeOfferRequest) { req.Give = nil }, errOfferOneSided},
		"nothing back":  {func(req *TradeOfferRequest) { req.Get = []string{} }, errOfferOneSided},
		// Left out, it would make the offer another one than the caller thinks.
		"blank item": {func(req *TradeOfferRequest) { req.Get = []string{"21", " "} }, errOfferItem},
	} {
		req := tradeWithAlice("11", "21")
		req.PreviewCode = "0123456789"
		tc.change(req)
		if got, err := svc.PreviewTrade(t.Context(), req); !errors.Is(err, tc.want) {
			t.Errorf("preview, %s: got %v with error %v, want %v", name, got, err, tc.want)
		}
		if got, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, tc.want) {
			t.Errorf("propose, %s: got %v with error %v, want %v", name, got, err, tc.want)
		}
	}
	if got, err := svc.ProposeTrade(t.Context(), tradeWithAlice("11", "21")); !errors.Is(err, errOfferCodeRequired) {
		t.Errorf("no code: got %v with error %v", got, err)
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

func TestPreviewTradeWarnsAndBlocks(t *testing.T) {
	const swift = `"adds":{"11":3},"drops":{"11":1}`
	sameTrade := func(status, creator, more string) string {
		return openTrade("555", status, creator, "[1,2]",
			`"adds":{"11":2,"21":1},"drops":{"11":1,"21":2},"draft_picks":["2,2027,1,2,1"]`+more)
	}
	league := func(status string) string {
		return `{"league_id":"lg-1","name":"Test Dynasty","sport":"nfl","season":"2026","status":` + status + `}`
	}
	newSeason := func(status string) string {
		return `{"league_id":"lg-1","name":"Test Dynasty","sport":"nfl","season":"2027","previous_league_id":"7","status":"` + status +
			`","settings":{"type":2,"pick_trading":1}}`
	}
	const samePlayers = `"adds":{"11":2,"21":1},"drops":{"11":1,"21":2}`
	for name, tc := range map[string]struct {
		field, value  string
		warns, blocks []string // parts of the texts, none if there is no text
	}{
		"nothing open": {"open", ``, nil, nil},
		"in another offer of the user": {
			"open", openTrade("555", "proposed", "100", "[1,3]", swift), []string{"D'Andre Swift", "your open offer 555 to Bob"}, nil,
		},
		"in an offer from another team": {
			"open", openTrade("555", "proposed", "300", "[3,1]", swift), []string{"D'Andre Swift", "open offer 555 from Bob"}, nil,
		},
		"in a trade in review": {
			"open", openTrade("555", "pending", "300", "[3,1]", swift), []string{"D'Andre Swift", "accepted trade 555 between Bob and Owner"}, nil,
		},
		"pick in another offer": {
			"open", openTrade("555", "proposed", "100", "[1,3]", `"adds":null,"drops":null,"draft_picks":["2,2027,1,3,1"]`),
			[]string{"2027 1st (alice)", "your open offer 555 to Bob"},
			nil,
		},
		"another pick of the round": {
			"open", openTrade("555", "proposed", "100", "[1,3]", `"adds":null,"drops":null,"draft_picks":["1,2027,1,3,1"]`), nil, nil,
		},
		"in an offer that expired": {
			"open", openTrade("555", "proposed", "100", "[1,3]", swift+`,"settings":{"expires_at":1700000000}`), nil, nil,
		},
		"open already":           {"open", sameTrade("proposed", "100", ""), nil, []string{"your open offer 555 to alice"}},
		"offered by the partner": {"open", sameTrade("proposed", "200", ""), nil, []string{"open offer 555 from alice", "you can accept"}},
		"accepted already":       {"open", sameTrade("pending", "100", ""), nil, []string{"accepted trade 555"}},
		"the same, but expired":  {"open", sameTrade("proposed", "100", `,"settings":{"expires_at":1700000000}`), nil, nil},
		"the same with FAAB":     {"open", sameTrade("proposed", "100", `,"waiver_budget":["1,2,5"]`), []string{"555"}, nil},
		// The app still offers trades then, but the help of Sleeper says that they are lost.
		"season over": {"league", league(`"complete","settings":{"type":2,"pick_trading":1}`), []string{"lost", "in the renewed league"}, nil},
		"season over, no more": {
			"league", league(`"complete","settings":{"type":2,"disable_trades":1,"pick_trading":1}`), []string{"lost"}, []string{"disabled"},
		},
		"draft under way": {
			"league", newSeason("drafting"), []string{"draft", "2027 1st (alice)", "in the Sleeper app"}, nil,
		},
		"draft to come":                     {"league", newSeason("pre_draft"), nil, nil},
		"draft of another season under way": {"league", league(`"drafting","settings":{"type":2,"pick_trading":1}`), nil, nil},
		// It may be the same, and nobody can tell here.
		"unreadable pick, else the same": {
			"open", openTrade("555", "proposed", "100", "[1,2]", samePlayers+`,"draft_picks":["2,2027,1,2,1,0"]`),
			nil,
			[]string{"may be there already", "your open offer 555 to alice", "Sleeper app"},
		},
		"unreadable pick, else the same with FAAB": {
			"open", openTrade("555", "proposed", "100", "[1,2]", samePlayers+`,"draft_picks":["2,2027,1,2,1,0"],"waiver_budget":["1,2,5"]`),
			[]string{"D'Andre Swift", "a pick may also be in your open offer 555 to alice"},
			nil,
		},
		"unreadable pick on top of the same": {
			"open", openTrade("555", "proposed", "100", "[1,2]", samePlayers+`,"draft_picks":["2,2027,1,2,1","2,2028,1,2,1,0"]`),
			[]string{"D'Andre Swift", "2027 1st (alice)", "a pick may also be in your open offer 555 to alice"},
			nil,
		},
		"unreadable picks, one too many": {
			"open", openTrade("555", "proposed", "100", "[1,2]", samePlayers+`,"draft_picks":["2,2027,1,2,1,0","?"]`),
			[]string{"D'Andre Swift", "a pick may also be in your open offer 555 to alice"},
			nil,
		},
		"unreadable pick, one player less": {
			"open", openTrade("555", "proposed", "100", "[1,2]", `"adds":{"21":1},"drops":{"21":2},"draft_picks":["2,2027,1,2,1,0"]`),
			[]string{"a pick may also be in your open offer 555 to alice"},
			nil,
		},
		"unreadable picks instead of a player": {
			"open", openTrade("555", "proposed", "100", "[1,2]", `"adds":{"21":1},"drops":{"21":2},"draft_picks":["?","?","?"]`),
			[]string{"a pick may also be in your open offer 555 to alice"},
			nil,
		},
		"unreadable pick, other players": {
			"open", openTrade("555", "proposed", "300", "[3,1]", `"adds":{"31":1},"drops":{"31":3},"draft_picks":["2,2027,1,3,1,0"]`),
			[]string{"open offer 555 from Bob", "2,2027,1,3,1,0"},
			nil,
		},
		"unreadable pick between others": {
			"open", openTrade("555", "proposed", "300", "[3,4]", `"adds":null,"drops":null,"draft_picks":["3,2027,1,4,3,0"]`), nil, nil,
		},
		"trade deadline has come": {
			"league", league(`"in_season","settings":{"type":2,"pick_trading":1,"trade_deadline":11,"last_scored_leg":12}`),
			nil,
			[]string{"week 11"},
		},
	} {
		value := tc.value
		if tc.field == "open" {
			value = "[" + value + "]"
		}
		svc, fake := newTradeService(t, map[string]string{tc.field: value})
		req := tradeWithAlice("11, 2027 1st", "21")
		got := preview(t, svc, req)
		warnings, _ := got["warnings"].([]string)
		blocked := strField(got, "blocked")
		for _, check := range []struct {
			what, text string
			want       []string
		}{{"warnings", strings.Join(warnings, "; "), tc.warns}, {"blocked", blocked, tc.blocks}} {
			if (check.text != "") != (check.want != nil) {
				t.Errorf("%s: got %s %q, want one with %q", name, check.what, check.text, check.want)
			}
			for _, part := range check.want {
				if !strings.Contains(check.text, part) {
					t.Errorf("%s: got %s %q, want %q in it", name, check.what, check.text, part)
				}
			}
		}
		if (blocked == "") != (req.PreviewCode != "") {
			t.Errorf("%s: got the code %q and the reason %q, want either", name, req.PreviewCode, blocked)
		}
		// Only of an offer that somebody else made.
		if strings.Contains(blocked, "you can accept") != (name == "offered by the partner") {
			t.Errorf("%s: got the reason %q", name, blocked)
		}
		if tc.blocks == nil {
			continue
		}
		req.PreviewCode = "0123456789"
		if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) || !strings.Contains(err.Error(), blocked) {
			t.Errorf("%s: sending it got the error %v, want one with %q", name, err, blocked)
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

func TestProposeTradeSendsWhatWasPreviewed(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("Swift, 2027 1st", "Chase Brown, 2027 2nd (Bob)")
	want := preview(t, svc, req)
	got, err := svc.ProposeTrade(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	delete(want, "preview_code")
	want["transaction_id"], want["status"] = "987", "proposed"
	assertSameJSON(t, "answer", got, want)
	assertSameJSON(t, "requests that change something", fake.sent(), map[string]any{"propose_trade": []any{map[string]any{
		"league_id": "lg-1", "k_adds": []any{"11", "22"}, "v_adds": []any{2, 1}, "k_drops": []any{"11", "22"}, "v_drops": []any{1, 2},
		"draft_picks": []any{"2,2027,1,2,1", "3,2027,2,1,2"}, "waiver_budget": []any{},
	}}})

	// It is open now, so a client that repeats the call does not send another one.
	if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) || !strings.Contains(err.Error(), "987") {
		t.Errorf("a second time: got %v, want an error with the open offer", err)
	}
	if n := len(fake.sent()["propose_trade"]); n != 1 {
		t.Errorf("sent the offer %d times", n)
	}
}

func TestProposeTradeRefusesAnythingButThePreview(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	seen := tradeWithAlice("11, 2029 2nd", "2029 1st")
	preview(t, svc, seen)
	for name, change := range map[string]func(*TradeOfferRequest){
		"another player":      func(req *TradeOfferRequest) { req.Give = []string{"14", "2029 2nd"} },
		"one item more":       func(req *TradeOfferRequest) { req.Get = []string{"2029 1st", "21"} },
		"one item less":       func(req *TradeOfferRequest) { req.Give = []string{"11"} },
		"another pick":        func(req *TradeOfferRequest) { req.Get = []string{"2028 1st"} },
		"another partner":     func(req *TradeOfferRequest) { req.Partner = "Bob" },
		"picks the other way": func(req *TradeOfferRequest) { req.Give, req.Get = []string{"11", "2029 1st"}, []string{"2029 2nd"} },
	} {
		changed := *seen
		change(&changed)
		right := changed
		preview(t, svc, &right)
		_, err := svc.ProposeTrade(t.Context(), &changed)
		if !errors.Is(err, errOfferChanged) {
			t.Errorf("%s: got %v, want errOfferChanged", name, err)
			continue
		}
		// With the right code in it, a model could go on without a new preview.
		if strings.Contains(err.Error(), right.PreviewCode) {
			t.Errorf("%s: the error tells the code: %v", name, err)
		}
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("sent %v", sent)
	}
}

// Two leagues can have the same roster numbers and players in them.
func TestPreviewCodeIsForOneLeague(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"lg-1": {Market: new(2), NumQbs: 2}, "lg-2": {Market: new(2), NumQbs: 2}})
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	req.LeagueID = "lg-2"
	if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferChanged) {
		t.Errorf("got %v, want errOfferChanged", err)
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("sent %v", sent)
	}
}

// The reason to ask is in the code as well. Where offers have none, only the terms tell them apart.
func TestPreviewCodeIsForTheTerms(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	seen, other := tradeWithAlice("11", "2029 1st"), tradeWithAlice("11", "2029 1st, 21")
	for _, req := range []*TradeOfferRequest{seen, other} {
		if got := preview(t, svc, req); got["needs_allow_overpay"] != nil {
			t.Fatalf("got the preview %v, want one that needs no allow_overpay", got)
		}
	}
	other.PreviewCode = seen.PreviewCode
	if _, err := svc.ProposeTrade(t.Context(), other); !errors.Is(err, errOfferChanged) {
		t.Errorf("got %v, want errOfferChanged", err)
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("sent %v", sent)
	}
}

// The code stands for the trade, also if the reason to ask names several items.
func TestPreviewCodeIsForAnyOrderOfTheItems(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("BUF, 2029 5th", "21")
	preview(t, svc, req)
	slices.Reverse(req.Give)
	req.AllowOverpay = true
	if _, err := svc.ProposeTrade(t.Context(), req); err != nil || len(fake.sent()) != 1 {
		t.Errorf("sent %v with error %v, want the offer sent", fake.sent(), err)
	}
}

// The tier of a pick is not in what is sent. With another one, the offer would need no permission.
func TestPreviewCodeIsForOneReasonToAsk(t *testing.T) {
	for _, allow := range []bool{false, true} {
		svc, fake := newTradeService(t, nil)
		seen := tradeWithAlice("2028 early 1st", "2029 2nd")
		if got := preview(t, svc, seen); !strings.Contains(strField(got, "needs_allow_overpay"), "3001") {
			t.Fatalf("got the preview %v, want one that needs allow_overpay for 3001", got)
		}
		other := tradeWithAlice("2028 late 1st", "2029 2nd")
		if got := preview(t, svc, other); got["needs_allow_overpay"] != nil {
			t.Fatalf("got the preview %v, want one that needs no allow_overpay", got)
		}
		other.PreviewCode, other.AllowOverpay = seen.PreviewCode, allow
		if _, err := svc.ProposeTrade(t.Context(), other); !errors.Is(err, errOfferChanged) {
			t.Errorf("allowed: %v: got %v, want errOfferChanged", allow, err)
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("allowed: %v: sent %v", allow, sent)
		}
	}
}

// The first of several offers for a player warns about it in the others. They stay as previewed.
func TestPreviewCodeOutlastsAWarning(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	first, second := tradeWithAlice("11", "21"), tradeWithAlice("11", "22")
	preview(t, svc, first)
	preview(t, svc, second)
	if _, err := svc.ProposeTrade(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	got, err := svc.ProposeTrade(t.Context(), second)
	if err != nil {
		t.Fatal(err)
	}
	if warnings, _ := got["warnings"].([]string); len(warnings) != 1 || !strings.Contains(warnings[0], "D'Andre Swift") {
		t.Errorf("got the warnings %v, want one about Swift", got["warnings"])
	}
	if n := len(fake.sent()["propose_trade"]); n != 2 {
		t.Errorf("sent %d offers, want 2", n)
	}
}

// Without players in them, only the teams and the readable picks tell two such trades apart.
func TestPreviewTradeOfPicksNextToOnesThatAreNotReadable(t *testing.T) {
	const given, other = `"2,2027,1,2,1"`, `"1,2028,1,2,1"` // of the two that the user has, one is in the offer
	for name, tc := range map[string]struct {
		rosters, picks         string
		wantBlocked, wantWarns bool
	}{
		"none readable":             {rosters: "[1,2]", picks: `"?","2,2027,1,2,1,0"`, wantBlocked: true},
		"the teams the other way":   {rosters: "[2,1]", picks: `"?","2,2027,1,2,1,0"`, wantBlocked: true},
		"one readable, in both":     {rosters: "[1,2]", picks: given + `,"?"`, wantBlocked: true},
		"one readable, in one only": {rosters: "[1,2]", picks: other + `,"?"`, wantWarns: true},
		"three teams":               {rosters: "[1,2,3]", picks: `"?","2,2027,1,2,1,0"`, wantWarns: true},
		"with Bob":                  {rosters: "[1,3]", picks: `"?","2,2027,1,2,1,0"`, wantWarns: true},
		"of alice":                  {rosters: "[4,2]", picks: `"?","2,2027,1,2,1,0"`, wantWarns: true},
		"between others":            {rosters: "[4,3]", picks: `"?","2,2027,1,2,1,0"`},
	} {
		svc, _ := newTradeService(t, map[string]string{
			"open": `[` + openTrade("555", "proposed", "100", tc.rosters, `"adds":null,"drops":null,"draft_picks":[`+tc.picks+`]`) + `]`,
		})
		got := preview(t, svc, tradeWithAlice("2027 1st", "2027 2nd (alice)"))
		if isBlocked := got["preview_code"] == nil; isBlocked != tc.wantBlocked {
			t.Errorf("%s: got the reason %q, want one: %v", name, got["blocked"], tc.wantBlocked)
		}
		if warnings, _ := got["warnings"].([]string); (len(warnings) > 0) != tc.wantWarns {
			t.Errorf("%s: got the warnings %q, want some: %v", name, warnings, tc.wantWarns)
		}
	}
}

// Nobody could accept it, until the commissioner gives the team to somebody.
func TestPreviewTradeBlocksATeamWithoutAnOwner(t *testing.T) {
	for _, owner := range []string{`null`, `""`, `null,"co_owners":["250"]`} {
		svc, fake := newTradeService(t, map[string]string{
			"rosters": `[{"roster_id":1,"owner_id":"100","players":["11","12","13","14","15","BUF"]},
				{"roster_id":2,"owner_id":` + owner + `,"players":["21","22","23","24"]}]`,
		})
		req := tradeWith("2", "11", "21")
		got := preview(t, svc, req)
		if blocked := strField(got, "blocked"); !strings.Contains(blocked, "roster 2 has no owner") || req.PreviewCode != "" {
			t.Errorf("owner %s: got the reason %q and the code %q", owner, blocked, req.PreviewCode)
		}
		req.PreviewCode = "0123456789"
		if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) {
			t.Errorf("owner %s: sending it got the error %v, want errOfferBlocked", owner, err)
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("owner %s: sent %v", owner, sent)
		}
	}
}

// The lineup comes with the teams and picks. Asked for a second time, it could be older, or fail
// with the advice to pass an argument that the tool does not have.
func TestPreviewTradeTakesTheFormatFromTheLineup(t *testing.T) {
	const superflex, oneQB = `["QB","RB","SUPER_FLEX"]`, `["QB","RB","FLEX"]`
	for name, tc := range map[string]struct {
		configured   *models.LeagueFormat // nil if the league is not
		lineup       string
		source, want string
	}{
		"superflex":                    {nil, superflex, srcDynastyDaddy, formatSuperflex},
		"one quarterback":              {nil, oneQB, srcDynastyDaddy, formatOneQB},
		"configured without a format":  {&models.LeagueFormat{Type: "dynasty"}, superflex, srcDynastyDaddy, formatSuperflex},
		"configured one quarterback":   {&models.LeagueFormat{NumQbs: 1}, superflex, srcDynastyDaddy, formatOneQB},
		"configured two quarterbacks":  {&models.LeagueFormat{NumQbs: 2}, oneQB, srcDynastyDaddy, formatSuperflex},
		"configured market of one":     {&models.LeagueFormat{Market: new(1)}, superflex, srcFantasyCalc, formatOneQB},
		"configured market of two":     {&models.LeagueFormat{Market: new(3)}, oneQB, srcFantasyCalc, formatSuperflex},
		"no lineup, as Sleeper's REST": {nil, `null`, srcDynastyDaddy, formatSuperflex},
	} {
		svc, _ := newTradeService(t, map[string]string{"league": `{"league_id":"lg-1","name":"Test Dynasty","sport":"nfl","season":"2026",
			"status":"in_season","roster_positions":` + tc.lineup + `,"settings":{"type":2,"pick_trading":1}}`})
		formats := map[string]models.LeagueFormat{}
		if tc.configured != nil {
			formats["lg-1"] = *tc.configured
		}
		svc.SetLeagueFormats(formats)
		if tc.lineup == `null` {
			svc.sleeper = sleeper.New(newStubServer(t, `{"league_id":"lg-1","roster_positions":`+superflex+`}`))
		}
		got := preview(t, svc, tradeWithAlice("11", "21"))
		if got["source"] != tc.source || got["format"] != tc.want {
			t.Errorf("%s: got the %v values of %v, want the %s values of %s", name, got["format"], got["source"], tc.want, tc.source)
		}
	}
}

// The values are those of dynasty leagues, where an old star is worth little.
func TestTradeInARedraftLeagueNeedsAllowOverpay(t *testing.T) {
	for kind, unclear := range map[string]bool{"0": true, "1": false, "2": false, "3": true} {
		svc, fake := newTradeService(t, map[string]string{"league": `{"league_id":"lg-1","name":"Test","sport":"nfl","season":"2026",
			"status":"in_season","settings":{"type":` + kind + `}}`})
		req := tradeWithAlice("11", "21")
		got := preview(t, svc, req)
		reason := strField(got, "needs_allow_overpay")
		if strings.Contains(reason, "dynasty") != unclear || strings.Contains(strField(got, "recommendation"), "good deal") == unclear {
			t.Errorf("type %s: got the reason %q and the recommendation %q", kind, reason, got["recommendation"])
		}
		_, err := svc.ProposeTrade(t.Context(), req)
		if errors.Is(err, errOfferOverpay) != unclear || len(fake.sent()) != 0 == unclear {
			t.Errorf("type %s: sent %v with error %v", kind, fake.sent(), err)
		}
		if !unclear {
			continue
		}
		// What is known to be too much still has to be said.
		reason = strField(preview(t, svc, tradeWithAlice("12", "22")), "needs_allow_overpay")
		if !strings.Contains(reason, "4500") || !strings.Contains(reason, "dynasty") {
			t.Errorf("type %s: got the reason %q, want one with the difference too", kind, reason)
		}
		req.AllowOverpay = true
		if _, err := svc.ProposeTrade(t.Context(), req); err != nil || len(fake.sent()) != 1 {
			t.Errorf("type %s, allowed: sent %v with error %v", kind, fake.sent(), err)
		}
	}
}

// Trade values of picks are those of rookies. In a startup draft, a first is worth far more.
func TestPreviewTradePricesOnlyRookiePicks(t *testing.T) {
	league := func(more string) map[string]string {
		return map[string]string{"picks": `[]`, "league": `{"league_id":"lg-1","name":"Test","sport":"nfl","season":"2027",` + more + `}`}
	}
	for name, tc := range map[string]struct {
		fields map[string]string
		pick   string
		value  any // of the pick, nil for none
	}{
		"startup":                 {league(`"status":"pre_draft","settings":{"type":2,"pick_trading":1}`), "2027 1st", nil},
		"startup, the year after": {league(`"status":"pre_draft","settings":{"type":2,"pick_trading":1}`), "2029 1st", 2000},
		"later draft": {
			league(`"status":"pre_draft","previous_league_id":"7","settings":{"type":2,"pick_trading":1}`), "2027 1st", 2900,
		},
		"keeper": {
			league(`"status":"pre_draft","previous_league_id":"7","roster_positions":["QB","RB"],"settings":{"type":1,"pick_trading":1}`),
			"2027 1st", nil,
		},
	} {
		svc, _ := newTradeService(t, tc.fields)
		got := preview(t, svc, tradeWithAlice(tc.pick, "21"))
		items, _ := got["give"].([]map[string]any)
		if len(items) != 1 || items[0][colTradeValue] != tc.value {
			t.Errorf("%s: got %v, want the value %v", name, items, tc.value)
		}
		if reason := strField(got, "needs_allow_overpay"); strings.Contains(reason, tc.pick) != (tc.value == nil) {
			t.Errorf("%s: got the reason %q", name, reason)
		}
	}
}

func TestProposeTradeNeedsAllowOverpay(t *testing.T) {
	for name, tc := range map[string]struct {
		give, get string
		want      []string // parts of the reason, none if the offer is fine
	}{
		"2,000 more":          {"14", "2029 1st", nil},
		"2,001 more":          {"14", "2029 2nd", []string{"2001"}},
		"less":                {"11", "21", nil},
		"no value, given":     {"BUF", "21", []string{"Buffalo Bills"}},
		"no price for a pick": {"11, 2029 5th", "21", []string{"2029 5th (Owner)"}},
		// The item without a value must not hide what is known to be too much.
		"no value, given on top of a lot": {
			"12, BUF", "2029 1st", []string{"6000", "not counting what has no trade value", "Buffalo Bills"},
		},
		"no value, received": {"2027 1st, 2027 3rd", "22, 24", nil},
		// Whatever they are worth, the user should know.
		"no value, received for a lot": {"14", "24", []string{"4000", "not counting what has no trade value"}},
	} {
		svc, fake := newTradeService(t, nil)
		req := tradeWithAlice(tc.give, tc.get)
		got := preview(t, svc, req)
		reason := strField(got, "needs_allow_overpay")
		if (reason != "") != (tc.want != nil) {
			t.Errorf("%s: got the reason %q, want one with %q", name, reason, tc.want)
		}
		_, err := svc.ProposeTrade(t.Context(), req)
		if tc.want == nil {
			if err != nil || len(fake.sent()) != 1 {
				t.Errorf("%s: sent %v with error %v, want the offer sent", name, fake.sent(), err)
			}
			continue
		}
		for _, part := range tc.want {
			if !errors.Is(err, errOfferOverpay) || !strings.Contains(err.Error(), part) || !strings.Contains(reason, part) {
				t.Errorf("%s: got the reason %q and the error %v, want %q in both", name, reason, err, part)
			}
		}
		if strings.Contains(reason, "not counting") != slices.Contains(tc.want, "not counting what has no trade value") {
			t.Errorf("%s: got the reason %q", name, reason)
		}
		if len(fake.sent()) != 0 {
			t.Errorf("%s: sent %v", name, fake.sent())
		}
		req.AllowOverpay = true
		if _, err := svc.ProposeTrade(t.Context(), req); err != nil || len(fake.sent()) != 1 {
			t.Errorf("%s, allowed: sent %v with error %v, want the offer sent", name, fake.sent(), err)
		}
	}
}

// The offer is out by then. One that is not what the user saw must not wait for an answer.
func TestProposeTradeWithdrawsWhatItCannotConfirm(t *testing.T) {
	with := func(field string, value any) func(map[string]any) string {
		return func(offer map[string]any) string {
			offer[field] = value
			return transactionReply(offer)
		}
	}
	withdrawal := map[string]any{"league_id": "lg-1", "leg": 13, "transaction_id": "987"}
	reasons := map[string]string{"pick that is not readable": "2027-1-2", "an error on top": "no settings"} // of the others: both lists
	for name, answer := range map[string]func(map[string]any) string{
		"another player":            with("adds", map[string]any{"12": 2, "21": 1}),
		"another receiver":          with("adds", map[string]any{"11": 3, "21": 1}),
		"a player is missing":       with("adds", map[string]any{"11": 2}),
		"no players":                with("adds", nil),
		"another player to drop":    with("drops", map[string]any{"11": 1, "21": 2, "14": 1}),
		"pick of another team":      with("draft_picks", []string{"1,2027,1,2,1"}),
		"pick of another round":     with("draft_picks", []string{"2,2027,2,2,1"}),
		"no pick":                   with("draft_picks", nil),
		"one pick more":             with("draft_picks", []string{"2,2027,1,2,1", "1,2028,1,2,1"}),
		"FAAB":                      with("waiver_budget", []string{"1,2,50"}),
		"FAAB in another form":      with("waiver_budget", map[string]any{"1": -50, "2": 50}),
		"pick that is not readable": with("draft_picks", []string{"2027-1-2"}),
		"not open":                  with("status", "failed"),
		"a status nobody knows":     with("status", "open"),
		"an error on top": func(offer map[string]any) string {
			return `{"data":{"transaction":` + toJSON(offer) + `},"errors":[{"message":"no settings"}]}`
		},
	} {
		svc, fake := newTradeService(t, nil)
		fake.answer = answer
		req := tradeWithAlice("11, 2027 1st", "21")
		preview(t, svc, req)
		got, err := svc.ProposeTrade(t.Context(), req)
		if !errors.Is(err, errOfferNotAsSent) || !strings.Contains(err.Error(), "was withdrawn") {
			t.Errorf("%s: got %v with error %v, want one that says it was withdrawn", name, got, err)
		}
		if !strings.Contains(err.Error(), "Do not send it again") || strings.Contains(err.Error(), "retrying") {
			t.Errorf("%s: got %v, want an error that only says not to send it again", name, err)
		}
		if reason := cmp.Or(reasons[name], `pick 2,2027,1,2,1"], got [`); !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: got %v, want %q in it", name, err, reason)
		}
		if sent := fake.sent(); len(sent["propose_trade"]) != 1 {
			t.Errorf("%s: sent %v", name, sent)
		}
		assertSameJSON(t, name, fake.sent()["reject_trade"], []any{withdrawal})
	}
}

func TestProposeTradeSaysWhenWithdrawingFails(t *testing.T) {
	const filed = `{"data":{"transaction":{"transaction_id":"987","leg":13,"status":"proposed"}}}`
	for name, tc := range map[string]struct{ answer, withdraw string }{
		"refused":               {filed, `{"data":{"transaction":null},"errors":[{"message":"too late"}]}`},
		"still open":            {filed, `{"data":{"transaction":{"transaction_id":"987","status":"proposed"}}}`},
		"accepted meanwhile":    {filed, `{"data":{"transaction":{"transaction_id":"987","status":"complete"}}}`},
		"a status nobody knows": {filed, `{"data":{"transaction":{"transaction_id":"987","status":"closed"}}}`},
		"no week":               {`{"data":{"transaction":{"transaction_id":"987","status":"proposed"}}}`, ``},
	} {
		svc, fake := newTradeService(t, nil)
		fake.answer, fake.withdraw = func(map[string]any) string { return tc.answer }, tc.withdraw
		req := tradeWithAlice("11", "21")
		preview(t, svc, req)
		_, err := svc.ProposeTrade(t.Context(), req)
		if !errors.Is(err, errOfferNotAsSent) || strings.Contains(err.Error(), "was withdrawn") {
			t.Errorf("%s: got %v, want an error that does not say it was withdrawn", name, err)
			continue
		}
		for _, part := range []string{"987", "Sleeper app", "Do not send it again"} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: got %v, want %q in it", name, err, part)
			}
		}
	}
}

// A second call would be another offer to the same manager.
func TestProposeTradeSaysThatSleeperRefused(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	fake.answer = func(map[string]any) string {
		fake.offers = nil
		return `{"data":{"transaction":null},"errors":[{"message":"Trade deadline has passed"}]}`
	}
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	_, err := svc.ProposeTrade(t.Context(), req)
	if !errors.Is(err, errOfferRefused) || !strings.Contains(err.Error(), "Trade deadline has passed") {
		t.Fatalf("got %v, want errOfferRefused with what Sleeper says", err)
	}
	if strings.Contains(err.Error(), "retrying") || !strings.Contains(err.Error(), "sleeper_pending_trades") {
		t.Errorf("got %v, want an error that says where to look, and not to retry", err)
	}
}

// Its caller has given up by then, and would not learn that it is open.
func TestProposeTradeSendsNothingTooLate(t *testing.T) {
	defer func(limit time.Duration) { offerTime = limit }(offerTime)
	offerTime = time.Millisecond
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	svc.offerMu.Lock() // for another offer
	time.AfterFunc(100*time.Millisecond, svc.offerMu.Unlock)
	if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) || !strings.Contains(err.Error(), "another offer") {
		t.Errorf("got the error %v, want errOfferBlocked because of another offer", err)
	}
	if calls := fake.recorded(); len(calls) != 1 {
		t.Errorf("sent %d requests, want only the one of the preview", len(calls))
	}
}

// Without that in it, an error leaves open whether the offer went out.
func TestProposeTradeSaysThatNothingWasSent(t *testing.T) {
	for name, tc := range map[string]struct {
		fields map[string]string
		give   string
	}{
		"league not readable": {map[string]string{"league": "null"}, "11"},
		"no such player":      {nil, "Nobody"},
	} {
		svc, fake := newTradeService(t, tc.fields)
		req := tradeWithAlice(tc.give, "21")
		req.PreviewCode = "0123456789abcdef"
		if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) || len(fake.sent()) != 0 {
			t.Errorf("%s: sent %v with the error %v, want errOfferBlocked", name, fake.sent(), err)
		}
	}
}

// The league can have been read by then, and the offer be waiting for the rate limit.
func TestProposeTradeStopsWithItsCaller(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	fake.client.SetRateLimiter(sleeper.NewRateLimiter(240)) // the offer has to wait for 250 ms
	ctx, hangUp := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer hangUp()
	if _, err := svc.ProposeTrade(ctx, req); err == nil || errors.Is(err, errOfferUnclear) {
		t.Errorf("got %v, want an error that does not leave the outcome open", err)
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("sent %v after the caller had hung up", sent)
	}
}

// The offer goes out even so. Without its caller, nobody else would look at the reply.
func TestProposeTradeChecksTheReplyWithoutItsCaller(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	ctx, hangUp := context.WithCancel(t.Context())
	fake.answer = func(offer map[string]any) string {
		hangUp()
		offer["adds"] = map[string]any{"12": 2, "21": 1}
		return transactionReply(offer)
	}
	if _, err := svc.ProposeTrade(ctx, req); !errors.Is(err, errOfferNotAsSent) {
		t.Errorf("got %v, want errOfferNotAsSent", err)
	}
	if sent := fake.sent(); len(sent["propose_trade"]) != 1 || len(sent["reject_trade"]) != 1 {
		t.Errorf("sent %v, want the offer and its withdrawal", sent)
	}
}

func TestProposeTradeUnclearOutcome(t *testing.T) {
	for name, answer := range map[string]func(map[string]any) string{
		"lost reply":        func(map[string]any) string { panic(http.ErrAbortHandler) },
		"empty reply":       func(map[string]any) string { return "" },
		"no transaction":    func(map[string]any) string { return `{"data":{"transaction":null}}` },
		"transaction id: 0": func(map[string]any) string { return `{"data":{"transaction":{"status":"proposed"}}}` },
		"the offer without its id": func(offer map[string]any) string {
			reply := maps.Clone(offer)
			delete(reply, "transaction_id")
			return transactionReply(reply)
		},
	} {
		svc, fake := newTradeService(t, nil)
		fake.answer = answer
		req := tradeWithAlice("11", "21")
		preview(t, svc, req)
		_, err := svc.ProposeTrade(t.Context(), req)
		if !errors.Is(err, errOfferUnclear) || strings.Contains(err.Error(), "retrying") {
			t.Errorf("%s: got %v, want errOfferUnclear and nothing about trying again", name, err)
			continue
		}
		for _, part := range []string{"Do not send it again", "sleeper_pending_trades", "Sleeper app"} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: got %v, want %q in it", name, err, part)
			}
		}
		// It did go out here, so trying again must not send a second one.
		if _, err := svc.ProposeTrade(t.Context(), req); !errors.Is(err, errOfferBlocked) {
			t.Errorf("%s, once more: got %v, want errOfferBlocked", name, err)
		}
		if sent := fake.sent(); len(sent) != 1 || len(sent["propose_trade"]) != 1 {
			t.Errorf("%s: sent %v, want one offer", name, sent)
		}
	}
}

func TestProposeTradeSendsOnceWhenCalledTwice(t *testing.T) {
	svc, fake := newTradeService(t, nil)
	req := tradeWithAlice("11", "21")
	preview(t, svc, req)
	var calls sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		calls.Go(func() { _, errs[i] = svc.ProposeTrade(t.Context(), req) })
	}
	calls.Wait()
	refused := slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(refused) != 3 {
		t.Errorf("got the errors %v, want one call to succeed", refused)
	}
	for _, err := range refused {
		if !errors.Is(err, errOfferBlocked) {
			t.Errorf("got %v, want errOfferBlocked", err)
		}
	}
	if n := len(fake.sent()["propose_trade"]); n != 1 {
		t.Errorf("sent the offer %d times", n)
	}
}

// openTrade is a trade as Sleeper lists it, from the first of the teams.
func openTrade(id, status, creator, rosters, more string) string {
	return `{"transaction_id":"` + id + `","type":"trade","status":"` + status + `","creator":"` + creator +
		`","leg":3,"roster_ids":` + rosters + `,` + more + `}`
}

func TestPendingTrades(t *testing.T) {
	svc, fake := newTradeService(t, map[string]string{"open": `[` + strings.Join([]string{
		openTrade("1", "proposed", "100", "[1,2]", `"created":1798000000000,"adds":{"21":1,"11":2},"drops":{"21":2,"11":1},
			"draft_picks":["2,2027,1,2,1","3,2027,2,1,2"],"waiver_budget":[]`),
		openTrade("2", "proposed", "300", "[3,1]", `"created":1798000003000,"adds":{"31":1},"drops":{"31":3},
			"draft_picks":["1,2028,1,3,1"],"waiver_budget":["1,3,15"],"settings":{"expires_at":4102444800}`),
		openTrade("3", "pending", "100", "[1,4]", `"created":1798000001000,"adds":{"15":4},"drops":{"15":1},
			"draft_picks":null,"waiver_budget":["4,1,20"]`),
		// What the other two give each other is not the user's.
		openTrade("4", "proposed", "200", "[2,1,3]", `"created":1798000002000,"adds":{"11":3,"21":1,"31":2},
			"drops":{"11":1,"21":2,"31":3},"draft_picks":["2,2028,1,3,2"],"waiver_budget":["2,3,5"]`),
		openTrade("5", "proposed", "300", "[3,2]", `"created":1798000009000,"adds":{"31":2},"drops":{"31":3}`),
		openTrade("6", "proposed", "100", "[1,2]",
			`"created":1798000009000,"adds":{"11":2},"drops":{"11":1},"settings":{"expires_at":1700000000}`),
	}, ",") + `]`})
	got, err := svc.PendingTrades(t.Context(), " lg-1 ")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "pending trades", got, []map[string]any{
		{
			"transaction_id": "2", "status": "open", "offered_by": "Bob", "can_cancel": false, "partner": "Bob",
			"give": []string{"2028 1st (Owner)", "15 FAAB"}, "get": []string{"Drake Maye"},
			"created": "2026-12-23T04:26:43Z", "expires_at": "2100-01-01T00:00:00Z",
		},
		{
			"transaction_id": "4", "status": "open", "offered_by": "alice", "can_cancel": false, "partner": "alice and Bob",
			"give": []string{"D'Andre Swift"}, "get": []string{"Amon-Ra St. Brown"}, "created": "2026-12-23T04:26:42Z",
		},
		{
			"transaction_id": "3", "status": "in_review", "offered_by": "Owner", "can_cancel": false, "partner": "carol",
			"give": []string{"player 15"}, "get": []string{"20 FAAB"}, "created": "2026-12-23T04:26:41Z",
		},
		{
			"transaction_id": "1", "status": "open", "offered_by": "Owner", "can_cancel": true, "partner": "alice",
			"give": []string{"D'Andre Swift", "2027 1st (alice)"}, "get": []string{"Amon-Ra St. Brown", "2027 2nd (Bob)"},
			"created": "2026-12-23T04:26:40Z",
		},
	})
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("listing sent %v", sent)
	}

	svc, _ = newTradeService(t, nil)
	if got, err := svc.PendingTrades(t.Context(), "lg-1"); err != nil || toJSON(got) != "[]" {
		t.Errorf("nothing open: got %s with error %v, want []", toJSON(got), err)
	}
	if got, err := svc.PendingTrades(t.Context(), " "); !errors.Is(err, errGraphQLLeagueID) {
		t.Errorf("no league: got %v with error %v", got, err)
	}
}

// One entry in a form that nobody has seen yet must not hide the other trades, nor itself.
func TestPendingTradesShowsUnknownFAAB(t *testing.T) {
	svc, _ := newTradeService(t, map[string]string{
		"open": `[` + openTrade("1", "proposed", "300", "[3,1]",
			`"adds":{"31":1},"drops":{"31":3},"waiver_budget":["1-3-15","1,3,5"]`) + `]`,
	})
	got, err := svc.PendingTrades(t.Context(), "lg-1")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "pending trades", got, []map[string]any{{
		"transaction_id": "1", "status": "open", "offered_by": "Bob", "can_cancel": false, "partner": "Bob",
		"give": []string{"5 FAAB"}, "get": []string{"Drake Maye"}, "unknown_faab": []string{"1-3-15"},
	}})
}

func TestPendingTradesShowsUnknownPicks(t *testing.T) {
	svc, fake := newTradeService(t, map[string]string{"open": `[` + strings.Join([]string{
		openTrade("1", "proposed", "300", "[3,1]", `"adds":{"31":1},"drops":{"31":3},"draft_picks":["1,2027,2,3,1","1-2028-1-3-1",null]`),
		openTrade("2", "proposed", "300", "[3,4]", `"adds":null,"drops":null,"draft_picks":["3,2027,2,4,3,0"]`),
		openTrade("987", "proposed", "100", "[1,2]", `"adds":{"11":2},"drops":{"11":1}`),
	}, ",") + `]`})
	got, err := svc.PendingTrades(t.Context(), "lg-1")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "pending trades", got, []map[string]any{
		{
			"transaction_id": "1", "status": "open", "offered_by": "Bob", "can_cancel": false, "partner": "Bob",
			"give": []string{"2027 2nd (Owner)"}, "get": []string{"Drake Maye"}, "unknown_picks": []any{"1-2028-1-3-1", nil},
		},
		{
			"transaction_id": "987", "status": "open", "offered_by": "Owner", "can_cancel": true, "partner": "alice",
			"give": []string{"D'Andre Swift"}, "get": []string{},
		},
	})
	if _, err := svc.CancelTrade(t.Context(), "lg-1", "987", true); err != nil || len(fake.sent()["reject_trade"]) != 1 {
		t.Errorf("withdrawing the own offer next to them: sent %v with error %v", fake.sent(), err)
	}
}

// CancelTrade needs the week of an offer.
func TestPendingTradesWithoutAWeekCannotBeCanceled(t *testing.T) {
	svc, _ := newTradeService(t, map[string]string{
		"open": `[{"transaction_id":"987","type":"trade","status":"proposed","creator":"100","roster_ids":[1,2]}]`,
	})
	got, err := svc.PendingTrades(t.Context(), "lg-1")
	if err != nil || len(got) != 1 || got[0]["can_cancel"] != false {
		t.Errorf("got %v with error %v, want one that cannot be canceled", got, err)
	}
}

func TestCancelTrade(t *testing.T) {
	const terms = `"adds":{"11":2},"drops":{"11":1}`
	fields := map[string]string{"open": `[` + openTrade("987", "proposed", "100", "[1,2]", terms) + `]`}
	svc, fake := newTradeService(t, fields)
	got, err := svc.CancelTrade(t.Context(), " lg-1 ", " 987 ", true)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "answer", got, map[string]any{
		"transaction_id": "987", "status": "withdrawn", "league_id": "lg-1", "league": "Test Dynasty", "partner": "alice",
	})
	assertSameJSON(t, "requests that change something", fake.sent(), map[string]any{
		"reject_trade": []any{map[string]any{"league_id": "lg-1", "leg": 3, "transaction_id": "987"}},
	})

	for reply, want := range map[string]error{
		`{"transaction_id":"987","status":"` + txnStatusCancelled + `"}`:                nil,
		`{"transaction_id":"987","status":"failed"}`:                                    nil,
		`{"transaction_id":"987","status":"rejected"},"errors":[{"message":"no push"}]`: nil,
		// The other manager was faster.
		`{"transaction_id":"987","status":"pending"}`:  errOfferAccepted,
		`{"transaction_id":"987","status":"complete"}`: errOfferAccepted,
		// The user would think that nobody can accept it any more.
		`{"transaction_id":"987","status":"proposed"}`: errOfferNotWithdrawn,
		`{"transaction_id":"987","status":"closed"}`:   errOfferNotWithdrawn,
		`{"transaction_id":"987","status":""}`:         errOfferNotWithdrawn,
		`{"transaction_id":"987","status":null}`:       errOfferNotWithdrawn,
		`{"transaction_id":"987"}`:                     errOfferNotWithdrawn,
		`null`:                                         errTransactionNotConfirmed,
		`null,"errors":[{"message":"no such offer"}]`:  errTransactionNotConfirmed,
	} {
		transaction, errs, _ := strings.Cut(reply, `,"errors"`)
		fake.withdraw = `{"data":{"transaction":` + transaction + `}`
		if errs != "" {
			fake.withdraw += `,"errors"` + errs
		}
		fake.withdraw += `}`
		got, err := svc.CancelTrade(t.Context(), "lg-1", "987", true)
		if !errors.Is(err, want) || (err == nil) != (got != nil) {
			t.Errorf("%s: got %v with error %v, want the error %v", reply, got, err, want)
		}
	}
}

// The same request to Sleeper declines the offer of somebody else.
func TestCancelTradeRefusesAnythingButAnOwnOpenOffer(t *testing.T) {
	const terms = `"adds":{"11":2},"drops":{"11":1}`
	coManaged := `[{"roster_id":1,"owner_id":"100","co_owners":["250"],"players":["11"]},{"roster_id":2,"owner_id":"200","players":["21"]}]`
	for name, tc := range map[string]struct {
		rosters, open string
		confirm       bool
		league, id    string
		want          error
		part          string // of the error
	}{
		"not confirmed": {id: "987", want: errOfferCancelConfirm},
		"no league":     {confirm: true, league: " ", id: "987", want: errGraphQLLeagueID},
		"no id":         {confirm: true, id: " ", want: errClaimIDRequired},
		"not listed":    {confirm: true, id: "988", want: errOfferNotFound, part: "988"},
		"expired": {
			open:    openTrade("987", "proposed", "100", "[1,2]", terms+`,"settings":{"expires_at":1700000000}`),
			confirm: true, id: "987", want: errOfferNotFound,
		},
		"of the partner": {
			open: openTrade("987", "proposed", "200", "[2,1]", terms), confirm: true, id: "987", want: errOfferNotOwn, part: "alice",
		},
		"of a co-manager": {
			rosters: coManaged, open: openTrade("987", "proposed", "250", "[1,2]", terms),
			confirm: true, id: "987", want: errOfferNotOwn, part: "alice_helper",
		},
		"accepted": {
			open: openTrade("987", "pending", "100", "[1,2]", terms), confirm: true, id: "987", want: errOfferAccepted, part: "alice",
		},
		"without its week": {
			open:    `{"transaction_id":"987","type":"trade","status":"proposed","creator":"100","roster_ids":[1,2],` + terms + `}`,
			confirm: true, id: "987", want: errOfferNoWeek,
		},
	} {
		if tc.open == "" {
			tc.open = openTrade("987", "proposed", "100", "[1,2]", terms)
		}
		if tc.rosters == "" {
			tc.rosters = tradeLeagueFields["rosters"]
		}
		if tc.league == "" {
			tc.league = "lg-1"
		}
		svc, fake := newTradeService(t, map[string]string{"open": `[` + tc.open + `]`, "rosters": tc.rosters})
		got, err := svc.CancelTrade(t.Context(), tc.league, tc.id, tc.confirm)
		if !errors.Is(err, tc.want) || errors.Is(err, errTransactionNotConfirmed) || !strings.Contains(err.Error(), tc.part) {
			t.Errorf("%s: got %v with error %v, want %v with %q", name, got, err, tc.want, tc.part)
		}
		if sent := fake.sent(); len(sent) != 0 {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

func TestIntegration_PreviewTrade(t *testing.T) {
	pool := newNamedPlayers(t)
	dbtest.Exec(t, pool, `INSERT INTO pick_value (source, market, season, round, tier, trade_value, sf_trade_value) VALUES
		('Dynasty Daddy', 14, 2027, 1, 'mid', 3000, 3300), ('Dynasty Daddy', 14, 2027, 2, 'any', 1500, 1600)`)
	fake := &tradingSleeper{fields: map[string]string{
		"rosters": `[{"roster_id":1,"owner_id":"100","players":["6794","13524","8138","5859","SF"]},
			{"roster_id":2,"owner_id":"200","players":["4984","7547","12500"]},{"roster_id":3,"owner_id":"300","players":[]}]`,
	}}
	fake.fakeGraphQL = newFakeGraphQL(t, "tok", fake.respond)
	svc := New(pool, nil, nil)
	svc.SetSleeperGraphQL(fake.client)
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"lg-1": {NumQbs: 2}})

	got := preview(t, svc, tradeWithAlice("James Cook, AJ Brown, 2027 1st", "Josh Allen, 2027 2nd (alice), Trebor Pena"))
	assertSameJSON(t, "give", got["give"], []map[string]any{
		{"player_id": "8138", "full_name": "James Cook III", "position": "RB", "team": "BUF", "trade_value": 5100},
		{"player_id": "5859", "full_name": "A.J. Brown", "position": "WR", "team": "PHI", "trade_value": 3500},
		{"name": "2027 1st (alice)", "original_owner": "alice", "tier": "mid", "tier_assumed": true, "trade_value": 3300},
	})
	assertSameJSON(t, "get", got["get"], []map[string]any{
		{"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "trade_value": 9100},
		{"name": "2027 2nd (alice)", "original_owner": "alice", "tier": "any", "trade_value": 1600},
		{"player_id": "12500", "full_name": "Trebor Peña", "position": "WR", "team": "JAX"},
	})
	if got["give_total"] != 11900 || got["get_total"] != 10700 || got["format"] != formatSuperflex {
		t.Errorf("got the totals %v and %v (%v)", got["give_total"], got["get_total"], got["format"])
	}
	// Both are on the team here, whatever they are worth.
	if _, err := svc.PreviewTrade(t.Context(), tradeWithAlice("Justin Jefferson", "Josh Allen")); err == nil ||
		!strings.Contains(err.Error(), "6794") || !strings.Contains(err.Error(), "13524") {
		t.Errorf("a name that two have: got %v, want an error with both", err)
	}
}
