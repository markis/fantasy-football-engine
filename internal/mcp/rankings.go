package mcp

import (
	"errors"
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
// Returns (source, market, true) on success, or ("", 0, false) if an
// explicitly-passed source or market is unknown, non-numeric, or incompatible.
func resolveRankingsSourceMarket(args map[string]any) (string, int, bool) {
	source, ok := parseOptionalSource(args)
	if !ok {
		return "", 0, false
	}
	market, hasMkt, ok := parseOptionalMarket(args)
	if !ok {
		return "", 0, false
	}

	switch {
	case source != "" && hasMkt:
		allowed, validSrc := rankingsSourceMarkets[source]
		if !validSrc || !slices.Contains(allowed, market) {
			return "", 0, false
		}
		return source, market, true
	case source != "":
		allowed, validSrc := rankingsSourceMarkets[source]
		if !validSrc || len(allowed) == 0 {
			return "", 0, false
		}
		return source, allowed[0], true
	case hasMkt:
		src, validMkt := rankingsMarketSource[market]
		if !validMkt {
			return "", 0, false
		}
		return src, market, true
	default:
		return rankingsSrcDynastyDaddy, rankingsDefaultMarket, true
	}
}

func parseOptionalSource(args map[string]any) (string, bool) {
	srcArg, hasSrc := args["source"]
	if !hasSrc || srcArg == nil {
		return "", true
	}
	s, ok := srcArg.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(s), true
}

func parseOptionalMarket(args map[string]any) (int, bool, bool) {
	if isMissingArg(args, "market") {
		return 0, false, true
	}
	m, ok := parseInt(args["market"])
	if !ok {
		return 0, false, false
	}
	return m, true, true
}
