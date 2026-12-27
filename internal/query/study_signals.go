package query

import (
	"regexp"
	"strings"
)

// signalSet is what news says about a player. The lower the bit, the more it matters.
type signalSet uint8

const (
	signalInjury signalSet = 1 << iota
	signalRoleChange
	signalTransaction
	signalWaiver
	signalTradeTarget
	signalBreakout
	signalPerformance

	// signalEvents happened to the player. The others are advice and numbers.
	signalEvents = signalInjury | signalRoleChange | signalTransaction
)

// bodyPart is where a player can be hurt. Alone the words mean other things as well:
// "running back on the team", "a 6-foot-4 receiver".
const bodyPart = `(ankle|knee|hip|elbow|wrist|hand|finger|thumb|shoulder|clavicle|neck|back|ribs?|chest|pectoral|` +
	`biceps?|triceps|toe|foot|heel|calf|quad|quadriceps|groin|oblique|abdomen|thigh|leg|fibula)`

// signalWords are the words that tell each signal. They also know the topics that the
// model gives to facts, such as "depth chart" and "snap count".
var signalWords = [...]struct {
	signal signalSet
	name   string
	words  []string // regular expressions of whole words
	apart  string   // one that needs no word boundary around it
	except string   // phrases that only look like the signal
}{
	{signalInjury, "injury", []string{
		`injur\w*`, `concussions?`, `surger(y|ies)`, `sprain\w*`, `strain(s|ed)?`, `fractur\w*`, `torn|tore|tear`, `ruptur\w*`,
		`hamstring|achilles|acl|mcl|pcl|illness`,
		bodyPart + ` (issue|problem|ailment|soreness|tightness|procedure|bruise|contusion)`, `broken ` + bodyPart,
		`rule[sd]? out|sidelined?|questionable|doubtful|inactives?|held out|full go`,
		`(did not|didn['’]t|won['’]t|will not|can['’]t|cannot|unlikely to|expected to|set to|likely to|in line to|could|will|` +
			`able to|good to) (play|practice|suit up|return|miss|be active)|cleared (to|for)`,
		`(limited|full) (participant|participation|(in|at) practice|practice)`,
		`miss(es|ed|ing)? ((another |a )?(practice|time|week|game)|(multiple|several|\w+ (straight|more)) (weeks|games)|` +
			`the (game|season|rest|remainder|past|last|first|next))`,
		`(return(s|ed|ing)? to|back (at|in|to)|sat out) practice|practice participation`,
		`injured reserve|(on|to|off|from) ir`, `(concussion|the) protocol`, `game-time decision|day-to-day|week-to-week`,
		`out (for (the (season|year)|week|sunday|monday|thursday|saturday)|indefinitely)`,
	}, `\((ir\b|(left |right |low |high )?` + bodyPart + `\))`, `on a tear|(has|have|had)(n['’]t| not) ruled out`},
	{signalRoleChange, "role_change", []string{
		`depth chart|lineup change`, `(will|to|plan to|expected to|set to) start`,
		`(gets?|got|earn(s|ed)?|draws?|drew|made|makes?|making) (the|his|her) (\w+ )?(start|nod)`,
		`(named|as|is|be|become|becomes|became) (the )?(\w+ )?(starter|starting \w+)`,
		`starting (job|role|lineup|quarterback|running back|qb|rb)`, `bench(ed|ing)|demot\w+|promoted to`,
		`(took|takes?|taking|taken) over`, `lead(ing)?[- ]back|lead role|workhorse|every-down|bell ?cow|next man up`,
		`step(s|ped|ping)? in(to)?|fill(s|ed|ing)? in`, `replac(e|es|ed|ing)|replacements?`,
		`third-string|backup quarterback|open(s|ed|ing)? the door`,
		`(expanded|increased|elevated|bigger|larger|reduced|smaller|diminished) (\S+ ){0,3}(role|workload|usage|playing time|snaps|touches)`,
		`(big|heavy|heavier|higher|substantial|significant) (\S+ ){0,3}(workload|usage)`,
		`more ([\w-]+ )?(work|playing time|snaps|touches|carries)`,
		`in line for (\S+ ){0,4}(role|workload|work|start|touches|carries)`, `(eat|eats|eaten|eating|cuts?|cutting) into`,
		`(snap|target|route) (share|rate|count)s? (has |had |have )?(drop|fell|fall|jump|rose|ris|climb|spik|reduc|increas|plummet|surg)\w*`,
		`(dip|drop|jump|spike|uptick|increase|boost) in (\S+ ){0,2}(snaps|touches|workload|usage|playing time)`,
		`(quarterback|qb|position) (battle|competition|change)`,
	}, ``, `to start the \w+|above replacement`},
	{signalTransaction, "transaction", []string{
		`transactions?`, `(re-)?sign(s|ed|ing|ings)?`, `waive[sd]?|waiving`, `releas(e|es|ed|ing)|cut by`,
		`trade[sd]?|trading`, `claim(s|ed)? by|(off|on|through|clears|cleared) waivers`, `practice squad`, `elevat(e|es|ed) from`,
		`activat(e|es|ed)|designated to return`, `contract|extension|franchise tag`,
		`suspen(ded|sion)|exempt list|holdout`, `retir(e|es|ed|ement)`, `acquir(e|es|ed)`,
	}, ``, `signs? (of|that|up)|` + fantasyTrade},
	{signalWaiver, "waiver", []string{
		`waiver (wire|add|target|pickup|claim|option)s?`, `stash(es|ed)?`, `pick-?ups?`, `stream(er|ers|ing)`, `sleepers?`,
		`handcuffs?`, `free[- ]agent (add|pickup)s?`, `(rostered|available) in (only |just |about |roughly |under )?\d+(\.\d+)?%`,
		`roster(ed|ship) (rate|percentage)`, `deeper leagues`,
	}, ``, ``},
	{signalTradeTarget, "trade_target", []string{fantasyTrade, `buy[- ]low|sell[- ]high`}, ``, ``},
	{signalBreakout, "breakout", []string{
		`break-?outs?|breaks? out|broke out|breaking out`, `(career|season)[- ](high|best|day)s?`,
		`erupt(s|ed)?|explod(e|es|ed)|hat trick|personal best`,
	}, ``, ``},
	{signalPerformance, "performance", []string{
		`performance|production`, `touchdowns?|tds?|yards?|receptions?|catch(es)?|carries|rush(es|ing)|targets`,
		`interceptions?|points|completed|sacks?|tackles|averag(e|es|ed|ing)`,
		`snap (counts?|shares?|rates?)|(target|route) shares?|touch counts?|workloads?|usage`,
		`\d+(\.\d+)?(%| percent) of (\S+ ){0,2}(snaps|routes)`,
	}, ``, ``},
}

// fantasyTrade is advice about trades between managers. NFL teams trade as well.
const fantasyTrade = `(trade|trading) (for|away|targets?|candidates?|values?|charts?|advice)`

// signalPattern finds a signal in a text.
type signalPattern struct {
	words, except *regexp.Regexp // except is nil for a signal without exceptions
}

// signalPatterns are the patterns of signalWords, at the same index.
var signalPatterns = func() []signalPattern {
	patterns := make([]signalPattern, len(signalWords))
	for i := range signalWords {
		words := `(?i)\b(` + strings.Join(signalWords[i].words, "|") + `)\b`
		if signalWords[i].apart != "" {
			words += "|" + signalWords[i].apart
		}
		patterns[i].words = regexp.MustCompile(words)
		if signalWords[i].except != "" {
			patterns[i].except = regexp.MustCompile(`(?i)\b(` + signalWords[i].except + `)\b`)
		}
	}
	return patterns
}()

// signalsOf returns what a text is about.
func signalsOf(text string) signalSet {
	var found signalSet
	for i, pattern := range signalPatterns {
		rest := text
		if pattern.except != nil {
			rest = pattern.except.ReplaceAllString(text, " ")
		}
		if pattern.words.MatchString(rest) {
			found |= signalWords[i].signal
		}
	}
	return found
}

// names returns the names of the signals, the one that matters most first.
func (s signalSet) names() []string {
	names := []string{}
	for i := range signalWords {
		if s&signalWords[i].signal != 0 {
			names = append(names, signalWords[i].name)
		}
	}
	return names
}

// isMove tells news that can change what a player is worth from a normal game.
func (s signalSet) isMove() bool {
	return s&^signalPerformance != 0
}

// bettingRe and picksRe find the headlines of articles for bettors. Picks and
// predictions can also be about fantasy football or the draft.
var (
	bettingRe = regexp.MustCompile(`(?i)\b(odds|bets?|bettors?|betting|parlays?|props|promo codes?|moneylines?|sportsbooks?|` +
		`wager\w*|(vegas|point|against the) (lines?|spreads?)|ats)\b`)
	picksRe        = regexp.MustCompile(`(?i)\b(picks|predictions?|predicts?|predicting)\b`)
	fantasyPicksRe = regexp.MustCompile(`(?i)\b(fantasy|dynasty|dfs|draft|trades?|rookies?|waivers?|picks (up|off|apart))\b`)
)

// forBettors tells whether a headline announces odds, bets or picks.
func forBettors(headline string) bool {
	return bettingRe.MatchString(headline) || (picksRe.MatchString(headline) && !fantasyPicksRe.MatchString(headline))
}
