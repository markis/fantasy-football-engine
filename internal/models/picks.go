package models

import (
	"strconv"
	"strings"
	"unicode"
)

// Tiers of a draft pick: the part of its round that it falls in. PickAny stands
// for a price of the whole round, which is all that a feed may have.
const (
	PickEarly = "early"
	PickMid   = "mid"
	PickLate  = "late"
	PickAny   = "any"
)

// Pick is a rookie draft pick.
type Pick struct {
	Season int
	Round  int
	Tier   string // "" when nobody said which
}

var (
	pickTiers = map[string]string{"early": PickEarly, "mid": PickMid, "middle": PickMid, "late": PickLate}

	pickRounds = map[string]int{
		"1": 1, "1st": 1, "first": 1, "2": 2, "2nd": 2, "second": 2,
		"3": 3, "3rd": 3, "third": 3, "4": 4, "4th": 4, "fourth": 4, "5": 5, "5th": 5, "fifth": 5,
	}

	// pickFillers can stand in the name of a pick and say nothing about it.
	pickFillers = map[string]bool{
		"a": true, "the": true, "round": true, "rounder": true, "pick": true, "draft": true, "rookie": true,
	}
)

// ParsePick reads the name of a draft pick the way people and the value feeds
// write it: "2027 1st", "2027 early 1st", "2027 1st (Late)", "2027 first-round
// pick". It reports false for a name with any other word or number in it, such as
// a player's, and for one slot of a round ("2027 1.05").
func ParsePick(name string) (Pick, bool) {
	var pick Pick
	for _, word := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		season, err := strconv.Atoi(word)
		isSeason := err == nil && season/100 == 20
		switch {
		case isSeason && pick.Season == 0:
			pick.Season = season
		case pickTiers[word] != "" && pick.Tier == "":
			pick.Tier = pickTiers[word]
		case pickRounds[word] > 0 && pick.Round == 0:
			pick.Round = pickRounds[word]
		case !pickFillers[word]:
			return Pick{}, false
		}
	}
	if pick.Season == 0 || pick.Round == 0 {
		return Pick{}, false
	}
	return pick, true
}
