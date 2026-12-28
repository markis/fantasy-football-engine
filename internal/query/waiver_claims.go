package query

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"ff-engine/internal/sleeper"
)

var (
	errClaimConfirmRequired = errors.New("confirm must be true to submit or cancel a waiver claim")
	errClaimIDRequired      = errors.New("transaction_id is required")
	errClaimBidNegative     = errors.New("waiver_bid cannot be negative")
	errClaimBidRequired     = errors.New("this league uses FAAB: waiver_bid is required")
	errClaimBidBelowMin     = errors.New("waiver_bid is below this league's minimum FAAB bid")
	errClaimBidUnused       = errors.New("this league uses waiver priority, not FAAB: leave out waiver_bid")
	errClaimNoWeek          = errors.New("nothing was canceled: Sleeper lists the claim without its week")
	errClaimBidNotRecorded  = errors.New("the claim was filed, but Sleeper did not confirm the bid: " +
		"do not file it again, check it in Sleeper or cancel it")
	errClaimNotFound     = errors.New("no pending waiver claim of your roster has this transaction_id")
	errWaiverTypeUnknown = errors.New("cannot tell whether this league uses FAAB or waiver priority")
)

const (
	txnTypeWaiver    = "waiver"
	txnStatusPending = "pending"

	// Values of waiver_type in the settings of a league.
	waiverTypeRolling = 0
	waiverTypeReverse = 1 // reverse order of the standings
	waiverTypeFAAB    = 2
)

// WaiverClaimRequest is one claim for SubmitWaiverClaim.
type WaiverClaimRequest struct {
	LeagueID string
	Add      string
	Drop     string // optional
	Bid      *int   // required in a FAAB league (at least waiver_bid_min, 0 by default); refused in any other
	Confirm  bool   // must be true
}

// SubmitWaiverClaim files a claim for a player on waivers. The claim stays pending until
// the league processes its waivers, and may fail then. As in CreateLeagueTransaction, the
// roster is always the one that the account owns, or else co-manages.
func (s *Service) SubmitWaiverClaim(ctx context.Context, req *WaiverClaimRequest) (sleeper.Transaction, error) {
	leagueID, adds, drops, err := validateWaiverClaim(req)
	if err != nil {
		return sleeper.Transaction{}, err
	}
	client, err := s.graphqlClient(true)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	league, err := client.League(ctx, leagueID)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	settings, err := claimSettings(league.Settings, req.Bid)
	if err != nil {
		return sleeper.Transaction{}, err
	}
	rosterID, err := client.MyRosterID(ctx, leagueID)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	slog.Info("sleeper: submitting waiver claim",
		"league_id", leagueID, "roster_id", rosterID, "adds", adds, "drops", drops, "settings", settings)
	txn, err := s.confirmTransaction(leagueID, func() (sleeper.Transaction, error) {
		return client.SubmitWaiverClaim(ctx, leagueID, rosterMap(adds, rosterID), rosterMap(drops, rosterID), settings)
	})
	if err != nil {
		return sleeper.Transaction{}, err
	}
	// Sleeper documents no argument for the bid, so its reply has to prove that it took it.
	if req.Bid != nil {
		if filed, ok := txn.Settings[sleeper.SettingWaiverBid].(float64); !ok || filed != float64(*req.Bid) {
			slog.Warn("sleeper: waiver bid not recorded",
				"league_id", leagueID, "transaction_id", txn.TxnID, "bid", *req.Bid, "settings", txn.Settings)
			return sleeper.Transaction{}, fmt.Errorf("%w (transaction_id %s, bid %d, settings in the reply: %v)",
				errClaimBidNotRecorded, txn.TxnID, *req.Bid, txn.Settings)
		}
	}
	return txn, nil
}

// CancelWaiverClaim withdraws a pending claim of the roster that the account owns, or else
// co-manages. The claim is looked up first: a commissioner's token might cancel those of
// others, and Sleeper wants the week that the claim was filed in.
func (s *Service) CancelWaiverClaim(
	ctx context.Context,
	leagueID, transactionID string,
	confirm bool,
) (sleeper.Transaction, error) {
	leagueID, transactionID = strings.TrimSpace(leagueID), strings.TrimSpace(transactionID)
	switch {
	case !confirm:
		return sleeper.Transaction{}, errClaimConfirmRequired
	case leagueID == "":
		return sleeper.Transaction{}, errGraphQLLeagueID
	case transactionID == "":
		return sleeper.Transaction{}, errClaimIDRequired
	}
	client, err := s.graphqlClient(true)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	rosterID, err := client.MyRosterID(ctx, leagueID)
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	claims, err := client.LeagueTransactions(ctx, leagueID, sleeper.TransactionOptions{
		Type: txnTypeWaiver, Status: txnStatusPending, RosterID: rosterID, Limit: maxTxnLimit,
	})
	if err != nil {
		return sleeper.Transaction{}, withGraphQLErrorHint(err)
	}
	found := slices.IndexFunc(claims, func(txn sleeper.Transaction) bool {
		return string(txn.TxnID) == transactionID && txn.Type == txnTypeWaiver && txn.Status == txnStatusPending &&
			slices.Contains(txn.RosterIDs, rosterID)
	})
	if found < 0 {
		return sleeper.Transaction{}, fmt.Errorf("%w: %s", errClaimNotFound, transactionID)
	}
	leg := int(claims[found].Leg)
	if leg <= 0 {
		return sleeper.Transaction{}, fmt.Errorf("%w: %s", errClaimNoWeek, transactionID)
	}
	slog.Info("sleeper: canceling waiver claim",
		"league_id", leagueID, "roster_id", rosterID, "transaction_id", transactionID, "leg", leg)
	return s.confirmTransaction(leagueID, func() (sleeper.Transaction, error) {
		return client.CancelWaiverClaim(ctx, leagueID, leg, transactionID)
	})
}

// validateWaiverClaim checks what can be checked before any request to Sleeper. It
// returns the league and the players to add and drop.
func validateWaiverClaim(req *WaiverClaimRequest) (string, []string, []string, error) {
	if req == nil || !req.Confirm {
		return "", nil, nil, errClaimConfirmRequired
	}
	leagueID := strings.TrimSpace(req.LeagueID)
	add, drop := strings.TrimSpace(req.Add), strings.TrimSpace(req.Drop)
	switch {
	case leagueID == "":
		return "", nil, nil, errGraphQLLeagueID
	case !isPlayerID(add):
		return "", nil, nil, fmt.Errorf("%w: %q", errTransactionPlayerID, add)
	case drop != "" && !isPlayerID(drop):
		return "", nil, nil, fmt.Errorf("%w: %q", errTransactionPlayerID, drop)
	case drop == add:
		return "", nil, nil, fmt.Errorf("%w: %s", errTransactionOverlap, add)
	case req.Bid != nil && *req.Bid < 0:
		return "", nil, nil, errClaimBidNegative
	}
	var drops []string
	if drop != "" {
		drops = []string{drop}
	}
	return leagueID, []string{add}, drops, nil
}

// claimSettings returns the settings of a claim with this bid, if a claim in the league
// needs any. A bid that is missing or has no effect is refused: the caller has the wrong
// idea of the league, and the claim would not be the one it wants.
func claimSettings(league *sleeper.Settings, bid *int) (map[string]int, error) {
	if !league.Has("waiver_type") {
		return nil, errWaiverTypeUnknown
	}
	switch int(league.WaiverType) {
	case waiverTypeFAAB:
		minBid := max(0, int(league.WaiverBidMin))
		if bid == nil {
			if minBid > 0 {
				return nil, fmt.Errorf("%w (minimum bid is %d)", errClaimBidRequired, minBid)
			}
			return nil, fmt.Errorf("%w (0 is a valid bid)", errClaimBidRequired)
		}
		if *bid < minBid {
			return nil, fmt.Errorf("%w of %d (got %d)", errClaimBidBelowMin, minBid, *bid)
		}
		return map[string]int{sleeper.SettingWaiverBid: *bid}, nil
	case waiverTypeRolling, waiverTypeReverse:
		if bid != nil {
			return nil, errClaimBidUnused
		}
		return nil, nil //nolint:nilnil // a claim without a bid has no settings
	default:
		return nil, errWaiverTypeUnknown
	}
}
