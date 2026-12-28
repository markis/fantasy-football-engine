package query

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"ff-engine/internal/sleeper"
)

const (
	priorityLeague = `{"league_id":"lg-1","settings":{"waiver_type":0}}`
	faabLeague     = `{"league_id":"lg-1","settings":{"waiver_type":2}}`
	claimFiled     = `{"data":{"transaction":{"transaction_id":"987","type":"waiver","status":"pending"}}}`
	ownClaim       = `{"transaction_id":"987","type":"waiver","status":"pending","leg":3,"roster_ids":[4]}`
)

// waiverReplies answers as a league where the account owns roster 4. claims are the
// transactions that Sleeper lists, and reply is its answer to a mutation.
func waiverReplies(league, claims, reply string) func(string) string {
	return func(q string) string {
		switch {
		case strings.HasPrefix(q, "mutation"):
			return reply
		case strings.Contains(q, "me { user_id }"):
			return `{"data":{"me":{"user_id":"100"}}}`
		case strings.Contains(q, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":1,"owner_id":"2"},{"roster_id":4,"owner_id":"100"}]}}`
		case strings.Contains(q, "get_league("):
			return `{"data":{"league":` + league + `}}`
		default:
			return `{"data":{"transactions":[` + claims + `]}}`
		}
	}
}

func sentMutations(f *fakeGraphQL) []graphqlCall {
	var sent []graphqlCall
	for _, call := range f.recorded() {
		if strings.HasPrefix(call.query, "mutation") {
			sent = append(sent, call)
		}
	}
	return sent
}

func TestSubmitWaiverClaimValidation(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string { return `{}` })
	svc := &Service{gql: fake.client}
	for name, tc := range map[string]struct {
		req     *WaiverClaimRequest
		wantErr error
	}{
		"no request":        {nil, errClaimConfirmRequired},
		"not confirmed":     {&WaiverClaimRequest{LeagueID: "1", Add: "12502"}, errClaimConfirmRequired},
		"no league":         {&WaiverClaimRequest{LeagueID: " ", Add: "12502", Confirm: true}, errGraphQLLeagueID},
		"no add":            {&WaiverClaimRequest{LeagueID: "1", Drop: "5022", Confirm: true}, errTransactionPlayerID},
		"name to add":       {&WaiverClaimRequest{LeagueID: "1", Add: "Josh Allen", Confirm: true}, errTransactionPlayerID},
		"name to drop":      {&WaiverClaimRequest{LeagueID: "1", Add: "12502", Drop: "Josh Allen", Confirm: true}, errTransactionPlayerID},
		"added and dropped": {&WaiverClaimRequest{LeagueID: "1", Add: "12502", Drop: "12502", Confirm: true}, errTransactionOverlap},
		"negative bid":      {&WaiverClaimRequest{LeagueID: "1", Add: "12502", Bid: new(-1), Confirm: true}, errClaimBidNegative},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := svc.SubmitWaiverClaim(context.Background(), tc.req); !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

func TestSubmitWaiverClaimSendsTheLeaguesKindOfClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		league string
		req    WaiverClaimRequest
		filed  string // settings of the claim in the reply
		want   map[string]any
	}{
		"priority": {
			priorityLeague,
			WaiverClaimRequest{Add: " 12502 ", Drop: "SEA"},
			`null`,
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
				"k_drops": []any{"SEA"}, "v_drops": []any{4.0},
			},
		},
		"FAAB": {
			faabLeague,
			WaiverClaimRequest{Add: "12502", Bid: new(17)},
			`{"waiver_bid":17}`,
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
				"k_settings": []any{"waiver_bid"}, "v_settings": []any{17.0},
			},
		},
		"FAAB, bid of 0": {
			faabLeague,
			WaiverClaimRequest{Add: "12502", Bid: new(0)},
			`{"waiver_bid":0}`,
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
				"k_settings": []any{"waiver_bid"}, "v_settings": []any{0.0},
			},
		},
		"FAAB with explicit waiver_bid_min 0": {
			`{"league_id":"lg-1","settings":{"waiver_type":2,"waiver_bid_min":0}}`,
			WaiverClaimRequest{Add: "12502", Bid: new(0)},
			`{"waiver_bid":0}`,
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
				"k_settings": []any{"waiver_bid"}, "v_settings": []any{0.0},
			},
		},
		"FAAB at waiver_bid_min 1": {
			`{"league_id":"lg-1","settings":{"waiver_type":2,"waiver_bid_min":1}}`,
			WaiverClaimRequest{Add: "12502", Bid: new(1)},
			`{"waiver_bid":1}`,
			map[string]any{
				"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
				"k_settings": []any{"waiver_bid"}, "v_settings": []any{1.0},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeGraphQL(t, "tok", waiverReplies(tc.league, "",
				`{"data":{"transaction":{"transaction_id":"987","status":"pending","settings":`+tc.filed+`}}}`))
			svc := &Service{gql: fake.client}
			tc.req.LeagueID, tc.req.Confirm = "lg-1", true
			txn, err := svc.SubmitWaiverClaim(context.Background(), &tc.req)
			if err != nil {
				t.Fatalf("SubmitWaiverClaim: %v", err)
			}
			if txn.TxnID != "987" || txn.Status != "pending" {
				t.Errorf("claim: %+v", txn)
			}
			sent := sentMutations(fake)
			if len(sent) != 1 || !strings.Contains(sent[0].query, "submit_waiver_claim(") {
				t.Fatalf("want one submit_waiver_claim, got %+v", sent)
			}
			assertSameJSON(t, "variables", sent[0].variables, tc.want)
		})
	}
}

func TestSubmitWaiverClaimRefusesABidThatDoesNotFitTheLeague(t *testing.T) {
	const (
		faabMin1 = `{"league_id":"lg-1","settings":{"waiver_type":2,"waiver_bid_min":1}}`
		faabMin5 = `{"league_id":"lg-1","settings":{"waiver_type":2,"waiver_bid_min":5}}`
	)
	for name, tc := range map[string]struct {
		league   string
		bid      *int
		wantErr  error
		wantText string
	}{
		"FAAB without a bid":       {faabLeague, nil, errClaimBidRequired, "0 is a valid bid"},
		"FAAB min 1 without a bid": {faabMin1, nil, errClaimBidRequired, "minimum bid is 1"},
		"FAAB min 1 with bid of 0": {faabMin1, new(0), errClaimBidBelowMin, "of 1"},
		"FAAB min 5 with bid of 4": {faabMin5, new(4), errClaimBidBelowMin, "of 5"},
		"rolling with a bid":       {priorityLeague, new(5), errClaimBidUnused, ""},
		"reverse with a bid of 0":  {`{"league_id":"lg-1","settings":{"waiver_type":1}}`, new(0), errClaimBidUnused, ""},
		"unknown waiver type":      {`{"league_id":"lg-1","settings":{"waiver_type":9}}`, new(5), errWaiverTypeUnknown, ""},
		"no waiver type":           {`{"league_id":"lg-1","settings":{}}`, nil, errWaiverTypeUnknown, ""},
		"no settings":              {`{"league_id":"lg-1"}`, nil, errWaiverTypeUnknown, ""},
		"no league":                {`null`, nil, errWaiverTypeUnknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeGraphQL(t, "tok", waiverReplies(tc.league, "", claimFiled))
			svc := &Service{gql: fake.client}
			_, err := svc.SubmitWaiverClaim(context.Background(), &WaiverClaimRequest{
				LeagueID: "lg-1", Add: "12502", Bid: tc.bid, Confirm: true,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
			if tc.wantText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantText)) {
				t.Errorf("error %q lacks %q", err, tc.wantText)
			}
			if sent := sentMutations(fake); len(sent) != 0 {
				t.Errorf("sent %+v", sent)
			}
		})
	}
}

func TestMutationsSupportCoOwnedRosters(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(q string) string {
		switch {
		case strings.HasPrefix(q, "mutation"):
			return claimFiled
		case strings.Contains(q, "me { user_id }"):
			return `{"data":{"me":{"user_id":"100"}}}`
		case strings.Contains(q, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":1,"owner_id":"2"},{"roster_id":4,"owner_id":"3","co_owners":["100"]}]}}`
		case strings.Contains(q, "get_league("):
			return `{"data":{"league":` + priorityLeague + `}}`
		default:
			return `{"data":{"transactions":[` + ownClaim + `]}}`
		}
	})
	svc := &Service{gql: fake.client}
	if _, err := svc.SubmitWaiverClaim(context.Background(), &WaiverClaimRequest{
		LeagueID: "lg-1", Add: "12502", Confirm: true,
	}); err != nil {
		t.Fatalf("SubmitWaiverClaim on co-owned roster: %v", err)
	}
	if _, err := svc.CancelWaiverClaim(context.Background(), "lg-1", "987", true); err != nil {
		t.Fatalf("CancelWaiverClaim on co-owned roster: %v", err)
	}
	if _, err := svc.CreateLeagueTransaction(context.Background(), &TransactionRequest{
		LeagueID: "lg-1", Adds: []string{"12502"}, Confirm: true,
	}); err != nil {
		t.Fatalf("CreateLeagueTransaction on co-owned roster: %v", err)
	}
	if sent := sentMutations(fake); len(sent) != 3 {
		t.Fatalf("sent %d mutations, want 3", len(sent))
	}
}

// The claim exists by then, so the error must not invite a second one.
func TestSubmitWaiverClaimReportsABidThatWasNotRecorded(t *testing.T) {
	for _, settings := range []string{`null`, `{}`, `{"waiver_bid":0}`, `{"waiver_bid":null}`} {
		fake := newFakeGraphQL(t, "tok", waiverReplies(faabLeague, "",
			`{"data":{"transaction":{"transaction_id":"987","status":"pending","settings":`+settings+`}}}`))
		svc := &Service{gql: fake.client}
		_, err := svc.SubmitWaiverClaim(context.Background(), &WaiverClaimRequest{
			LeagueID: "lg-1", Add: "12502", Bid: new(17), Confirm: true,
		})
		if !errors.Is(err, errClaimBidNotRecorded) || errors.Is(err, errTransactionNotConfirmed) {
			t.Errorf("%s: got %v, want errClaimBidNotRecorded", settings, err)
			continue
		}
		if !strings.Contains(err.Error(), "987") || !strings.Contains(err.Error(), "17") {
			t.Errorf("%s: %q names neither the claim nor the bid", settings, err)
		}
	}
}

func TestCancelWaiverClaimUsesTheClaimsOwnWeek(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", waiverReplies(priorityLeague, ownClaim, claimFiled))
	svc := &Service{gql: fake.client}
	if _, err := svc.CancelWaiverClaim(context.Background(), "lg-1", " 987 ", true); err != nil {
		t.Fatalf("CancelWaiverClaim: %v", err)
	}
	for _, call := range fake.recorded() {
		if strings.Contains(call.query, "league_transactions(") {
			assertSameJSON(t, "filters", call.variables, map[string]any{
				"league_id": "lg-1", "type": "waiver", "status": "pending", "roster_id": 4, "limit": maxTxnLimit,
			})
		}
	}
	sent := sentMutations(fake)
	if len(sent) != 1 || !strings.Contains(sent[0].query, "cancel_waiver_claim(") {
		t.Fatalf("want one cancel_waiver_claim, got %+v", sent)
	}
	assertSameJSON(t, "variables", sent[0].variables, map[string]any{"league_id": "lg-1", "leg": 3, "transaction_id": "987"})
}

// The filters of the list are Sleeper's to apply, so each claim is checked again here.
func TestCancelWaiverClaimRefusesAnythingButAnOwnPendingClaim(t *testing.T) {
	for name, claims := range map[string]string{
		"not listed":     ``,
		"another claim":  `{"transaction_id":"988","type":"waiver","status":"pending","leg":3,"roster_ids":[4]}`,
		"another roster": `{"transaction_id":"987","type":"waiver","status":"pending","leg":3,"roster_ids":[1]}`,
		"a trade":        `{"transaction_id":"987","type":"trade","status":"pending","leg":3,"roster_ids":[4,1]}`,
		"processed":      `{"transaction_id":"987","type":"waiver","status":"complete","leg":3,"roster_ids":[4]}`,
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeGraphQL(t, "tok", waiverReplies(priorityLeague, claims, claimFiled))
			svc := &Service{gql: fake.client}
			if _, err := svc.CancelWaiverClaim(context.Background(), "lg-1", "987", true); !errors.Is(err, errClaimNotFound) {
				t.Errorf("got %v, want errClaimNotFound", err)
			}
			if sent := sentMutations(fake); len(sent) != 0 {
				t.Errorf("sent %+v", sent)
			}
		})
	}
}

// Sleeper needs the week. Nothing is sent, so the error must not call the outcome unclear.
func TestCancelWaiverClaimWithoutAWeek(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", waiverReplies(priorityLeague,
		`{"transaction_id":"987","type":"waiver","status":"pending","roster_ids":[4]}`, claimFiled))
	svc := &Service{gql: fake.client}
	_, err := svc.CancelWaiverClaim(context.Background(), "lg-1", "987", true)
	if !errors.Is(err, errClaimNoWeek) || errors.Is(err, errTransactionNotConfirmed) {
		t.Errorf("got %v, want errClaimNoWeek", err)
	}
	if sent := sentMutations(fake); len(sent) != 0 {
		t.Errorf("sent %+v", sent)
	}
}

func TestCancelWaiverClaimValidation(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string { return `{}` })
	svc := &Service{gql: fake.client}
	for name, tc := range map[string]struct {
		league, id string
		confirm    bool
		wantErr    error
	}{
		"not confirmed": {"1", "987", false, errClaimConfirmRequired},
		"no league":     {"", "987", true, errGraphQLLeagueID},
		"no id":         {"1", " ", true, errClaimIDRequired},
	} {
		if _, err := svc.CancelWaiverClaim(context.Background(), tc.league, tc.id, tc.confirm); !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: got %v, want %v", name, err, tc.wantErr)
		}
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

// waiverMutations are the two calls that change something, as an account with a claim.
var waiverMutations = map[string]func(*Service) error{
	"submit": func(svc *Service) error {
		_, err := svc.SubmitWaiverClaim(context.Background(), &WaiverClaimRequest{LeagueID: "lg-1", Add: "12502", Confirm: true})
		return err
	},
	"cancel": func(svc *Service) error {
		_, err := svc.CancelWaiverClaim(context.Background(), "lg-1", "987", true)
		return err
	},
}

// None of these replies proves that Sleeper did nothing.
func TestWaiverClaimsNotConfirmed(t *testing.T) {
	for name, run := range waiverMutations {
		for _, reply := range []string{
			`{"data":{"transaction":null}}`,
			`{"data":{"transaction":{"transaction_id":"987"}},"errors":[{"message":"boom"}]}`,
			`{"data":`,
		} {
			fake := newFakeGraphQL(t, "tok", waiverReplies(priorityLeague, ownClaim, reply))
			if err := run(&Service{gql: fake.client}); !errors.Is(err, errTransactionNotConfirmed) {
				t.Errorf("%s, %s: got %v, want errTransactionNotConfirmed", name, reply, err)
			}
			if n := len(sentMutations(fake)); n != 1 {
				t.Errorf("%s, %s: sent %d mutations, want 1", name, reply, n)
			}
		}
	}
}

func TestWaiverClaimsInvalidateTheLeaguesCache(t *testing.T) {
	for name, run := range waiverMutations {
		for _, reply := range []string{claimFiled, `{"data":`} {
			var hits atomic.Int32
			rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, `[]`)
			}))
			t.Cleanup(rest.Close)
			fake := newFakeGraphQL(t, "tok", waiverReplies(priorityLeague, ownClaim, reply))
			svc := &Service{gql: fake.client, sleeper: sleeper.New(rest.URL)}
			read := func() {
				if _, err := svc.sleeper.GetLeagueTransactions(context.Background(), "lg-1", 3); err != nil {
					t.Fatalf("GetLeagueTransactions: %v", err)
				}
			}
			read()
			if err := run(svc); (err == nil) != (reply == claimFiled) {
				t.Errorf("%s, %s: got error %v", name, reply, err)
			}
			read()
			if got := hits.Load(); got != 2 {
				t.Errorf("%s, %s: %d requests for the transactions, want a second one after the claim", name, reply, got)
			}
		}
	}
}
