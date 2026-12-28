package query

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// studyIndex returns an index of players by name only, and with some first names that the
// player table has.
func studyIndex(names ...string) playerIndex {
	players := make([]*studyPlayer, len(names))
	for i, name := range names {
		players[i] = &studyPlayer{id: name, name: name}
	}
	index := newPlayerIndex(players)
	index.addFirstNames([]string{
		"Zac", "Jack", "Thomas", "Josh", "Cam", "Matt", "Mike", "Ja'Sir", "Kenny", "Jaylen", "King", "Von", "Will", "S",
	})
	return index
}

func TestPlayerIndex_FindsFullNames(t *testing.T) {
	index := studyIndex("Josh Allen", "A.J. Brown", "Amon-Ra St. Brown", "Ja'Marr Chase", "Brian Thomas Jr.", "Kenneth Walker III",
		"Jaxon Smith-Njigba", "Juwan Johnson", "José Ramírez", "Chase Brown", "Drake London", "Tre' Harris", "Tank Dell")
	for text, want := range map[string]string{
		"Josh Allen's Bills lost to AJ Brown and the Patriots": "Josh Allen, A.J. Brown",
		"A. J. Brown, Amon-Ra St. Brown and Amon-Ra St Brown":  "A.J. Brown, Amon-Ra St. Brown, Amon-Ra St. Brown",
		"JOSH ALLEN: Limited":                              "Josh Allen",
		"Ja’Marr Chase, JaMarr Chase":                      "Ja'Marr Chase, Ja'Marr Chase",
		"Brian Thomas (ankle) and Brian Thomas Jr. return": "Brian Thomas Jr., Brian Thomas Jr.",
		"Kenneth Walker’s snaps":                           "Kenneth Walker III",
		"Jaxon Smith\u2011Njigba and Jose Ramirez":         "Jaxon Smith-Njigba, José Ramírez",
		"Josh Allenby met Ajosh Allen":                     "", // parts of other words
		"Sit Josh. Allen is out":                           "", // two sentences
		"Allen, Josh":                                      "",
		"Chargers' Tre' Harris, Tre’ Harris":               "Tre' Harris, Tre' Harris",
		"Nathaniel 'Tank' Dell, Nathaniel ‘Tank’ Dell":     "Tank Dell, Tank Dell",
		"Start Ja'Marr Chase Brown":                        "Ja'Marr Chase", // the longest from the left, and each word once
		"Allen threw to Brown":                             "",
		"":                                                 "",
	} {
		var got []string
		for _, m := range index.find(text, lastNames{}, false) {
			got = append(got, m.player.name)
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("%q names %q, want %q", text, got, want)
		}
	}
}

// Several players can have one name. The first one that the index gets is meant,
// unless a later one is on one of the user's teams.
func TestPlayerIndex_SharedNames(t *testing.T) {
	star, mine, other := &studyPlayer{id: "star"}, &studyPlayer{id: "mine", leagues: []string{"A"}}, &studyPlayer{id: "other"}
	for want, players := range map[*studyPlayer][]*studyPlayer{star: {star, other}, mine: {star, mine, other}} {
		for _, p := range players {
			p.name = "Mike Williams"
		}
		if found := newPlayerIndex(players).find("Mike Williams signs", lastNames{}, false); len(found) != 1 || found[0].player != want {
			t.Errorf("found %+v, want %s", found, want.id)
		}
	}
	// Without a name there is nothing to find.
	if index := newPlayerIndex([]*studyPlayer{{id: "1"}, {id: "2", name: "III"}, {id: "3", name: "Cher"}}); len(index) != 0 {
		t.Errorf("index %v, want none", index)
	}
}

func TestSignalsOf(t *testing.T) {
	for text, want := range map[string]string{
		"Robinson is set to miss Week 16 with a sprained ankle": "injury",
		"Richardson (left elbow) returned to the game":          "injury",
		"Gibbs didn’t practice Wednesday":                       "injury",
		"In line to return in Week 16":                          "injury",
		"Lamar Jackson (IR, broken thumb)":                      "injury",
		"Cleared to face Baltimore":                             "injury",
		"Misses another practice":                               "injury",
		"Falcons sign a quarterback off the practice squad":     "transaction",
		"Texans claim Christian Barmore off waivers":            "transaction",
		"Traded to Carolina":                                    "transaction",
		"A streaming option, rostered in just 12% of leagues":   "waiver",
		"Running Back Handcuff Rankings":                        "waiver",
		"Players to trade for, trade away in dynasty leagues":   "trade_target",
		"Buy-low candidates and a trade value chart":            "trade_target",
		"Career-high 171 yards":                                 "breakout,performance",
		"Caught two passes for 13 yards":                        "performance",
		// How much a player is used is only a role change if it changes.
		"He played 77% of the snaps and has a full target share": "performance",
		"Managers should note the workload":                      "performance",
		"Will start Week 17":                                     "role_change",
		"Could see a substantial workload":                       "role_change,performance",
		"In line for Seattle's Week 16 workload":                 "role_change,performance",
		"In line for more goal-line work":                        "role_change",
		"His snap share dropped to 49.0%":                        "role_change,performance",
		"Could see dip in snaps":                                 "role_change",
		"Harvey has cut into his playing time":                   "role_change",
		// Labels that the model gives facts.
		"depth chart, injury":    "injury,role_change",
		"practice participation": "injury",
		"snap count":             "performance",
		"coaching":               "",
		// Words that look like a signal.
		"The 6-foot-4 receiver is back in the lineup of the No. 2 running back on the team":    "",
		"A big hand for the defensive tackle in his 12 career games":                           "",
		"The coach has not ruled out adding a free agent":                                      "",
		"It shows signs of life, but no sign that he is on a tear":                             "",
		"Sign up to start the season in line for a good time, with 0.2 Wins Above Replacement": "",
	} {
		if got := strings.Join(signalsOf(text).names(), ","); got != want {
			t.Errorf("%q has the signals %q, want %q", text, got, want)
		}
	}
}

// readable renders what an article says about its players, in the order of names.
func readable(news *newsMentions) string {
	parts := make([]string, len(news.players))
	for i, p := range news.players {
		parts[i] = fmt.Sprintf("%s: %s", p.name, strings.Join(news.signals[p].names(), " "))
	}
	return strings.Join(parts, " | ")
}

func TestPlayerIndex_TellsWhatNewsSaysAboutWhom(t *testing.T) {
	index := studyIndex("Tanner McKee", "Joe Milton III", "Saquon Barkley", "Tank Bigsby", "Daniel Jones", "Cooper Rush",
		"Anthony Richardson Sr.", "Bucky Irving", "Sean Tucker", "Cam Ward", "Amon-Ra St. Brown", "Zach Charbonnet", "Emanuel Wilson",
		"Jaxon Smith-Njigba", "Josh Allen", "Matthew Stafford", "T.J. Hockenson", "Dominic Zvada", "Keenan Allen",
		"Jonathan Taylor", "Tee Higgins", "Chase Brown")
	for _, tt := range []struct{ name, headline, text, want string }{
		{
			"the words after a name are about that player", "Eagles vs. Texans",
			"Tanner McKee will start in Week 16 with Joe Milton III sidelined by a sprain. Tank Bigsby is the lead back.",
			"Tanner McKee: role_change | Joe Milton III: injury | Tank Bigsby: role_change",
		},
		{
			"so are the last words before it", "",
			"The Falcons released Cooper Rush and signed Daniel Jones, who is expected to start. " +
				"The Giants have benched rookie kicker Dominic Zvada after two misses.",
			"Cooper Rush: transaction | Daniel Jones: role_change transaction | Dominic Zvada: role_change",
		},
		{
			"an injured player is the one that follows", "",
			"Tank Bigsby filled in for the injured running back Saquon Barkley. Emanuel Wilson takes over for injured Zach Charbonnet.",
			"Tank Bigsby: role_change | Saquon Barkley: injury | Emanuel Wilson: role_change | Zach Charbonnet: injury role_change",
		},
		{
			"an injury before a name is that of another player", "",
			"With Cooper Rush in concussion protocol and Daniel Jones struggling, the offense is bad. " +
				"The guard's knee injury opens the door for Cam Ward in New York.",
			"Cooper Rush: injury | Daniel Jones:  | Cam Ward: role_change",
		},
		{
			"but not what is further away or before a comma", "",
			"Sean McVay is considering retirement after the season, with a rebuild and Matthew Stafford's future as factors. " +
				"Jack Campbell sustained the neck injury while tackling Vikings tight end T.J. Hockenson. " +
				"With the left tackle ruled out, Josh Allen is under pressure.",
			"Matthew Stafford:  | T.J. Hockenson:  | Josh Allen: ",
		},
		{
			"a list shares what follows it", "",
			"Bucky Irving (TB), Anthony Richardson Sr., Joe Milton III and Saquon Barkley were ruled out. Sean Tucker and others ran for 90 yards.",
			"Bucky Irving: injury | Anthony Richardson Sr.: injury | Joe Milton III: injury | Saquon Barkley: injury | Sean Tucker: performance",
		},
		{
			"other words between two names do not make a list", "",
			"Tank Bigsby had a good day while Saquon Barkley was sidelined.",
			"Tank Bigsby:  | Saquon Barkley: injury",
		},
		{
			"later the last name is enough", "Seahawks: Zach Charbonnet, Emanuel Wilson and Jaxon Smith-Njigba",
			"With Charbonnet ruled out, Wilson will start. Smith-Njigba was limited in practice.",
			"Zach Charbonnet: injury | Emanuel Wilson: role_change | Jaxon Smith-Njigba: injury",
		},
		{
			"also in the same sentence", "",
			"Bucky Irving injured his ankle, and Sean Tucker could see a substantial workload if Irving misses time.",
			"Bucky Irving: injury | Sean Tucker: role_change performance",
		},
		{
			"unless two players have it, or it is another word", "Josh Allen, Keenan Allen and Cam Ward",
			"Allen was ruled out. The hospital ward has many with a sprain.",
			"Josh Allen:  | Keenan Allen:  | Cam Ward: ",
		},
		{
			"another person with the same last name does not match", "",
			"Jonathan Taylor ran for 90 yards. Bengals coach Zac Taylor ruled out Tee Higgins. Taylor said Higgins is day-to-day.",
			"Jonathan Taylor: performance | Tee Higgins: injury",
		},
		{
			"an unindexed full name starting with a surname does not match", "",
			"Jonathan Taylor ran for 90 yards. Chargers signed Taylor Heinicke on Tuesday. " +
				"Josh Allen played. Bills' Allen was ruled out. Allen rushed for a touchdown.",
			"Jonathan Taylor: performance | Josh Allen: injury performance",
		},
		{
			"other words with a capital can follow a last name", "",
			"Josh Allen starred. Cooper Rush scored on an Allen TD pass. Bucky Irving did not travel. " +
				"Sean Tucker gets more work with Irving OUT for Sunday. The team activated Irving Dec. 21.",
			"Josh Allen: performance | Cooper Rush:  | Bucky Irving: injury transaction | Sean Tucker: role_change",
		},
		{
			"two last names with a hyphen are two players", "",
			"Josh Allen and Tee Higgins starred. The Allen-Higgins connection had 90 yards. Higgins is questionable.",
			"Josh Allen:  | Tee Higgins: injury performance",
		},
		{
			"multi-word surname St. Brown stays distinct from Brown", "",
			"Amon-Ra St. Brown and Chase Brown both played. St. Brown scored a touchdown, while Thomas Brown called the plays.",
			"Amon-Ra St. Brown: performance | Chase Brown: ",
		},
		{
			"he is the first player of the sentence before", "Anthony Richardson: Back at practice",
			"Richardson (left elbow) will start in Week 17. Sean Tucker saw Cam Ward. He was benched.",
			"Anthony Richardson Sr.: injury role_change | Sean Tucker: role_change | Cam Ward: ",
		},
		{
			"a sentence without a player is about nobody", "",
			"Josh Allen has 30 touchdowns. The Broncos have injuries. Managers should monitor who was ruled out.",
			"Josh Allen: performance",
		},
		{
			"a headline with advice fills in for players without a signal", "Week 16 Waiver Wire Targets",
			"Cam Ward and Sean Tucker lead the list. Tank Bigsby had 80 yards.",
			"Cam Ward: waiver | Sean Tucker: waiver | Tank Bigsby: performance",
		},
		{
			"one with an injury does not tell whose", "What the Week 16 injuries mean",
			"Cam Ward has a good matchup.",
			"Cam Ward: ",
		},
		{
			"full stops inside a name", "", "The Lions beat the Rams in Week 16. Amon-Ra St. Brown had 90 yards vs. Dallas.",
			"Amon-Ra St. Brown: performance",
		},
		{"nobody", "Week 16 snap counts", "All the numbers.", ""},
	} {
		news, _ := index.read(tt.headline, tt.text)
		if got := readable(news); got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, got, tt.want)
		}
	}
}

// What stands around a last name that the article has made known tells whether it is still
// that of the player.
func TestPlayerIndex_WordsAroundLastName(t *testing.T) {
	index := studyIndex("Jonathan Taylor", "Kenneth Walker III", "Matthew Stafford", "Michael Penix Jr.", "Joshua Palmer",
		"Josh Allen", "Chase Brown", "DeVonta Smith", "Derrick Henry", "Kendre Miller", "Jayden Reed")
	for _, tt := range []struct {
		player, text string
		named, kept  bool // the text means the player, and so does the last name after it
	}{
		{"Jonathan Taylor", "Will Taylor play on Sunday?", true, true},
		{"Jonathan Taylor", "“Is Taylor healthy?”", true, true},
		{"Jonathan Taylor", "On Sunday Taylor was limited.", true, true},
		{"Jonathan Taylor", "Assuming Taylor sits, others step in.", true, true},
		{"Jonathan Taylor", "Colts Rule Out Taylor.", true, true},
		{"Jonathan Taylor", "The LB met HB Taylor.", true, true},
		{"Jonathan Taylor", "Browns DE Taylor sat out.", true, true}, // the position, and not the start of "De Taylor"
		{"Jonathan Taylor", "They miss S Taylor.", true, true},       // the position, and the first name of "S Green"
		{"Derrick Henry", "King Henry sat out.", true, true},
		{"Jonathan Taylor", "J. Taylor sat out.", true, true},
		{"Jonathan Taylor", "They have a Taylor-led offense.", true, true},
		{"Jonathan Taylor", "Taylor - Out (ankle)", true, true},
		{"Jonathan Taylor", "Expect Taylor RB1 numbers.", true, true},
		{"Jonathan Taylor", "The Taylor MRI found a tear.", true, true},
		{"Kenneth Walker III", "Kenny Walker sat out.", true, true},
		{"Matthew Stafford", "Matt Stafford sat out.", true, true},
		{"Michael Penix Jr.", "Mike Penix Jr. sat out.", true, true},
		{"Joshua Palmer", "Josh Palmer sat out.", true, true},
		{"Jonathan Taylor", "Zac Taylor spoke.", false, false},
		{"Jonathan Taylor", "Coach Taylor spoke.", false, false},
		{"Jonathan Taylor", "Bengals coach Taylor spoke.", false, false},
		{"Jonathan Taylor", "Ja'Sir Taylor sat out.", false, false},
		{"Jonathan Taylor", "Safety Will Taylor sat out.", false, false},
		{"Chase Brown", "Thomas Brown called the plays.", false, false},
		{"Kendre Miller", "Von Miller sat out.", false, false},
		{"Jayden Reed", "Safety Jaylen Reed sat out.", false, false},
		{"Chase Brown", "St. Brown sat out.", false, true},
		{"Josh Allen", "Josh Hines-Allen sat out.", false, true},
		{"Jonathan Taylor", "Cam Taylor-Britt sat out.", false, true},
		{"DeVonta Smith", "Smith-Njigba sat out.", false, true},
		{"Jonathan Taylor", "Taylor Heinicke sat out.", false, true},
	} {
		known := lastNames{}
		index.find(tt.player, known, false)
		named := len(index.find(tt.text, known, false)) > 0
		kept := known[surnameKey(tt.player)] != nil
		if named != tt.named || kept != tt.kept {
			t.Errorf("%q names %s: %v, want %v; the last name stays known: %v, want %v", tt.text, tt.player, named, tt.named, kept, tt.kept)
		}
	}
}

func TestPlayerIndex_ReadsFacts(t *testing.T) {
	index := studyIndex("Bijan Robinson", "Brian Robinson", "Will Shipley", "Tank Bigsby", "Drake Maye", "Zach Charbonnet", "Emanuel Wilson")
	_, known := index.read("Zach Charbonnet ruled out", "")
	for _, tt := range []struct {
		fact studyFact
		want string
	}{
		// The model's label counts where the words say nothing, and for the only player.
		{studyFact{"Bijan Robinson was 1-for-1.", []string{"injury"}}, "Bijan Robinson: injury"},
		{studyFact{"Bijan Robinson had 90 yards.", []string{"Depth Chart"}}, "Bijan Robinson: role_change performance"},
		{
			studyFact{"Will Shipley (PHI) is sidelined, opening the door for Tank Bigsby to be the lead back.", []string{"injury", "depth chart"}},
			"Will Shipley: injury | Tank Bigsby: role_change",
		},
		// Of several players it does not tell which one it means.
		{studyFact{"Drake Maye met Tank Bigsby.", []string{"transaction"}}, "Drake Maye:  | Tank Bigsby: "},
		{studyFact{"The Bears lost.", []string{"performance"}}, ""},
		// The article has named one of them in full.
		{
			studyFact{"Emanuel Wilson steps into the starting role with Charbonnet sidelined.", []string{"injury"}},
			"Emanuel Wilson: role_change | Zach Charbonnet: injury",
		},
		{studyFact{"Chargers Waived Charbonnet Smith On Tuesday.", []string{"transaction"}}, ""}, // someone else
	} {
		if got := readable(index.readFact(&tt.fact, known)); got != tt.want {
			t.Errorf("%q:\n got %q\nwant %q", tt.fact.text, got, tt.want)
		}
	}
}

func TestForBettors(t *testing.T) {
	for headline, want := range map[string]bool{
		"NFL Week 16 odds, lines and totals":                 true,
		"Best Bets for Sunday":                               true,
		"Kalshi promo code: Claim $55 bonus":                 true,
		"Vegas lines for every game":                         true,
		"Prisco's Week 16 NFL picks: Chargers edge Dolphins": true,
		"Bills vs. Broncos prediction":                       true,
		"Alphabet of waiver wire adds":                       false,
		"Fantasy football predictions for Week 16":           false,
		"Dynasty rookie picks to trade":                      false,
		"Browns pick up a key victory":                       false,
		"Jets defense picks off three passes":                false,
		"Las Vegas Raiders spread the ball":                  false,
	} {
		if got := forBettors(headline); got != want {
			t.Errorf("%q is for bettors: %v, want %v", headline, got, want)
		}
	}
}

func TestSentences(t *testing.T) {
	const text = `Won 24-3 in Week 16. "He's out!" Reid said. A.J. Brown Jr. vs. No. 1 St. Louis? He can't suit up. It's on TV. Yes… No`
	want := []string{
		`Won 24-3 in Week 16.`, `"He's out!"`, `Reid said.`, `A.J. Brown Jr. vs. No. 1 St. Louis?`, `He can't suit up.`, `It's on TV.`, `Yes… No`,
	}
	if got := sentences(text); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := sentences(""); len(got) != 0 {
		t.Errorf("got %q, want none", got)
	}
}
