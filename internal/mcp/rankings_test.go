package mcp

import (
	"errors"
	"testing"
)

func TestResolveRankingsSourceMarket(t *testing.T) {
	tests := []struct {
		name       string
		source     string
		market     *int
		wantSource string
		wantMarket int
		wantOK     bool
	}{
		{
			name:       "no args defaults to Dynasty Daddy 14",
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "source only - KeepTradeCut derives market 0",
			source:     "KeepTradeCut",
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "source only - Dynasty Daddy derives market 14",
			source:     "Dynasty Daddy",
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "source only - FantasyCalc derives market 1",
			source:     "FantasyCalc",
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "source is trimmed",
			source:     " FantasyCalc ",
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "source only - FantasyPros ECR derives market 1",
			source:     "FantasyPros ECR",
			wantSource: "FantasyPros ECR",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "market only - 0 derives KeepTradeCut",
			market:     new(0),
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "market only - 14 derives Dynasty Daddy",
			market:     new(14),
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "market only - 1 derives FantasyCalc",
			market:     new(1),
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "market only - 2 derives FantasyCalc",
			market:     new(2),
			wantSource: "FantasyCalc",
			wantMarket: 2,
			wantOK:     true,
		},
		{
			name:       "market only - 3 derives FantasyCalc",
			market:     new(3),
			wantSource: "FantasyCalc",
			wantMarket: 3,
			wantOK:     true,
		},
		{
			name:       "both given - valid combo",
			source:     "FantasyCalc",
			market:     new(2),
			wantSource: "FantasyCalc",
			wantMarket: 2,
			wantOK:     true,
		},
		{
			name:       "both given - KeepTradeCut market 0",
			source:     "KeepTradeCut",
			market:     new(0),
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:   "unknown source",
			source: "UnknownSource",
		},
		{
			name:   "unknown market",
			market: new(99),
		},
		{
			name:       "both given - FantasyPros ECR market 1",
			source:     "FantasyPros ECR",
			market:     new(1),
			wantSource: "FantasyPros ECR",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:   "both given - incompatible market for KeepTradeCut",
			source: "KeepTradeCut",
			market: new(999),
		},
		{
			name:   "both given - market belongs to different source",
			source: "KeepTradeCut",
			market: new(1),
		},
		{
			name:   "both given - incompatible market for FantasyPros ECR",
			source: "FantasyPros ECR",
			market: new(2),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, market, err := resolveRankingsSourceMarket(tt.source, tt.market)
			if ok := err == nil; ok != tt.wantOK || !ok && !errors.Is(err, errInvalidRankingsSourceMarket) {
				t.Fatalf("error = %v, want a valid pair: %v", err, tt.wantOK)
			}
			if source != tt.wantSource || market != tt.wantMarket {
				t.Errorf("got %q market %d, want %q market %d", source, market, tt.wantSource, tt.wantMarket)
			}
		})
	}
}
