package query

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// studyNews returns the headlines and the text of a digest without tiers.
func studyNews(t *testing.T, s *Service, hours int) ([]string, string) {
	t.Helper()
	got := getStudyMaterial(t, s, &StudyOptions{Hours: hours, MaxStories: -1, MaxNews: -1})
	return values(rowsOf(t, got, "recent_news"), colTitle), fmt.Sprint(got["digest"])
}

func getStudyMaterial(t *testing.T, s *Service, opts *StudyOptions) map[string]any {
	t.Helper()
	got, err := s.GetStudyMaterial(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func rowsOf(t *testing.T, result map[string]any, key string) []map[string]any {
	t.Helper()
	rows, ok := result[key].([]map[string]any)
	if !ok {
		t.Fatalf("%s is %T", key, result[key])
	}
	return rows
}

// storedArticle is an article to store for a digest. An empty summary is still to be written.
type storedArticle struct {
	story, title, summary, feed, age string
	facts                            [][2]string // text and label
}

func storeStudyArticle(t *testing.T, pool *db.Pool, a *storedArticle) {
	t.Helper()
	if a.story != "" {
		dbtest.Exec(t, pool, "INSERT INTO story_cluster (id) VALUES ($1::uuid) ON CONFLICT DO NOTHING", storyID(a.story))
	}
	id := dbtest.Rows[string](t, pool, `
		INSERT INTO news_item (source_id, cluster_id, is_news, quality_score, is_relevant, title, url, news_story, summary_short, published_at)
		SELECT id, nullif($1, '')::uuid, true, 0.5, true, $2, 'https://news.test/a', nullif($3, ''), $4, now() - $5::interval
		FROM source WHERE name = 'ESPN' RETURNING id::text`, storyID(a.story), a.title, a.summary, a.feed, a.age)[0]
	for _, fact := range a.facts {
		dbtest.Exec(t, pool, `INSERT INTO fact (news_item_id, fact_text, topics, occurred_at) VALUES ($1::uuid, $2, ARRAY[$3], now())`,
			id, fact[0], fact[1])
	}
}

// storyID returns the id of a story that a test calls by a digit.
func storyID(digit string) string {
	if digit == "" {
		return ""
	}
	return "00000000-0000-4000-8000-00000000000" + digit
}

// newStudyService returns a service whose user 7 plays in the leagues Alpha and Beta
// and was eliminated in the league Chopped. The user has Bijan Robinson in both, and
// Bucky Irving and the Bills in Alpha.
func newStudyService(t *testing.T) (*Service, *db.Pool) {
	t.Helper()
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, "INSERT INTO source (name, url) VALUES ('ESPN', 'https://news.test') ON CONFLICT (name) DO NOTHING")
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, position, team, active, injury_status) VALUES
			('1', 'Bijan Robinson', 'RB', 'ATL', true, NULL), ('2', 'Bucky Irving', 'RB', 'TB', true, 'Out'),
			('3', 'Sean Tucker', 'RB', 'TB', true, NULL), ('4', 'Tanner McKee', 'QB', 'PHI', true, NULL),
			('5', 'Tee Higgins', 'WR', 'CIN', true, NULL), ('6', 'Jack Campbell', 'LB', 'DET', true, 'Out'),
			('7', 'Frank Gore', 'RB', NULL, true, NULL), ('8', 'Chopped Star', 'WR', 'NYJ', true, NULL),
			('BUF', 'Buffalo Bills', 'DEF', 'BUF', true, NULL)`)
	return New(pool, nil, studySleeper(t, map[string]string{
		"/state/nfl": inSeason,
		"/user/7/leagues/nfl/2026": `[{"league_id":"1","name":"Alpha","status":"in_season","settings":{"type":2}},
			{"league_id":"2","name":"Beta","status":"in_season","settings":{"type":0}},
			{"league_id":"3","name":"Chopped","status":"in_season","settings":{"type":3}}]`,
		"/league/1/rosters": `[{"roster_id":1,"owner_id":"7","players":["1","2","BUF"]},{"roster_id":2,"owner_id":"8","players":["5"]}]`,
		"/league/2/rosters": `[{"roster_id":1,"owner_id":"7","players":["1"]},{"roster_id":2,"owner_id":"8","players":["2","3","4","5"]}]`,
		"/league/3/rosters": `[{"roster_id":1,"owner_id":"7","players":["8"],"settings":{"eliminated":9}}]`,
	})), pool
}

func TestIntegration_StudyMaterialInTiers(t *testing.T) {
	s, pool := newStudyService(t)
	for _, a := range []storedArticle{
		{
			story: "1", title: "Bucky Irving ruled out for Week 16", age: "1 hour",
			summary: "Bucky Irving (TB) is sidelined. Sean Tucker steps in as the lead back.",
		},
		{story: "1", title: "Buccaneers without their top runner", summary: "Bucky Irving will not play.", age: "3 hours"},
		{story: "2", title: "Tanner McKee: Will start Thursday", feed: "McKee is under center.", age: "2 hours"},
		{title: "Tee Higgins: Lone catch goes for TD", summary: "Higgins had 4 yards.", age: "4 hours"},
		{title: "Jack Campbell out of hospital", summary: "Campbell recovers from a neck injury.", age: "5 hours"},
		{title: "Chopped Star signs an extension", summary: "He stays.", age: "6 hours"},
		{title: "Frank Gore announces his retirement", age: "8 hours"}, // without a team
		{
			title: "Week 16 matchups to target", summary: "The Falcons face a weak defense.", age: "7 hours",
			facts: [][2]string{{"Bijan Robinson (ATL) had 24 touches last week.", "snap count"}, {"Tanner McKee is 6-foot-6.", "injury"}},
		},
	} {
		storeStudyArticle(t, pool, &a)
	}

	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: -1, MaxNews: -1, UserID: "7"})
	const want = `# Self-Study Material

_The last 24 hours. My leagues: Alpha, Beta. Skipped: Chopped (eliminated in week 9)._

## My Rostered Players

### Top Stories

- **Bucky Irving ruled out for Week 16** (2 articles) [injury]
  Players: Bucky Irving (RB TB; Alpha)

### News

- **Bucky Irving ruled out for Week 16** (ESPN) [injury]
  Players: Bucky Irving (RB TB; Alpha), Sean Tucker (RB TB; free agent in Alpha)
  > Bucky Irving (TB) is sidelined. Sean Tucker steps in as the lead back.
- **Buccaneers without their top runner** (ESPN) [injury]
  Players: Bucky Irving (RB TB; Alpha)
  > Bucky Irving will not play.
- **Week 16 matchups to target** (ESPN) [performance]
  Players: Bijan Robinson (RB ATL; Alpha, Beta)
  > The Falcons face a weak defense.
  - Bijan Robinson (ATL) had 24 touches last week.

## Market Watchlist

### News

- **Tanner McKee: Will start Thursday** (ESPN) [role_change]
  Players: Tanner McKee (QB PHI; free agent in Alpha)
  > From the feed: McKee is under center.
- **Chopped Star signs an extension** (ESPN) [transaction]
  Players: Chopped Star (WR NYJ; free agent in Alpha, Beta)
  > He stays.

## Other Headlines

- Tee Higgins: Lone catch goes for TD (ESPN)
- Jack Campbell out of hospital (ESPN)
- Frank Gore announces his retirement (ESPN)
`
	if got["digest"] != want {
		t.Errorf("digest:\n%s\nwant:\n%s", got["digest"], want)
	}
	assertSameJSON(t, "my_players", got["my_players"], []map[string]any{
		{
			"player_id": "2", "full_name": "Bucky Irving", "position": "RB", "team": "TB", "injury_status": "Out",
			"leagues": []string{"Alpha"}, "signals": []string{"injury"},
		},
		{
			"player_id": "1", "full_name": "Bijan Robinson", "position": "RB", "team": "ATL",
			"leagues": []string{"Alpha", "Beta"}, "signals": []string{"performance"},
		},
	})
	assertSameJSON(t, "market_watchlist", got["market_watchlist"], []map[string]any{
		{
			"player_id": "3", "full_name": "Sean Tucker", "position": "RB", "team": "TB",
			"free_agent_in": []string{"Alpha"}, "signals": []string{"role_change"},
		},
		{
			"player_id": "4", "full_name": "Tanner McKee", "position": "QB", "team": "PHI",
			"free_agent_in": []string{"Alpha"}, "signals": []string{"role_change"},
		},
		{
			"player_id": "8", "full_name": "Chopped Star", "position": "WR", "team": "NYJ",
			"free_agent_in": []string{"Alpha", "Beta"}, "signals": []string{"transaction"},
		},
	})
	articles := rowsOf(t, got, "recent_news")
	news := make([]string, len(articles))
	for i, item := range articles {
		news[i] = fmt.Sprintf("%v %v %v %v", item["tier"], item["player_ids"], item["player_names"], item["signals"])
		for _, prose := range []string{"summary", "story", "facts"} {
			if item[prose] != nil {
				t.Errorf("%s repeats the %s of the digest: %v", item["title"], prose, item[prose])
			}
		}
	}
	if want := []string{
		"my_players [2 3] [Bucky Irving Sean Tucker] [injury]", "my_players [2] [Bucky Irving] [injury]",
		"my_players [1] [Bijan Robinson] [performance]", "market_watchlist [4] [Tanner McKee] [role_change]",
		"market_watchlist [8] [Chopped Star] [transaction]", "other [5] [Tee Higgins] [performance]", "other [] [] []", "other [] [] []",
	}; !slices.Equal(news, want) {
		t.Errorf("news\n got %q\nwant %q", news, want)
	}
	stories := rowsOf(t, got, "stories")
	about := make([]string, len(stories))
	for i, story := range stories {
		about[i] = fmt.Sprintf("%v %v %v", story["tier"], story["item_count"], story["player_names"])
	}
	if want := []string{"my_players 2 [Bucky Irving]", "market_watchlist 1 [Tanner McKee]"}; !slices.Equal(about, want) {
		t.Errorf("stories %q, want %q", about, want)
	}
	assertSameJSON(t, "roster_context", got["roster_context"], map[string]any{
		"user_id":         "7",
		"leagues":         []map[string]any{{"league_id": "1", "name": "Alpha", "players": 3}, {"league_id": "2", "name": "Beta", "players": 1}},
		"skipped_leagues": []map[string]any{{"league_id": "3", "name": "Chopped", "reason": "eliminated in week 9"}},
	})
}

// The user's players come first, then the free agents.
func TestIntegration_StudyMaterialOrdersPlayers(t *testing.T) {
	s, pool := newStudyService(t)
	dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, full_name, position, team, active)
		VALUES ('10', 'Tee Higgins', 'WR', 'NYG', true)`)
	dbtest.Exec(t, pool, "INSERT INTO player_ranking (player_id, trade_value) SELECT id, 9000 FROM player WHERE sleeper_player_id = '5'")
	for _, a := range []storedArticle{
		{story: "1", title: "Sean Tucker is questionable", age: "1 hour"},
		{story: "1", title: "Tee Higgins and Bucky Irving are out for the season", age: "2 hours"}, // the valuable one of two
		{title: "Buffalo Bills sign a punter", age: "3 hours"},                                     // news of a team, not of its defense
	} {
		storeStudyArticle(t, pool, &a)
	}
	got := getStudyMaterial(t, s, &StudyOptions{MaxStories: -1, MaxNews: -1, UserID: "7"})
	for list, want := range map[string]string{
		"recent_news": "my_players [2 5], market_watchlist [3], other []",
		"stories":     "my_players [2 3 5]", // no player is in most of its articles
	} {
		items := rowsOf(t, got, list)
		about := make([]string, len(items))
		for i, item := range items {
			about[i] = fmt.Sprint(item["tier"], " ", item["player_ids"])
		}
		if strings.Join(about, ", ") != want {
			t.Errorf("%s: %q, want %q", list, about, want)
		}
	}
	if ids := values(rowsOf(t, got, "market_watchlist"), "player_id"); !slices.Equal(ids, []string{"3", "5"}) {
		t.Errorf("market watchlist %q, want the free agent 3 before 5", ids)
	}
}

// Of two players with one name, the one that the source of the values lists is meant, also if
// it has no value for him.
func TestIntegration_StudyMaterialMeansTheListedPlayer(t *testing.T) {
	s, pool := newStudyService(t)
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id, full_name, position, team, active) VALUES
				('20', 'Isaiah Williams', 'WR', 'DET', true), ('30', 'Isaiah Williams', 'WR', 'NYJ', true)
			RETURNING id, sleeper_player_id
		)
		INSERT INTO player_ranking (player_id) SELECT id FROM p WHERE sleeper_player_id = '30'`)
	storeStudyArticle(t, pool, &storedArticle{title: "Isaiah Williams is out for the season", age: "1 hour"})
	got := getStudyMaterial(t, s, &StudyOptions{MaxStories: -1, MaxNews: -1, UserID: "7"})
	news := rowsOf(t, got, "recent_news")
	if len(news) != 1 || fmt.Sprint(news[0]["player_ids"]) != "[30]" {
		t.Errorf("the news is about %v, want player 30", news)
	}
}

// Every text is in the result once: in the digest, or without one in the items.
func TestIntegration_StudyMaterialFormats(t *testing.T) {
	s, pool := newStudyService(t)
	storeStudyArticle(t, pool, &storedArticle{
		story: "1", title: "Bucky Irving ruled out", summary: "He has a sore ankle.", feed: "Not this.", age: "1 hour",
		facts: [][2]string{{"Bijan Robinson was limited.", "injury"}, {"Bucky Irving did not practice.", "injury"}},
	})
	storeStudyArticle(t, pool, &storedArticle{
		title: "Tanner McKee signs", age: "2 hours",
		feed: `<img src="a.jpg"><p>McKee &amp; the Eagles agree.</p>  Visit RotoWire.com for more analysis on this update.`,
	})
	// The article is about Irving anyway, but Robinson is only in its text.
	for userID, facts := range map[string]string{"": "<nil>", "7": "[Bijan Robinson was limited.]"} {
		all := StudyOptions{Hours: 24, MaxStories: -1, MaxNews: -1, UserID: userID}
		both := getStudyMaterial(t, s, &all)
		all.Format = "both"
		assertSameJSON(t, "the default format", both, getStudyMaterial(t, s, &all))
		if text := fmt.Sprint(both); strings.Count(text, "sore ankle") != 1 || strings.Count(text, "agree.") != 1 {
			t.Errorf("both: a text is missing or repeated:\n%s", text)
		}

		all.Format = "markdown"
		assertSameJSON(t, "markdown", getStudyMaterial(t, s, &all), map[string]any{"digest": both["digest"]})

		all.Format = "json"
		asJSON := getStudyMaterial(t, s, &all)
		if asJSON["digest"] != nil {
			t.Errorf("json has a digest: %v", asJSON["digest"])
		}
		news := rowsOf(t, asJSON, "recent_news")
		if news[0]["summary"] != "He has a sore ankle." || news[0]["summary_source"] != "ai" ||
			news[1]["summary"] != "McKee & the Eagles agree." || news[1]["summary_source"] != "feed" {
			t.Errorf("summaries of %v", news)
		}
		if got := fmt.Sprint(news[0]["facts"]); got != facts {
			t.Errorf("facts %s for the user %q, want %s", got, userID, facts)
		}
		for key := range asJSON {
			delete(both, key)
		}
		if len(both) != 1 {
			t.Errorf("only the digest may be missing without Markdown, not %v", both)
		}
	}
	if got, err := s.GetStudyMaterial(t.Context(), &StudyOptions{Format: "html"}); err == nil {
		t.Errorf("got %v for an unknown format", got)
	}
}

func TestIntegration_StudyMaterialLimits(t *testing.T) {
	s, pool := newStudyService(t)
	for i := range 5 {
		mine := storedArticle{story: strconv.Itoa(i), title: fmt.Sprintf("Bucky Irving %d", i), age: fmt.Sprintf("%d minutes", i+1)}
		market := storedArticle{title: fmt.Sprintf("Tanner McKee signs %d", i), age: fmt.Sprintf("%d hours", i+1)}
		other := storedArticle{story: strconv.Itoa(5 + i), title: fmt.Sprintf("Jets %d", i), age: "1 second"}
		for _, a := range []storedArticle{mine, market, other} {
			storeStudyArticle(t, pool, &a)
		}
	}
	for _, tt := range []struct {
		maxStories, maxNews int
		userID              string
		stories, news       string
		more                string // articles that the digest says are missing, by tier
	}{
		{0, 0, "7", "", "", "5 5 5"},
		{1, 1, "7", "my_players", "my_players", "4 5 5"},
		// A third is for the market, unless it has less news.
		{6, 6, "7", "my_players*5 other", "my_players*4 market_watchlist*2", "1 3 5"},
		{-1, 9, "7", "my_players*5 other*5", "my_players*5 market_watchlist*4", "1 5"},
		{-1, 12, "7", "my_players*5 other*5", "my_players*5 market_watchlist*5 other*2", "3"},
		{2, 3, "", "<nil>*2", "<nil>*3", ""},
	} {
		got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: tt.maxStories, MaxNews: tt.maxNews, UserID: tt.userID})
		count := func(key string) string {
			var groups []string
			tiers := values(rowsOf(t, got, key), "tier")
			for _, tier := range slices.Compact(slices.Clone(tiers)) {
				n := 0
				for _, other := range tiers {
					if other == tier {
						n++
					}
				}
				groups = append(groups, strings.TrimSuffix(fmt.Sprintf("%s*%d", tier, n), "*1"))
			}
			return strings.Join(groups, " ")
		}
		if stories, news := count("stories"), count("recent_news"); stories != tt.stories || news != tt.news {
			t.Errorf("at most %d stories and %d articles for %q: %q and %q, want %q and %q",
				tt.maxStories, tt.maxNews, tt.userID, stories, news, tt.stories, tt.news)
		}
		digest := fmt.Sprint(got["digest"])
		var more []string
		for _, note := range regexp.MustCompile(`_(\d+) more, see max_news\._`).FindAllStringSubmatch(digest, -1) {
			more = append(more, note[1])
		}
		if strings.Join(more, " ") != tt.more || strings.Contains(digest, "_No news._") ||
			strings.Contains(digest, "_Only the newest 3 articles, back to ") != (tt.userID == "") {
			t.Errorf("the digest does not say that %q more articles are missing:\n%s", tt.more, digest)
		}
	}
	first := rowsOf(t, getStudyMaterial(t, s, &StudyOptions{MaxNews: 1, UserID: "7"}), "recent_news")
	if len(first) != 1 || first[0]["title"] != "Bucky Irving 0" {
		t.Errorf("got %v, want the newest article about an own player", first)
	}
}

// Without the teams the news still help. The caller has to know that they are missing.
func TestIntegration_StudyMaterialWithoutSleeper(t *testing.T) {
	_, pool := newStudyService(t)
	storeStudyArticle(t, pool, &storedArticle{title: "Bucky Irving ruled out", summary: "He is hurt.", age: "1 hour"})
	s := New(pool, nil, studySleeper(t, map[string]string{"/state/nfl": inSeason}))
	got := getStudyMaterial(t, s, &StudyOptions{MaxStories: -1, MaxNews: -1, UserID: "7"})
	context, ok := got["roster_context"].(map[string]any)
	if !ok || context["error"] == nil {
		t.Errorf("roster_context %v does not say that it failed", got["roster_context"])
	}
	digest := fmt.Sprint(got["digest"])
	for _, want := range []string{"_Without roster context: ", "## Recent News", "  > He is hurt."} {
		if !strings.Contains(digest, want) {
			t.Errorf("the digest lacks %q:\n%s", want, digest)
		}
	}
	if news := rowsOf(t, got, "recent_news"); len(news) != 1 || news[0]["tier"] != nil || fmt.Sprint(news[0]["player_ids"]) != "[2]" {
		t.Errorf("news %v, want one article without a tier", news)
	}
	// A user without a team gets the tiers, the first one empty.
	s = New(pool, nil, studySleeper(t, map[string]string{"/state/nfl": inSeason, "/user/7/leagues/nfl/2026": "[]"}))
	got = getStudyMaterial(t, s, &StudyOptions{MaxStories: -1, MaxNews: -1, UserID: "7"})
	if digest := fmt.Sprint(got["digest"]); !strings.Contains(digest, "My leagues: none.") ||
		!strings.Contains(digest, "## My Rostered Players\n\n_No news._\n\n## Market Watchlist\n\n### News\n\n- **Bucky Irving ruled out**") {
		t.Errorf("digest without a league:\n%s", digest)
	}
}

// A story is in the window with its newest article. The older ones do not count.
func TestIntegration_StudyMaterialKeepsToItsWindow(t *testing.T) {
	s, pool := newStudyService(t)
	for _, a := range []storedArticle{
		{story: "1", title: "Fresh", age: "5 hours 59 minutes"},
		{story: "1", title: "Just too old", age: "6 hours 1 minute"},
		{story: "2", title: "Two days old", age: "2 days"},
		{story: "2", title: "Last week", age: "7 days"},
	} {
		storeStudyArticle(t, pool, &a)
	}
	for hours, want := range map[int]struct{ news, stories string }{
		1:   {"", ""},
		6:   {"Fresh", "Fresh 1"},
		0:   {"Fresh, Just too old", "Fresh 2"}, // a day
		72:  {"Fresh, Just too old, Two days old", "Fresh 2, Two days old 1"},
		720: {"Fresh, Just too old, Two days old, Last week", "Fresh 2, Two days old 2"},
	} {
		for _, userID := range []string{"", "7"} {
			got := getStudyMaterial(t, s, &StudyOptions{Hours: hours, MaxStories: -1, MaxNews: -1, UserID: userID})
			if news := strings.Join(values(rowsOf(t, got, "recent_news"), colTitle), ", "); news != want.news {
				t.Errorf("%d hours for %q: news %q, want %q", hours, userID, news, want.news)
			}
			var stories []string
			for _, story := range rowsOf(t, got, "stories") {
				stories = append(stories, fmt.Sprint(story["title"], " ", story["item_count"]))
			}
			if strings.Join(stories, ", ") != want.stories {
				t.Errorf("%d hours for %q: stories %q, want %q", hours, userID, stories, want.stories)
			}
		}
	}
}

func TestIntegration_StudyMaterialLeavesOutBettingAndEmptyArticles(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, full_name, position, team, active) VALUES
		('4', 'Tanner McKee', 'QB', 'PHI', true), ('9', 'Josh Allen', 'QB', 'BUF', true)`)
	for i, article := range []struct {
		story                int
		title, text, written string
	}{
		{1, "Bijan Robinson: Won't play in Week 16", "", "skipped:empty"},
		{2, "NFL Week 16 odds, predictions, expert picks", "The Bills are favored.", "m"},
		{2, "Eagles vs. Texans prediction", "Take the under, because Tanner McKee will start.", "m"}, // that is news
		{2, "Bills vs. Broncos prediction", "Josh Allen has 30 touchdowns. Monitor the injury reports.", "m"},
		{3, "Best Bets for Sunday", "Take the over.", "m"},
		{3, "Kalshi promo code: Claim $55 bonus", "Sign up.", "m"},
		{4, "NFL & NCAA Pass Protection Tracker", "", "skipped:nothing"},
		{5, "Alphabet of waiver wire adds", "", ""}, // still waits for its summary
	} {
		story := fmt.Sprintf("00000000-0000-4000-8000-%012d", article.story)
		dbtest.Exec(t, pool, "INSERT INTO story_cluster (id) VALUES ($1::uuid) ON CONFLICT DO NOTHING", story)
		dbtest.Exec(t, pool, `
			INSERT INTO news_item (source_id, cluster_id, is_news, title, news_story, news_story_model, is_relevant, published_at)
			SELECT id, $1::uuid, true, $2, nullif($3, ''), nullif($4, ''), true, now() - make_interval(hours => $5)
			FROM source LIMIT 1`, story, article.title, article.text, article.written, i+1)
	}

	// A duplicate from the time when it kept its is_relevant.
	dbtest.Exec(t, pool, `INSERT INTO news_item (source_id, is_news, title, is_relevant, quality_score, published_at)
		SELECT id, true, 'Copy of another article', true, -0.5, now() - interval '1 hour' FROM source LIMIT 1`)

	titles, digest := studyNews(t, s, 24)
	want := []string{"Bijan Robinson: Won't play in Week 16", "Eagles vs. Texans prediction", "Alphabet of waiver wire adds"}
	if !slices.Equal(titles, want) {
		t.Errorf("news %q, want %q", titles, want)
	}
	stories, news, _ := strings.Cut(digest, "## Recent News")
	for _, unwanted := range []string{"odds", "Broncos", "Best Bets", "promo code", "Tracker", "Items: 2"} {
		if strings.Contains(stories, unwanted) || strings.Contains(news, unwanted) {
			t.Errorf("the digest has %q:\n%s", unwanted, digest)
		}
	}
	if strings.Count(stories, "### ") != 3 || !strings.Contains(news, "> Take the under, because") {
		t.Errorf("the digest lacks a story or a summary:\n%s", digest)
	}

	// The other tools still have everything.
	all, err := s.GetStories(t.Context(), 24, 10)
	if err != nil || len(all) != 5 {
		t.Errorf("get_stories has %d stories, want 5 (%v)", len(all), err)
	}
}

func TestIntegration_StudyMaterialSaysHowFarItGoesBack(t *testing.T) {
	pool := dbtest.Migrated(t)
	s := New(pool, nil, nil)
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT source.id, true, 'Article ' || n, true, date_trunc('minute', now()) - make_interval(mins => n)
		FROM (SELECT id FROM source LIMIT 1) AS source, generate_series(1, $1) n`, DefaultStudyNews)
	const cut = "_Only the newest "
	if titles, digest := studyNews(t, s, 24); len(titles) != DefaultStudyNews || strings.Contains(digest, cut) {
		t.Errorf("got %d of %d articles, said to be cut: %v", len(titles), DefaultStudyNews, strings.Contains(digest, cut))
	}

	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT id, true, 'One too many', true, now() - interval '20 hours' FROM source LIMIT 1`)
	oldest := dbtest.Rows[string](t, pool, `
		SELECT to_char(min(published_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM news_item WHERE title <> 'One too many'`)[0]
	titles, digest := studyNews(t, s, 24)
	if len(titles) != DefaultStudyNews || slices.Contains(titles, "One too many") {
		t.Errorf("got %d articles, want the newest %d", len(titles), DefaultStudyNews)
	}
	if want := "_Only the newest 100 articles, back to " + oldest + "._"; !strings.Contains(digest, want) {
		t.Errorf("the digest lacks %q:\n%.300s", want, digest)
	}

	// More than one query returns, whatever the caller wants.
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT source.id, true, 'Old ' || n, true, date_trunc('minute', now()) - make_interval(days => 2, mins => n)
		FROM (SELECT id FROM source LIMIT 1) AS source, generate_series(1, $1) n`, maxRowLimit)
	oldest = dbtest.Rows[string](t, pool, `
		SELECT to_char(published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM news_item
		ORDER BY published_at DESC OFFSET $1 LIMIT 1`, maxRowLimit-1)[0]
	s = New(pool, nil, studySleeper(t, map[string]string{"/state/nfl": inSeason, "/user/7/leagues/nfl/2026": "[]"}))
	for userID, want := range map[string]string{
		"":  "\n\n_Only the newest 500 articles, back to " + oldest + "._\n\n",
		"7": "_The last 72 hours, but only the newest 500 articles, back to " + oldest + ". My leagues: none._",
	} {
		got := getStudyMaterial(t, s, &StudyOptions{Hours: 72, MaxNews: 2 * maxRowLimit, UserID: userID})
		if digest := fmt.Sprint(got["digest"]); !strings.Contains(digest, want) {
			t.Errorf("the digest lacks %q:\n%.300s", want, digest)
		}
	}
}

// The news about a kicker or fullback whom nobody has does not count, but is not that of the
// player named before them either.
func TestIntegration_StudyMaterialKeepsNewsOfKickersApart(t *testing.T) {
	s, pool := newStudyService(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, position, fantasy_positions, team, active) VALUES
			('90', 'Josh Allen', 'QB', '{QB}', 'BUF', true), ('91', 'Tyler Bass', 'K', '{K}', 'BUF', true),
			('92', 'Reggie Gilliam', 'FB', '{RB}', 'BUF', true)`)
	for _, a := range []storedArticle{
		{title: "Bills win", summary: "Josh Allen had 300 yards while kicker Tyler Bass was placed on injured reserve.", age: "1 hour"},
		{title: "Bills notes", summary: "Josh Allen had 300 yards. Fullback Reggie Gilliam left. He was ruled out.", age: "2 hours"},
		{title: "Week 17 waiver wire kickers", summary: "Tyler Bass faces a weak defense.", age: "3 hours"},
	} {
		storeStudyArticle(t, pool, &a)
	}
	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: -1, MaxNews: -1, UserID: "7"})
	articles := rowsOf(t, got, "recent_news")
	news := make([]string, len(articles))
	for i, item := range articles {
		news[i] = fmt.Sprintf("%v %v %v", item["tier"], item["player_names"], item["signals"])
	}
	if want := []string{
		"other [Josh Allen Tyler Bass] [performance]", "other [Josh Allen Reggie Gilliam] [performance]", "other [Tyler Bass] []",
	}; !slices.Equal(news, want) {
		t.Errorf("news\n got %q\nwant %q", news, want)
	}
	if watchlist := rowsOf(t, got, "market_watchlist"); len(watchlist) != 0 {
		t.Errorf("market_watchlist = %v, want none", watchlist)
	}
}

// A lineup slot can start a player at any position that Sleeper lists for fantasy football.
func TestIntegration_StudyMaterialStartsPlayersAtFantasyPositions(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, "INSERT INTO source (name, url) VALUES ('ESPN', 'https://news.test') ON CONFLICT (name) DO NOTHING")
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, position, fantasy_positions, team, active) VALUES
			('1', 'Travis Hunter', 'DB', '{DB,WR}', 'JAX', true), ('2', 'Myles Garrett', 'DE', '{DL}', 'CLE', true),
			('3', 'Jack Campbell', 'LB', '{}', 'DET', true), ('4', 'Tyler Bass', 'K', '{K}', 'BUF', true)`)
	const team = `[{"roster_id":1,"owner_id":"7","players":["0"]}]`
	s := New(pool, nil, studySleeper(t, map[string]string{
		"/state/nfl": inSeason,
		"/user/7/leagues/nfl/2026": `[{"league_id":"1","name":"Mine","status":"in_season"},
			{"league_id":"2","name":"Offense","status":"in_season","roster_positions":["QB","RB","WR","TE","FLEX","BN"]},
			{"league_id":"3","name":"Defense","status":"in_season","roster_positions":["DL","IDP_FLEX","BN"]}]`,
		"/league/1/rosters": `[{"roster_id":1,"owner_id":"7","players":["1","2","3","4"]}]`,
		"/league/2/rosters": team, "/league/3/rosters": team,
	}))
	storeStudyArticle(t, pool, &storedArticle{
		title: "Travis Hunter, Myles Garrett, Jack Campbell and Tyler Bass are questionable", age: "1 hour",
	})
	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: -1, MaxNews: -1, UserID: "7"})
	free := map[string]string{}
	for _, p := range rowsOf(t, got, "my_players") {
		free[fmt.Sprint(p["full_name"])] = fmt.Sprint(p["free_agent_in"])
	}
	assertSameJSON(t, "free agents", free, map[string]string{
		"Travis Hunter": "[Offense Defense]", "Myles Garrett": "[Defense]", "Jack Campbell": "[Defense]", "Tyler Bass": "<nil>",
	})
}

func TestIntegration_StudyMaterialOnlyTracksSkillPositionsAndExactPeople(t *testing.T) {
	s, pool := newStudyService(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, position, team, active) VALUES
			('90', 'Jonathan Taylor', 'RB', 'IND', true),
			('91', 'Jake Bates', 'K', 'DET', true),
			('92', 'Kyle Juszczyk', 'FB', 'SF', true),
			('93', 'Zac Thomas', 'T', 'NE', true)`) // has the first name of the coach
	for _, a := range []storedArticle{
		{
			title:   "Jonathan Taylor logs 90 yards",
			summary: "Jonathan Taylor had 90 yards. Bengals coach Zac Taylor ruled out Jack Campbell. Taylor said Campbell is week-to-week.",
			age:     "1 hour",
		},
		{title: "Jake Bates signs extension, Kyle Juszczyk sidelined", summary: "Jake Bates signed and Kyle Juszczyk is out.", age: "2 hours"},
	} {
		storeStudyArticle(t, pool, &a)
	}

	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: -1, MaxNews: -1, UserID: "7"})
	watchlist := rowsOf(t, got, "market_watchlist")
	if len(watchlist) != 0 {
		t.Errorf("market_watchlist = %v, want none (no injury on Jonathan Taylor, no K/FB watchlist)", watchlist)
	}
}

func TestIntegration_StudyMaterialStoriesBeyondNewsLimitAndBetting(t *testing.T) {
	s, pool := newStudyService(t)
	// Older betting article in story 2 outside the 24h window, plus a newer real article in story 2.
	storeStudyArticle(t, pool, &storedArticle{
		story: "2", title: "Eagles vs. Cowboys odds, predictions", summary: "Take the points.", age: "30 hours",
	})
	storeStudyArticle(t, pool, &storedArticle{
		story: "2", title: "Tanner McKee named starter for Sunday", summary: "Tanner McKee will start.", age: "10 minutes",
	})
	// Stories whose recent articles sit behind maxRowLimit newer unclustered items, plus a betting-only cluster there.
	for _, a := range []storedArticle{
		{story: "1", title: "Bucky Irving sidelined for Week 17", summary: "Bucky Irving will not play.", age: "20 hours"},
		{story: "1", title: "Buccaneers RB Bucky Irving ruled out", summary: "Bucky Irving is out.", age: "21 hours"},
		{story: "2", title: "Cowboys vs. Eagles point spread", summary: "Philadelphia is favored.", age: "19 hours"},
		{story: "3", title: "Best Bets for Sunday", summary: "Take the over.", age: "18 hours"},
		{story: "4", title: "Bijan Robinson is questionable", summary: "He has a sore knee.", age: "22 hours"},
	} {
		storeStudyArticle(t, pool, &a)
	}
	dbtest.Exec(t, pool, `
		INSERT INTO news_item (source_id, is_news, title, is_relevant, published_at)
		SELECT source.id, true, 'Filler ' || n, true, now() - make_interval(mins => n + 15)
		FROM (SELECT id FROM source WHERE name = 'ESPN') AS source, generate_series(1, $1) n`, maxRowLimit)

	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: -1, MaxNews: 10, UserID: "7"})
	stories := rowsOf(t, got, "stories")
	summary := make([]string, 0, len(stories))
	for _, st := range stories {
		summary = append(summary, fmt.Sprintf("%s|%v|%v|%v", st["title"], st["tier"], st["item_count"], st["player_names"]))
	}
	want := []string{
		"Bucky Irving sidelined for Week 17|my_players|2|[Bucky Irving]",
		"Bijan Robinson is questionable|my_players|1|[Bijan Robinson]",
		"Tanner McKee named starter for Sunday|market_watchlist|1|[Tanner McKee]",
	}
	if !slices.Equal(summary, want) {
		t.Fatalf("stories = %q, want %q", summary, want)
	}
	if first, last := stories[2]["first_seen_at"], stories[2]["last_seen_at"]; first != last {
		t.Errorf("older betting article leaked into story 2 window: first=%v last=%v", first, last)
	}
	if mine := values(rowsOf(t, got, "my_players"), "full_name"); !slices.Equal(mine, []string{"Bucky Irving", "Bijan Robinson"}) {
		t.Errorf("my_players = %q, want [Bucky Irving, Bijan Robinson]", mine)
	}
	// The only article of the last story is in the news, and those of the others are too old for that.
	const tiers = `## My Rostered Players

### Top Stories

- **Bucky Irving sidelined for Week 17** (2 articles) [injury]
  Players: Bucky Irving (RB TB; Alpha)
- **Bijan Robinson is questionable** (1 article) [injury]
  Players: Bijan Robinson (RB ATL; Alpha, Beta)

## Market Watchlist

### News

- **Tanner McKee named starter for Sunday** (ESPN)`
	if digest := fmt.Sprint(got["digest"]); !strings.Contains(digest, tiers) {
		t.Errorf("the digest lacks\n%s\n:\n%.900s", tiers, digest)
	}
}

// Past the articles that are read, a story is left out rather than shown unread.
func TestIntegration_StudyMaterialStoriesPastTwoLimits(t *testing.T) {
	s, pool := newStudyService(t)
	for _, a := range []storedArticle{
		{story: "1", title: "Buccaneers place their top runner on injured reserve", summary: "Bucky Irving goes on IR.", age: "20 hours"},
		{story: "1", title: "Buccaneers lose their lead back", summary: "Bucky Irving is hurt.", age: "21 hours"},
		{story: "1", title: "Buccaneers at full strength", summary: "Bucky Irving practices.", age: "40 hours"},
		{story: "1", title: "Buccaneers vs. Falcons odds", summary: "Take the over.", age: "50 hours"},
		{story: "2", title: "Bijan Robinson props", summary: "Take the over.", age: "20 hours"},
		{story: "2", title: "Best bets on Bijan Robinson", summary: "Take the under.", age: "21 hours"},
	} {
		storeStudyArticle(t, pool, &a)
	}
	dbtest.Exec(t, pool, `
		WITH filler AS (INSERT INTO story_cluster SELECT FROM generate_series(1, $1) RETURNING id)
		INSERT INTO news_item (source_id, cluster_id, is_news, title, is_relevant, published_at)
		SELECT source.id, filler.id, true, 'Filler', true, now() - interval '1 hour'
		FROM (SELECT id FROM source WHERE name = 'ESPN') AS source, filler`, 2*maxRowLimit)

	got := getStudyMaterial(t, s, &StudyOptions{Hours: 24, MaxStories: 2, MaxNews: 0, UserID: "7"})
	first := rowsOf(t, got, "stories")[0]
	if first["title"] != "Buccaneers place their top runner on injured reserve" || first["tier"] != tierMine || first["item_count"] != 2 {
		t.Errorf("first story %v, want the one about Bucky Irving", first)
	}
	want := dbtest.Rows[string](t, pool, `
		SELECT to_char(published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM news_item
		WHERE title = 'Buccaneers at full strength'`)[0]
	if first["first_seen_at"] != want {
		t.Errorf("the story began %v, want %s: before the window, but without the odds", first["first_seen_at"], want)
	}
	if digest := fmt.Sprint(got["digest"]); strings.Contains(digest, "props") {
		t.Errorf("the digest has a story for bettors:\n%s", digest)
	}
}
