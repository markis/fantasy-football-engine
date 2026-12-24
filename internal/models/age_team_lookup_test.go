package models

import "testing"

func TestAgeFactor_BandBoundaries(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		pos  string
		age  int
		want float64
	}{
		{"RB", 21, 1.0},
		{"RB", 25, 1.0}, // the upper bound belongs to the band
		{"RB", 26, 0.85},
		{"RB", 29, 0.30},
		{"RB", 30, 0.15},
		{"WR", 27, 1.0},
		{"WR", 28, 0.90},
		{"TE", 32, 0.50},
		{"TE", 33, 0.30},
		{"QB", 30, 1.0},
		{"QB", 40, 0.40},
		{"QB", 201, 0.40}, // past every band the last one applies
		{"K", 45, 1.0},    // positions without bands do not age
	} {
		if got := AgeFactor(tt.pos, &tt.age); got != tt.want {
			t.Errorf("AgeFactor(%s, %d) = %v, want %v", tt.pos, tt.age, got, tt.want)
		}
	}
	if got := AgeFactor("RB", nil); got != 1.0 {
		t.Errorf("AgeFactor(RB, unknown age) = %v, want no discount", got)
	}
}

// Getting older must never raise a player's value.
func TestAgeFactor_NeverRisesWithAge(t *testing.T) {
	t.Parallel()

	for pos := range AgeBands {
		previous := 1.0
		for age := 20; age <= 45; age++ {
			factor := AgeFactor(pos, &age)
			if factor > previous || factor <= 0 {
				t.Errorf("AgeFactor(%s, %d) = %v after %v, want a positive factor that does not rise", pos, age, factor, previous)
			}
			previous = factor
		}
	}
}

func TestTeamAbbrForName_RoundTripsEveryTeam(t *testing.T) {
	t.Parallel()

	if len(NFLTeams) != 32 {
		t.Errorf("NFLTeams has %d teams, want 32", len(NFLTeams))
	}
	for abbr, name := range NFLTeams {
		if got, ok := TeamAbbrForName(name); !ok || got != abbr {
			t.Errorf("TeamAbbrForName(%q) = %q, %v, want %q", name, got, ok, abbr)
		}
	}
	for _, name := range []string{"", "Eagles", "PHI"} {
		if got, ok := TeamAbbrForName(name); ok || got != "" {
			t.Errorf("TeamAbbrForName(%q) = %q, %v, want no match", name, got, ok)
		}
	}
}
