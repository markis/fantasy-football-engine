package sleeper

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestSubmitWaiverClaimPayload(t *testing.T) {
	for _, tc := range []struct {
		name            string
		drops, settings map[string]int
		want            map[string]any
	}{
		{"priority, no drop", nil, nil, map[string]any{
			"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
		}},
		{"bid and drop", map[string]int{"5022": 4}, map[string]int{SettingWaiverBid: 17}, map[string]any{
			"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
			"k_drops": []any{"5022"}, "v_drops": []any{4.0},
			"k_settings": []any{"waiver_bid"}, "v_settings": []any{17.0},
		}},
		{"bid of 0", nil, map[string]int{SettingWaiverBid: 0}, map[string]any{
			"league_id": "lg-1", "k_adds": []any{"12502"}, "v_adds": []any{4.0},
			"k_settings": []any{"waiver_bid"}, "v_settings": []any{0.0},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newGraphQLFake(t, "tok", ok(`{"data":{"transaction":{"transaction_id":"987","type":"waiver","status":"pending"}}}`))
			txn, err := fake.client.SubmitWaiverClaim(context.Background(), "lg-1", map[string]int{"12502": 4}, tc.drops, tc.settings)
			if err != nil {
				t.Fatalf("SubmitWaiverClaim: %v", err)
			}
			if txn.TxnID != "987" || txn.Status != "pending" {
				t.Errorf("claim decoded as %+v", txn)
			}
			calls := fake.recorded()
			if len(calls) != 1 || !strings.Contains(calls[0].query, "submit_waiver_claim(") {
				t.Fatalf("want one submit_waiver_claim, got %+v", calls)
			}
			if !equalJSON(calls[0].variables, tc.want) {
				t.Errorf("variables: got %v, want %v", calls[0].variables, tc.want)
			}
		})
	}
}

func TestCancelWaiverClaimPayload(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"transaction":{"transaction_id":"987"}}}`))
	if _, err := fake.client.CancelWaiverClaim(context.Background(), "lg-1", 3, "987"); err != nil {
		t.Fatalf("CancelWaiverClaim: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].query, "cancel_waiver_claim(") {
		t.Fatalf("want one cancel_waiver_claim, got %+v", calls)
	}
	if want := map[string]any{"league_id": "lg-1", "leg": 3.0, "transaction_id": "987"}; !equalJSON(calls[0].variables, want) {
		t.Errorf("variables: got %v, want %v", calls[0].variables, want)
	}
}

func TestLeagueReadsTheWaiverType(t *testing.T) {
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"league":{"league_id":"lg-1","settings":{"waiver_type":2}}}}`))
	league, err := fake.client.League(context.Background(), "lg-1")
	if err != nil {
		t.Fatalf("League: %v", err)
	}
	if league.Settings == nil || league.Settings.WaiverType != 2 {
		t.Errorf("settings: got %+v", league.Settings)
	}
}

func TestWaiverClaimsValidateFirst(t *testing.T) {
	ctx, adds := context.Background(), map[string]int{"12502": 4}
	for _, tc := range []struct {
		name, token string
		call        func(*GraphQLClient) error
		wantErr     error
	}{
		{"submit without league", "tok", func(c *GraphQLClient) error {
			_, err := c.SubmitWaiverClaim(ctx, "", adds, nil, nil)
			return err
		}, errLeagueIDRequired},
		{"submit without add", "tok", func(c *GraphQLClient) error {
			_, err := c.SubmitWaiverClaim(ctx, "1", nil, adds, nil)
			return err
		}, errClaimEmpty},
		{"submit without token", "", func(c *GraphQLClient) error {
			_, err := c.SubmitWaiverClaim(ctx, "1", adds, nil, nil)
			return err
		}, ErrGraphQLTokenMissing},
		{"cancel without league", "tok", func(c *GraphQLClient) error {
			_, err := c.CancelWaiverClaim(ctx, "", 3, "987")
			return err
		}, errLeagueIDRequired},
		{"cancel without week", "tok", func(c *GraphQLClient) error {
			_, err := c.CancelWaiverClaim(ctx, "1", 0, "987")
			return err
		}, errWeekRequired},
		{"cancel without id", "tok", func(c *GraphQLClient) error {
			_, err := c.CancelWaiverClaim(ctx, "1", 3, "")
			return err
		}, errTxnIDRequired},
		{"cancel without token", "", func(c *GraphQLClient) error {
			_, err := c.CancelWaiverClaim(ctx, "1", 3, "987")
			return err
		}, ErrGraphQLTokenMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newGraphQLFake(t, tc.token, ok(`{}`))
			if err := tc.call(fake.client); !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
			if n := len(fake.recorded()); n != 0 {
				t.Errorf("want no request sent, got %d", n)
			}
		})
	}
}

// After a failure Sleeper may have carried out the mutation all the same.
func TestFailedWaiverClaimsAreNotRetried(t *testing.T) {
	fake := newGraphQLFake(t, "tok", func(string) (int, string) { return http.StatusBadGateway, "bad gateway" })
	if _, err := fake.client.SubmitWaiverClaim(context.Background(), "1", map[string]int{"2": 4}, nil, nil); !errors.Is(err, errGraphQLHTTP) {
		t.Errorf("submit: got %v, want an HTTP error", err)
	}
	if _, err := fake.client.CancelWaiverClaim(context.Background(), "1", 3, "987"); !errors.Is(err, errGraphQLHTTP) {
		t.Errorf("cancel: got %v, want an HTTP error", err)
	}
	if n := len(fake.recorded()); n != 2 {
		t.Errorf("want one request per call, got %d", n)
	}
}
