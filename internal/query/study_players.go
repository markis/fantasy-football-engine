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
// surnameKey writes it. After that the last name is enough, unless it is nil because two
// people in the article have it.
type lastNames map[string]*studyPlayer

var surnameParticles = []string{"st", "van", "vander", "von", "de", "del", "della", "di", "da", "la", "le"}

func surnameKey(name string) string {
	parts := cutNameSuffix(strings.Fields(name))
	last := searchName(parts[len(parts)-1])
	if len(parts) >= 3 {
		if particle := searchName(parts[len(parts)-2]); slices.Contains(surnameParticles, particle) {
			return particle + last
		}
	}
	return last
}

func (known lastNames) add(p *studyPlayer) {
	last := surnameKey(p.name)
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

// nonNameLeadWords are words that may appear capitalized directly before a bare surname
// (at the start of a sentence, after a conjunction, or as an offensive position label)
// without being another person's given name or title.
var nonNameLeadWords = map[string]bool{
	"with": true, "without": true, "if": true, "when": true, "while": true, "after": true, "before": true,
	"since": true, "because": true, "although": true, "though": true, "despite": true, "unless": true,
	"until": true, "once": true, "as": true, "whether": true, "whenever": true, "whereas": true,
	"for": true, "in": true, "on": true, "at": true, "by": true, "from": true, "to": true, "into": true,
	"onto": true, "over": true, "under": true, "behind": true, "between": true, "among": true,
	"through": true, "during": true, "including": true, "excluding": true, "like": true, "unlike": true,
	"per": true, "via": true, "plus": true, "versus": true, "vs": true, "and": true, "but": true,
	"or": true, "nor": true, "yet": true, "so": true, "both": true, "either": true, "neither": true,
	"not": true, "only": true, "even": true, "just": true, "still": true, "also": true, "meanwhile": true,
	"however": true, "instead": true, "otherwise": true, "therefore": true, "thus": true, "hence": true,
	"next": true, "then": true, "now": true, "today": true, "tonight": true, "yesterday": true, "tomorrow": true,
	"start": true, "starting": true, "sit": true, "sitting": true, "bench": true, "benching": true,
	"add": true, "adding": true, "drop": true, "dropping": true, "stash": true, "stashing": true,
	"stream": true, "streaming": true, "buy": true, "buying": true, "sell": true, "selling": true,
	"trade": true, "trading": true, "hold": true, "holding": true, "keep": true, "keeping": true,
	"flex": true, "flexing": true, "target": true, "targeting": true, "claim": true, "claiming": true,
	"grab": true, "grabbing": true, "roster": true, "rostering": true, "consider": true, "expect": true,
	"fade": true, "fading": true, "avoid": true, "avoiding": true, "monitor": true, "watch": true, "plug": true,
	"play": true, "playing": true, "see": true, "seeing": true, "get": true, "getting": true,
	"give": true, "giving": true, "make": true, "making": true, "sign": true, "signing": true,
	"waive": true, "waiving": true, "release": true, "releasing": true, "activate": true, "activating": true,
	"qb": true, "rb": true, "wr": true, "te": true,
}

var trailingNonSurnames = map[string]bool{
	"monday": true, "tuesday": true, "wednesday": true, "thursday": true, "friday": true, "saturday": true, "sunday": true,
	"week": true, "vs": true,
}

// find returns the players that a text names, in the order of the text, and adds them to
// the known last names.
func (index playerIndex) find(text string, known lastNames) []mention {
	words := wordRe.FindAllStringIndex(text, -1)
	titleCased := isTitleCase(text, words)
	var found []mention
	prevEnd := -1
	for i := 0; i < len(words); {
		player, next := index.findIndexed(text, words, i)
		if player != nil {
			known.add(player)
		} else {
			player, next = findKnownSurname(text, words, i, prevEnd, titleCased, known)
		}
		if player != nil {
			next = skipNameSuffix(text, words, next)
			prevEnd = words[next-1][1]
			found = append(found, mention{player, words[i][0], prevEnd})
		}
		i = next
	}
	return found
}

func (index playerIndex) findIndexed(text string, words [][]int, i int) (*studyPlayer, int) {
	var player *studyPlayer
	next := i + 1
	var key strings.Builder
	for j := i; j < min(len(words), i+maxNameWords) && (j == i || inOneName(text, words[j-1], words[j])); j++ {
		key.WriteString(searchName(text[words[j][0]:words[j][1]]))
		if p := index[key.String()]; p != nil {
			player, next = p, j+1
		}
	}
	return player, next
}

func findKnownSurname(text string, words [][]int, i, prevEnd int, titleCased bool, known lastNames) (*studyPlayer, int) {
	first, _ := utf8.DecodeRuneInString(text[words[i][0]:])
	if !unicode.IsUpper(first) {
		return nil, i + 1
	}
	var match *studyPlayer
	var matchKey string
	next := i + 1
	var key strings.Builder
	for j := i; j < min(len(words), i+maxNameWords) && (j == i || inOneName(text, words[j-1], words[j])); j++ {
		key.WriteString(searchName(text[words[j][0]:words[j][1]]))
		if p, exists := known[key.String()]; exists {
			match, matchKey, next = p, key.String(), j+1
		}
	}
	if matchKey == "" {
		return nil, i + 1
	}
	if hasOtherGivenName(text, words, i, prevEnd) {
		known[matchKey] = nil
		return nil, next
	}
	if !titleCased && hasFollowingSurname(text, words, skipNameSuffix(text, words, next)) {
		return nil, next
	}
	return match, next
}

func skipNameSuffix(text string, words [][]int, next int) int {
	if next < len(words) && slices.Contains(nameSuffixes, searchName(text[words[next][0]:words[next][1]])) &&
		inOneName(text, words[next-1], words[next]) {
		return next + 1
	}
	return next
}

func hasOtherGivenName(text string, words [][]int, i, prevEnd int) bool {
	if i == 0 || words[i-1][0] < prevEnd || !inOneName(text, words[i-1], words[i]) {
		return false
	}
	prev := text[words[i-1][0]:words[i-1][1]]
	first, _ := utf8.DecodeRuneInString(prev)
	return unicode.IsUpper(first) && !nonNameLeadWords[searchName(prev)]
}

func hasFollowingSurname(text string, words [][]int, end int) bool {
	if end >= len(words) || !inOneName(text, words[end-1], words[end]) {
		return false
	}
	after := text[words[end][0]:words[end][1]]
	first, _ := utf8.DecodeRuneInString(after)
	return unicode.IsUpper(first) && !trailingNonSurnames[searchName(after)]
}

func isTitleCase(text string, words [][]int) bool {
	long, upper := 0, 0
	for _, w := range words {
		token := text[w[0]:w[1]]
		if utf8.RuneCountInString(token) < 4 {
			continue
		}
		long++
		if r, _ := utf8.DecodeRuneInString(token); unicode.IsUpper(r) {
			upper++
		}
	}
	return long >= 3 && 4*upper >= 3*long
}

// inOneName tells whether two words that follow each other can belong to one name. A
// full stop and a space are only between initials and in "St. Brown", and an apostrophe
// before a space ("Bills' Allen") ends a plural possessive rather than joining a name.
func inOneName(text string, word, next []int) bool {
	gap := text[word[1]:next[0]]
	return strings.Trim(gap, " \u00a0\u2010\u2011-.'’‘`") == "" &&
		!strings.Contains(gap, "' ") && !strings.Contains(gap, "’ ") &&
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
