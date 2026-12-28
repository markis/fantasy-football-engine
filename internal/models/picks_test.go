package models

import "testing"

func TestParsePick(t *testing.T) {
	for name, want := range map[string]Pick{
		"2027 1st":                 {Season: 2027, Round: 1},
		"2027 early 1st":           {Season: 2027, Round: 1, Tier: PickEarly},
		"early 2027 1st":           {Season: 2027, Round: 1, Tier: PickEarly},
		"2028 Mid 2nd":             {Season: 2028, Round: 2, Tier: PickMid},  // Dynasty Daddy
		"2027 1st (Late)":          {Season: 2027, Round: 1, Tier: PickLate}, // FantasyCalc
		" 2027  first-round pick ": {Season: 2027, Round: 1},
		"a late 2029 third":        {Season: 2029, Round: 3, Tier: PickLate},
		"2027 4th rounder":         {Season: 2027, Round: 4},
		"2027 5th":                 {Season: 2027, Round: 5}, // some leagues have five rounds
		"2028 fifth-round pick":    {Season: 2028, Round: 5},
		"2027 Round 1":             {Season: 2027, Round: 1},
		"2027 round 2 draft pick":  {Season: 2027, Round: 2},
		"2027 late round 5":        {Season: 2027, Round: 5, Tier: PickLate},
		"2027 6th":                 {Season: 2027, Round: 6}, // keeper leagues draft whole rosters
		"2027 11th-round pick":     {Season: 2027, Round: 11},
		"2028 22nd":                {Season: 2028, Round: 22},
		"2027 round 13":            {Season: 2027, Round: 13},
	} {
		if got, ok := ParsePick(name); !ok || got != want {
			t.Errorf("ParsePick(%q) = %+v, %v, want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{
		"", "Josh Allen", "2027", "1st", "early 1st", "2027 pick",
		"2026 Pick 1.09", "2026 pick101pi", "2027 1.05", "2027 1.5", // one slot of a round, which no tier stands for
		"2027 1st 2nd", "2027 2028 1st", "2027 early late 1st", // two picks or a range
		"2027 1st and Drake Maye", "1927 1st", "20277 1st",
		"2027 pick 5", "2027 pick 1", "2027 #3", "2027 2", "2027 round 1 pick 5", // a slot, or nobody knows
		"2027 0th", "2027 round 0", "2027 round 05", "2027 11st", "2027 th",
	} {
		if got, ok := ParsePick(name); ok {
			t.Errorf("ParsePick(%q) = %+v, want no pick", name, got)
		}
	}
}

func TestOrdinal(t *testing.T) {
	for n, want := range map[int]string{
		1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 10: "10th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 22: "22nd", 111: "111th",
	} {
		if got := Ordinal(n); got != want {
			t.Errorf("Ordinal(%d) = %q, want %q", n, got, want)
		}
	}
}
