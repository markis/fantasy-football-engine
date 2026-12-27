package mcp

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

var errInvalidRankingsSourceMarket = errors.New("invalid source/market combination")

const (
	rankingsSrcFantasyCalc  = "FantasyCalc"
	rankingsSrcDynastyDaddy = "Dynasty Daddy"
	rankingsSrcKeepTradeCut = "KeepTradeCut"
	rankingsSrcFantasyPros  = "FantasyPros ECR"
	rankingsDefaultMarket   = 14
)

// rankingsSourceMarkets maps each rankings source name to its allowed market
// IDs, with the first entry serving as the default market when only source is
// provided.
var rankingsSourceMarkets = map[string][]int{
	rankingsSrcFantasyCalc:  {1, 2, 3},
	rankingsSrcDynastyDaddy: {14},
	rankingsSrcKeepTradeCut: {0},
	rankingsSrcFantasyPros:  {1},
}

// rankingsMarketSource maps a market id to its canonical source name.
// When multiple sources share a market (FantasyCalc and FantasyPros ECR both
// use market 1), the first registered source wins; callers wanting the other
// source must pass source explicitly.
var rankingsMarketSource = map[int]string{
	0:  rankingsSrcKeepTradeCut,
	14: rankingsSrcDynastyDaddy,
	1:  rankingsSrcFantasyCalc,
	2:  rankingsSrcFantasyCalc,
	3:  rankingsSrcFantasyCalc,
}

// resolveRankingsSourceMarket derives the (source, market) pair from the
// tool arguments using these rules:
//   - Both given: validate source is known and market belongs to source.
//   - Only source: derive default market from rankingsSourceMarkets.
//   - Only market: derive source from rankingsMarketSource.
//   - Neither: default to Dynasty Daddy, market 14.
//
// It refuses an unknown source or market, and a market of another source.
func resolveRankingsSourceMarket(source string, market *int) (string, int, error) {
	source = strings.TrimSpace(source)
	allowed, known := rankingsSourceMarkets[source]
	switch {
	case source == "" && market == nil:
		return rankingsSrcDynastyDaddy, rankingsDefaultMarket, nil
	case source == "":
		if source, known = rankingsMarketSource[*market]; known {
			return source, *market, nil
		}
		return "", 0, fmt.Errorf("%w: market=%d", errInvalidRankingsSourceMarket, *market)
	case market == nil:
		if known {
			return source, allowed[0], nil
		}
		return "", 0, fmt.Errorf("%w: source=%s", errInvalidRankingsSourceMarket, source)
	case slices.Contains(allowed, *market):
		return source, *market, nil
	}
	return "", 0, fmt.Errorf("%w: source=%s market=%d", errInvalidRankingsSourceMarket, source, *market)
}
