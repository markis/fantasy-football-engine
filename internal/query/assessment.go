package query

import (
	"cmp"
	"math"

	"ff-engine/internal/models"
	"ff-engine/internal/util"
)

// ageBand is how much of a roster's value its players of some ages hold.
type ageBand struct {
	Ages    string `json:"ages"`
	Players int    `json:"players"`
	Value   int    `json:"value"`
}

// unknownGroup is where a player goes who has no age or no position.
const unknownGroup = "unknown"

// ageBandLimits are the bands of a roster by the oldest age in each. The last one is
// for the players without an age.
var ageBandLimits = [...]struct {
	ages   string
	oldest int
}{{"23 and under", 23}, {"24-26", 26}, {"27-29", 29}, {"30 and over", math.MaxInt}, {ages: unknownGroup}}

// ageBandOf returns the index of the band that an age belongs to.
func ageBandOf(age *int) int {
	if age != nil {
		for i, limit := range ageBandLimits {
			if *age <= limit.oldest {
				return i
			}
		}
	}
	return len(ageBandLimits) - 1
}

// rosterValue adds up the players of one roster.
type rosterValue struct {
	total      int
	team       models.TeamValue
	byPosition map[string]int
	byAge      [len(ageBandLimits)]ageBand
}

func newRosterValue() *rosterValue {
	v := &rosterValue{byPosition: map[string]int{}}
	for i, limit := range ageBandLimits {
		v.byAge[i].Ages = limit.ages
	}
	return v
}

// add counts in a player with the value that the tools show for them.
func (v *rosterValue) add(r rosterRow, value int) {
	position := cmp.Or(util.StrOrEmpty(r.pos), unknownGroup)
	v.total += value
	v.team.Add(float64(value), position, r.age)
	v.byPosition[position] += value
	band := &v.byAge[ageBandOf(r.age)]
	band.Players++
	band.Value += value
}

// ageBands returns the bands of the roster, the youngest first. The one for unknown
// ages shows only if there are any.
func (v *rosterValue) ageBands() []ageBand {
	last := len(v.byAge) - 1
	if v.byAge[last].Players == 0 {
		return v.byAge[:last]
	}
	return v.byAge[:]
}

// addStandings adds to every team of a dynasty league what it is worth today and
// after its players have aged, and where that puts it among the others, see
// models.RankTeams. Without any values there is nothing to compare, so no zone.
func addStandings(items []map[string]any, teams []models.TeamValue) {
	for i, standing := range models.RankTeams(teams) {
		items[i]["win_now"] = int(teams[i].WinNow)
		items[i]["future"] = int(math.Round(teams[i].Future))
		if standing.Zone == "" {
			continue
		}
		items[i]["win_now_rank"] = standing.WinNowRank
		items[i]["future_rank"] = standing.FutureRank
		items[i]["teams"] = len(teams)
		items[i]["zone"] = standing.Zone
	}
}
