package models

import (
	"fmt"
	"testing"
)

// The label names the format, the other fields fetch it. Where they disagree, a
// league gets the values of another format.
func TestFormatCombosAreDistinctAndLabeled(t *testing.T) {
	qbs := map[int]string{1: "1QB", 2: "SF"}
	ppr := map[float64]string{0.5: "HalfPPR", 1: "PPR"}
	tep := map[string]string{"none": "none", "te++": "TEP1.0"}
	combos := map[int]FormatCombo{}
	for _, combo := range FormatCombos {
		if _, dup := combos[combo.Market]; dup {
			t.Errorf("market %d is synced twice", combo.Market)
		}
		combos[combo.Market] = combo
		if MarketLabel[combo.Market] != combo.Label {
			t.Errorf("market %d label = %q, want %q", combo.Market, MarketLabel[combo.Market], combo.Label)
		}
		format := fmt.Sprintf("%dt-%s-%s-%s", combo.Teams, qbs[combo.NumQbs], ppr[combo.PPR], tep[combo.TEP])
		if format != combo.Label {
			t.Errorf("market %d fetches %q, but its label is %q", combo.Market, format, combo.Label)
		}
	}
}

func TestAgeFactorBands(t *testing.T) {
	age := func(n int) *int { return &n }
	for _, tt := range []struct {
		pos  string
		age  *int
		want float64
	}{
		{"RB", age(25), 1},
		{"RB", age(26), 0.85},
		{"RB", age(30), 0.15},
		{"WR", age(27), 1},
		{"WR", age(28), 0.9},
		{"QB", age(30), 1},
		{"QB", age(34), 0.55},
		{"QB", age(250), 0.4},
		{"TE", nil, 1},     // unknown age
		{"K", age(40), 1},  // position without bands
		{"rb", age(40), 1}, // positions are upper case
	} {
		if got := AgeFactor(tt.pos, tt.age); got != tt.want {
			t.Errorf("AgeFactor(%s, %v) = %v, want %v", tt.pos, tt.age, got, tt.want)
		}
	}
}

func TestTeamAbbrForNameInvertsNFLTeams(t *testing.T) {
	if len(NFLTeams) != 32 {
		t.Errorf("%d teams, want 32", len(NFLTeams))
	}
	for abbr, name := range NFLTeams {
		if got, ok := TeamAbbrForName(name); !ok || got != abbr {
			t.Errorf("TeamAbbrForName(%s) = %s, %v, want %s", name, got, ok, abbr)
		}
	}
	if got, ok := TeamAbbrForName("London Monarchs"); ok || got != "" {
		t.Errorf("unknown team gave %q", got)
	}
}
