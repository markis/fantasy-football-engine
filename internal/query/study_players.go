package query

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// studyPlayer is a player that news can name.
type studyPlayer struct {
	id, name, position, team, injuryStatus string

	leagues     []string // names of the user's leagues where the user has the player
	freeAgentIn []string // names of the user's leagues where nobody has the player
}

// mine tells whether the player is on a team of the user.
func (p *studyPlayer) mine() bool { return len(p.leagues) > 0 }

// playerIndex finds players by their full name, as nameKey writes it.
type playerIndex map[string]*studyPlayer

// maxNameWords is how many words a name can have, counting each letter of "C.J." and
// each part of "Ja'Marr" and "Smith-Njigba".
const maxNameWords = 5

// nameKey is a full name without accents, punctuation and a suffix such as "Jr.",
// because articles often leave that out.
func nameKey(name string) string {
	return nameSpellings(name)[0]
}

// newPlayerIndex returns the index of the players. Of several with one name it keeps
// one on a team of the user, else the first.
func newPlayerIndex(players []*studyPlayer) playerIndex {
	index := make(playerIndex, len(players))
	for _, p := range players {
		if len(strings.Fields(p.name)) < 2 {
			continue
		}
		key := nameKey(p.name)
		if known := index[key]; known == nil || (!known.mine() && p.mine()) {
			index[key] = p
		}
	}
	return index
}

// lastNames are the players that an article has named in full, by their last name as
// searchName writes it. After that the last name is enough, unless it is nil because two
// players have it.
type lastNames map[string]*studyPlayer

func (known lastNames) add(p *studyPlayer) {
	parts := cutNameSuffix(strings.Fields(p.name))
	last := searchName(parts[len(parts)-1])
	if other, ok := known[last]; ok && other != p {
		p = nil
	}
	known[last] = p
}

// mention is a player that a text names, and where.
type mention struct {
	player     *studyPlayer
	start, end int
}

var wordRe = regexp.MustCompile(`[\p{L}\p{N}]+`)

// find returns the players that a text names, in the order of the text, and adds them to
// the known last names.
func (index playerIndex) find(text string, known lastNames) []mention {
	words := wordRe.FindAllStringIndex(text, -1)
	word := func(i int) string { return searchName(text[words[i][0]:words[i][1]]) }
	var found []mention
	for i := 0; i < len(words); {
		next := i + 1
		var player *studyPlayer
		first, _ := utf8.DecodeRuneInString(text[words[i][0]:])
		var key strings.Builder
		for j := i; j < min(len(words), i+maxNameWords) && (j == i || inOneName(text, words[j-1], words[j])); j++ {
			key.WriteString(word(j))
			if p := index[key.String()]; p != nil {
				player, next = p, j+1
				known.add(p)
			} else if p := known[key.String()]; p != nil && unicode.IsUpper(first) {
				player, next = p, j+1
			}
		}
		if player != nil {
			if next < len(words) && slices.Contains(nameSuffixes, word(next)) && inOneName(text, words[next-1], words[next]) {
				next++
			}
			found = append(found, mention{player, words[i][0], words[next-1][1]})
		}
		i = next
	}
	return found
}

// inOneName tells whether two words that follow each other can belong to one name. A
// full stop and a space are only between initials and in "St. Brown".
func inOneName(text string, word, next []int) bool {
	gap := text[word[1]:next[0]]
	return strings.Trim(gap, " \u00a0\u2010\u2011-.'’‘`") == "" &&
		(!strings.Contains(gap, ". ") || utf8.RuneCountInString(text[word[0]:word[1]]) <= 2)
}

// newsMentions are the players that a piece of news names, in the order of their
// names, and what it says about each.
type newsMentions struct {
	players []*studyPlayer
	signals map[*studyPlayer]signalSet
}

func (n *newsMentions) add(p *studyPlayer, said signalSet) {
	if n.signals == nil {
		n.signals = map[*studyPlayer]signalSet{}
	}
	if _, known := n.signals[p]; !known {
		n.players = append(n.players, p)
	}
	n.signals[p] |= said
}

var pronounRe = regexp.MustCompile(`(?i)\b(he|him|his)\b`)

// read returns the players that an article names with what it says about them, and their
// last names. In a sentence without a name "he" is the first player of the sentence
// before. A headline with advice, such as "Waiver Wire Targets", tells the signal of
// players that have none.
func (index playerIndex) read(headline, text string) (*newsMentions, lastNames) {
	news, known := &newsMentions{}, lastNames{}
	var subject *studyPlayer
	for _, sentence := range append([]string{headline}, sentences(text)...) {
		found := index.readSentence(sentence, known)
		for _, p := range found.players {
			news.add(p, found.signals[p])
		}
		if len(found.players) > 0 {
			subject = found.players[0]
		} else if subject != nil && pronounRe.MatchString(sentence) {
			news.add(subject, signalsOf(sentence))
		}
	}
	advice := signalsOf(headline) &^ (signalEvents | signalPerformance)
	for p, said := range news.signals {
		if said == 0 {
			news.signals[p] = advice
		}
	}
	return news, known
}

var (
	// listRe matches what stands between the names of a list: "Irving (TB), White and Tucker".
	listRe = regexp.MustCompile(`^\.?\s*(\([^)]*\))?\s*(,|&|/|,? and|,? or)\s*$`)
	// injuredRe and doorRe match words that are about the next name: "filled in for the
	// injured Mike Evans" and "opens the door for Sean Tucker".
	injuredRe = regexp.MustCompile(`(?i)\binjured (\S+ ){0,2}$`)
	doorRe    = regexp.MustCompile(`(?i)\bopen(s|ed|ing)? the door for (\S+ ){0,2}$`)
)

// readSentence returns the players that a sentence names. What follows a name is about
// that player, up to the next name. In a list it is about all.
func (index playerIndex) readSentence(sentence string, known lastNames) *newsMentions {
	found := index.find(sentence, known)
	said := make([]signalSet, len(found))
	for i := len(found) - 1; i >= 0; i-- {
		before, end := 0, len(sentence)
		if i > 0 {
			before = found[i-1].end
		}
		if i < len(found)-1 {
			end = found[i+1].start
		}
		after := sentence[found[i].end:end]
		if i < len(found)-1 {
			after = doorRe.ReplaceAllString(injuredRe.ReplaceAllString(after, ""), "")
		}
		said[i] = signalsOf(after)
		if said[i] == 0 && i < len(found)-1 && listRe.MatchString(after) {
			said[i] = said[i+1]
		}
		lead := leadSignals(sentence[before:found[i].start])
		if said[i]&signalEvents != 0 {
			lead &= signalTransaction
		}
		said[i] |= lead
	}
	news := &newsMentions{}
	for i, m := range found {
		news.add(m.player, said[i])
	}
	return news
}

// maxLeadWords is how many words before a name can be about it.
const maxLeadWords = 5

var conjunctions = []string{"and", "but", "while", "as", "after", "with", "if", "so", "because"}

// leadSignals returns what the last words before a name say about it, up to a comma or a
// conjunction: "The Falcons have signed Daniel Jones". An injury is that of another
// player, "his injury opens the door for Sean Tucker", unless it is "the injured Mike Evans".
func leadSignals(before string) signalSet {
	words := strings.Fields(before)
	from := len(words)
	for from > max(0, len(words)-maxLeadWords) && !strings.ContainsAny(words[from-1], ",;()") &&
		!slices.Contains(conjunctions, strings.ToLower(words[from-1])) {
		from--
	}
	said := signalsOf(strings.Join(words[from:], " ")) &^ signalInjury
	if injuredRe.MatchString(before) {
		said |= signalInjury
	}
	return said
}

// studyFact is a statement that the model took from an article, with its labels.
type studyFact struct {
	text   string
	topics []string
}

// readFact returns the players that a fact names, some only by the last name that the
// article makes known. Its labels only count for a single player, because they do not
// tell which of several they are about.
func (index playerIndex) readFact(fact *studyFact, known lastNames) *newsMentions {
	news := index.readSentence(fact.text, known)
	if len(news.players) == 1 {
		news.add(news.players[0], signalsOf(strings.Join(fact.topics, ", ")))
	}
	return news
}

var (
	sentenceEndRe = regexp.MustCompile(`[.!?]["'”’)]*\s+`)
	// abbreviationRe matches the text before a full stop that does not end a sentence.
	abbreviationRe = regexp.MustCompile(`\b(\p{Lu}|Jr|Sr|St|No|vs)$`)
)

// sentences splits a text into its sentences.
func sentences(text string) []string {
	var found []string
	start := 0
	for _, end := range sentenceEndRe.FindAllStringIndex(text, -1) {
		if text[end[0]] == '.' && abbreviationRe.MatchString(text[start:end[0]]) {
			continue
		}
		found = append(found, strings.TrimSpace(text[start:end[1]]))
		start = end[1]
	}
	if rest := strings.TrimSpace(text[start:]); rest != "" {
		found = append(found, rest)
	}
	return found
}
