package mcp

import (
	"testing"
)

func TestResolveRankingsSourceMarket(t *testing.T) {
	tests := []struct {
		name       string
		args       map[string]any
		wantSource string
		wantMarket int
		wantOK     bool
	}{
		{
			name:       "no args defaults to Dynasty Daddy 14",
			args:       map[string]any{},
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "source only - KeepTradeCut derives market 0",
			args:       map[string]any{"source": "KeepTradeCut"},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "source only - Dynasty Daddy derives market 14",
			args:       map[string]any{"source": "Dynasty Daddy"},
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "source only - FantasyCalc derives market 1",
			args:       map[string]any{"source": "FantasyCalc"},
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "source is trimmed",
			args:       map[string]any{"source": " FantasyCalc "},
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "source only - FantasyPros ECR derives market 1",
			args:       map[string]any{"source": "FantasyPros ECR"},
			wantSource: "FantasyPros ECR",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "market only - 0 derives KeepTradeCut",
			args:       map[string]any{"market": 0},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "market only - 14 derives Dynasty Daddy",
			args:       map[string]any{"market": 14},
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "market only - 1 derives FantasyCalc",
			args:       map[string]any{"market": 1},
			wantSource: "FantasyCalc",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "market only - 2 derives FantasyCalc",
			args:       map[string]any{"market": 2},
			wantSource: "FantasyCalc",
			wantMarket: 2,
			wantOK:     true,
		},
		{
			name:       "market only - 3 derives FantasyCalc",
			args:       map[string]any{"market": 3},
			wantSource: "FantasyCalc",
			wantMarket: 3,
			wantOK:     true,
		},
		{
			name:       "both given - valid combo",
			args:       map[string]any{"source": "FantasyCalc", "market": 2},
			wantSource: "FantasyCalc",
			wantMarket: 2,
			wantOK:     true,
		},
		{
			name:       "both given - KeepTradeCut market 0",
			args:       map[string]any{"source": "KeepTradeCut", "market": 0},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "unknown source",
			args:       map[string]any{"source": "UnknownSource"},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "unknown market",
			args:       map[string]any{"market": 99},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "source nil treated as absent",
			args:       map[string]any{"source": nil, "market": 14},
			wantSource: "Dynasty Daddy",
			wantMarket: 14,
			wantOK:     true,
		},
		{
			name:       "market nil treated as absent",
			args:       map[string]any{"source": "KeepTradeCut", "market": nil},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "market blank treated as absent",
			args:       map[string]any{"source": "KeepTradeCut", "market": ""},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "market as float64 (JSON decode)",
			args:       map[string]any{"market": float64(0)},
			wantSource: "KeepTradeCut",
			wantMarket: 0,
			wantOK:     true,
		},
		{
			name:       "both given - FantasyPros ECR market 1",
			args:       map[string]any{"source": "FantasyPros ECR", "market": 1},
			wantSource: "FantasyPros ECR",
			wantMarket: 1,
			wantOK:     true,
		},
		{
			name:       "both given - incompatible market for KeepTradeCut",
			args:       map[string]any{"source": "KeepTradeCut", "market": 999},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "both given - market belongs to different source",
			args:       map[string]any{"source": "KeepTradeCut", "market": 1},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "both given - incompatible market for FantasyPros ECR",
			args:       map[string]any{"source": "FantasyPros ECR", "market": 2},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "non-numeric market string rejected",
			args:       map[string]any{"market": "abc"},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "non-numeric market with valid source rejected",
			args:       map[string]any{"source": "KeepTradeCut", "market": "abc"},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "non-integer float market rejected",
			args:       map[string]any{"market": 1.5},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
		{
			name:       "non-string source rejected",
			args:       map[string]any{"source": 123},
			wantSource: "",
			wantMarket: 0,
			wantOK:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSource, gotMarket, gotOK := resolveRankingsSourceMarket(tt.args)
			if gotOK != tt.wantOK {
				t.Fatalf("ok = %v, want %v (source=%q market=%d)", gotOK, tt.wantOK, gotSource, gotMarket)
			}
			if !tt.wantOK {
				return
			}
			if gotSource != tt.wantSource {
				t.Errorf("source = %q, want %q", gotSource, tt.wantSource)
			}
			if gotMarket != tt.wantMarket {
				t.Errorf("market = %d, want %d", gotMarket, tt.wantMarket)
			}
		})
	}
}
