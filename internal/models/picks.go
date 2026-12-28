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

	// pickRounds has the rounds that people write as a word, see pickRound for the others.
	pickRounds = map[string]int{"first": 1, "second": 2, "third": 3, "fourth": 4, "fifth": 5}

	// pickFillers can stand in the name of a pick and say nothing about it.
	pickFillers = map[string]bool{
		"a": true, "the": true, "round": true, "rounder": true, "pick": true, "draft": true, "rookie": true,
	}
)

// ParsePick reads the name of a draft pick the way people and the value feeds
// write it: "2027 1st", "2027 early 1st", "2027 1st (Late)", "2027 first-round
// pick", "2027 round 1". It reports false for a name with any other word or
// number in it, such as a player's, and for one slot of a round ("2027 1.05",
// "2027 pick 5").
func ParsePick(name string) (Pick, bool) {
	var pick Pick
	var previous string
	for _, word := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		season, err := strconv.Atoi(word)
		isSeason := err == nil && season/100 == 20
		round := pickRound(word, previous)
		previous = word
		switch {
		case isSeason && pick.Season == 0:
			pick.Season = season
		case pickTiers[word] != "" && pick.Tier == "":
			pick.Tier = pickTiers[word]
		case round > 0 && pick.Round == 0:
			pick.Round = round
		case !pickFillers[word]:
			return Pick{}, false
		}
	}
	if pick.Season == 0 || pick.Round == 0 {
		return Pick{}, false
	}
	return pick, true
}

// pickRound returns the round that a word stands for, or 0: "first", "1st" or "11th", and
// a mere number only if the word before it is "round".
func pickRound(word, previous string) int {
	round, err := strconv.Atoi(strings.TrimRight(word, "stndrh"))
	switch {
	case err != nil:
		return pickRounds[word]
	case word == Ordinal(round), word == strconv.Itoa(round) && previous == "round":
		return round
	default:
		return 0
	}
}

// Ordinal returns how people write the number of a round: 1st, 2nd, 11th.
func Ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}
