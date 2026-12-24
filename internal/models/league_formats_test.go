package models

import "testing"

// A league is valued with the FantasyCalc market it maps to, so that market
// has to be synced with the league's own format. Half-PPR as 0 or 1 would
// fetch the values of another format.
func TestLeagueFormatsMatchTheirSyncedMarket(t *testing.T) {
	combos := map[int]FormatCombo{}
	for _, combo := range FormatCombos {
		if _, dup := combos[combo.Market]; dup {
			t.Errorf("market %d is synced twice", combo.Market)
		}
		combos[combo.Market] = combo
	}
	for id, league := range LeagueFormats {
		if league.Market == nil {
			continue
		}
		combo, ok := combos[*league.Market]
		if !ok {
			t.Errorf("league %s: market %d is never synced", id, *league.Market)
			continue
		}
		if league.Teams != combo.Teams || league.NumQbs != combo.NumQbs || league.PPR != combo.PPR || league.TEP != combo.TEP {
			t.Errorf("league %s is %+v but its market is %+v", id, league, combo)
		}
	}
	if ppr := combos[3].PPR; ppr != 0.5 {
		t.Errorf("market 3 (10t-SF-HalfPPR-none) has PPR %v, want 0.5", ppr)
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
