package models

// The zones of a dynasty team, see RankTeams.
const (
	ZoneContender   = "CONTENDER"
	ZoneWinNowAging = "WIN-NOW-AGING"
	ZoneFringe      = "FRINGE/RETOOL"
	ZoneRebuilding  = "REBUILDING"
	ZoneTanking     = "TANKING"
)

// TeamValue is what the players of a dynasty team are worth.
type TeamValue struct {
	WinNow float64 // their trade values today
	Future float64 // what AgeFactor leaves of those
}

// Add counts in one player.
func (v *TeamValue) Add(value float64, position string, age *int) {
	v.WinNow += value
	v.Future += value * AgeFactor(position, age)
}

// TeamStanding is a team's place in its league. Rank 1 is the best, and teams with
// the same value share a rank.
type TeamStanding struct {
	WinNowRank int
	FutureRank int
	Zone       string // empty if no team of the league has a value
}

// RankTeams compares the teams of one league with each other. Trade values depend
// on the source, the format and the size of the league, so a zone is a place in the
// league and not an amount:
//
//   - CONTENDER: in the top third by WinNow and in the top half by Future
//   - WIN-NOW-AGING: in the top third by WinNow, but not in the top half by Future
//   - REBUILDING: in the bottom third by WinNow, but keeping at least the share of its
//     value with age that the league keeps as a whole
//   - TANKING: in the bottom third by WinNow, and keeping less than that
//   - FRINGE/RETOOL: every other team
func RankTeams(teams []TeamValue) []TeamStanding {
	var league TeamValue
	for _, t := range teams {
		league.WinNow += t.WinNow
		league.Future += t.Future
	}
	third, half := (len(teams)+1)/3, (len(teams)+1)/2 // rounded to the nearest, and up

	standings := make([]TeamStanding, len(teams))
	for i, t := range teams {
		s := TeamStanding{WinNowRank: 1, FutureRank: 1}
		worse := 0
		for _, other := range teams {
			if other.WinNow > t.WinNow {
				s.WinNowRank++
			}
			if other.WinNow < t.WinNow {
				worse++
			}
			if other.Future > t.Future {
				s.FutureRank++
			}
		}
		if league.WinNow > 0 {
			keepsValue := t.Future > 0 && t.Future*league.WinNow >= t.WinNow*league.Future
			s.Zone = zone(s.WinNowRank <= third, worse < third, s.FutureRank <= half, keepsValue)
		}
		standings[i] = s
	}
	return standings
}

// zone names a team's place in its league. Where all teams are equal, a team is
// strong and weak at once, which makes it neither.
func zone(strong, weak, strongLater, keepsValue bool) string {
	switch {
	case strong == weak:
		return ZoneFringe
	case strong && strongLater:
		return ZoneContender
	case strong:
		return ZoneWinNowAging
	case keepsValue:
		return ZoneRebuilding
	default:
		return ZoneTanking
	}
}
