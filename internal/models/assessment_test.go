package models

import (
	"slices"
	"testing"
)

// league returns one team per win-now value. Every team keeps 90% of its value
// with age, unless kept says otherwise for its index.
func league(kept map[int]float64, winNow ...float64) []TeamValue {
	teams := make([]TeamValue, len(winNow))
	for i, value := range winNow {
		share, ok := kept[i]
		if !ok {
			share = 0.9
		}
		teams[i] = TeamValue{WinNow: value, Future: value * share}
	}
	return teams
}

func zones(teams []TeamValue) []string {
	standings := RankTeams(teams)
	names := make([]string, len(standings))
	for i, s := range standings {
		names[i] = s.Zone
	}
	return names
}

func TestTeamValueAdd(t *testing.T) {
	var team TeamValue
	team.Add(4000, "RB", new(28)) // keeps half of its value
	team.Add(6000, "QB", new(28)) // not old for a quarterback
	team.Add(500, "WR", nil)      // without an age nothing is taken off
	if want := (TeamValue{WinNow: 10500, Future: 8500}); team != want {
		t.Errorf("got %+v, want %+v", team, want)
	}
}

func TestRankTeamsZones(t *testing.T) {
	// The league as a whole keeps 86% of its value.
	teams := league(map[int]float64{3: 0.5, 8: 0.8, 9: 1, 11: 0.6},
		120e3, 110e3, 100e3, 90e3, 80e3, 70e3, 60e3, 50e3, 40e3, 30e3, 20e3, 10e3)
	want := []string{
		ZoneContender, ZoneContender, ZoneContender, ZoneWinNowAging,
		ZoneFringe, ZoneFringe, ZoneFringe, ZoneFringe,
		ZoneTanking, ZoneRebuilding, ZoneRebuilding, ZoneTanking,
	}
	if got := zones(teams); !slices.Equal(got, want) {
		t.Errorf("zones = %q, want %q", got, want)
	}
	if got := RankTeams(teams)[3]; got.WinNowRank != 4 || got.FutureRank != 7 {
		t.Errorf("old team = %+v, want rank 4 now and 7 later", got)
	}
}

// The same roster is a contender in one league and a rebuilder in another. Fixed
// cut-offs gave it the same zone in both.
func TestRankTeamsComparesWithTheLeague(t *testing.T) {
	const mine = 55e3
	weak := league(nil, mine, 45e3, 40e3, 38e3, 36e3, 34e3, 33e3, 32e3, 31e3, 30e3, 29e3, 28e3)
	strong := league(nil, mine, 95e3, 90e3, 88e3, 86e3, 84e3, 83e3, 82e3, 81e3, 80e3, 79e3, 78e3)
	if got := RankTeams(weak)[0]; got.Zone != ZoneContender || got.WinNowRank != 1 {
		t.Errorf("in a weak league: %+v, want the first of the contenders", got)
	}
	if got := RankTeams(strong)[0]; got.Zone != ZoneRebuilding || got.WinNowRank != 12 {
		t.Errorf("in a strong league: %+v, want the last team, rebuilding", got)
	}

	// Another source or format has another scale, not another order.
	scaled := make([]TeamValue, len(strong))
	for i, team := range strong {
		scaled[i] = TeamValue{WinNow: team.WinNow / 8, Future: team.Future / 8}
	}
	if got, want := RankTeams(scaled), RankTeams(strong); !slices.Equal(got, want) {
		t.Errorf("scaled values: %+v, want %+v", got, want)
	}
}

// As many teams are strong as weak, about a third of the league each.
func TestRankTeamsSplitsLeaguesOfEverySize(t *testing.T) {
	for size, want := range map[int]int{1: 0, 2: 1, 4: 1, 6: 2, 8: 3, 10: 3, 12: 4, 14: 5, 16: 5, 32: 11} {
		values := make([]float64, size)
		for i := range values {
			values[i] = float64(i+1) * 1000
		}
		var strong, weak int
		for _, zone := range zones(league(nil, values...)) {
			switch zone {
			case ZoneContender, ZoneWinNowAging:
				strong++
			case ZoneRebuilding, ZoneTanking:
				weak++
			}
		}
		if strong != want || weak != want {
			t.Errorf("%d teams: %d strong and %d weak, want %d each", size, strong, weak, want)
		}
	}
}

func TestRankTeamsTies(t *testing.T) {
	if got, want := zones(league(nil, 5000, 5000, 5000)), []string{ZoneFringe, ZoneFringe, ZoneFringe}; !slices.Equal(got, want) {
		t.Errorf("equal teams = %q, want %q", got, want)
	}
	standings := RankTeams(league(nil, 9000, 7000, 7000, 5000, 0, 0))
	ranks := make([]int, len(standings))
	for i, s := range standings {
		ranks[i] = s.WinNowRank
	}
	if want := []int{1, 2, 2, 4, 5, 5}; !slices.Equal(ranks, want) {
		t.Errorf("ranks = %v, want %v", ranks, want)
	}
	if last := standings[5]; last.Zone != ZoneTanking {
		t.Errorf("a team without value = %+v, want %s", last, ZoneTanking)
	}
}

// Before the startup draft, or without synced values, nobody is a contender.
func TestRankTeamsWithoutValues(t *testing.T) {
	for _, s := range RankTeams(make([]TeamValue, 12)) {
		if s.Zone != "" {
			t.Errorf("standing = %+v, want no zone", s)
		}
	}
	if got := RankTeams(nil); len(got) != 0 {
		t.Errorf("no teams: got %+v", got)
	}
}
