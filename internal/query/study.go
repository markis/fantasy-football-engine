package query

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ff-engine/internal/htmlx"
	"ff-engine/internal/util"
)

// Formats of the study material. None has a text twice.
const (
	StudyBoth     = "both"     // the digest with the texts, and the lists without them
	StudyMarkdown = "markdown" // only the digest
	StudyJSON     = "json"     // only the lists, with the texts
)

// The tiers of the news, and the keys of the lists with the players of the first two.
const (
	tierMine   = "my_players"
	tierMarket = "market_watchlist"
	tierOther  = "other"
)

const (
	// DefaultStudyStories and DefaultStudyNews bound the stories and the articles unless
	// the caller does. A normal day has about 40 articles, a busy Sunday can have 90.
	DefaultStudyStories = 10
	DefaultStudyNews    = 100
	// feedTextLimit bounds the text of a feed that stands in for a summary, in bytes.
	feedTextLimit = 400
	// maxStoryArticles bounds the articles of stories that are read past maxRowLimit.
	maxStoryArticles = 2000
)

var errStudyFormat = errors.New("format must be " + StudyMarkdown + ", " + StudyJSON + " or " + StudyBoth)

// StudyOptions says what GetStudyMaterial returns.
type StudyOptions struct {
	Hours      int    // 24 unless positive
	MaxStories int    // 0 for none, 10 if negative
	MaxNews    int    // 0 for none, 100 if negative
	Format     string // StudyBoth if empty
	UserID     string // the Sleeper user whose teams the news is sorted for, if any
}

// studyArticle is an article for the digest: the model found something in it, or it still
// waits for its summary.
const studyArticle = relevantArticle + ` AND ni.news_story_model IS DISTINCT FROM 'skipped:nothing'`

// studyItem is a story or an article of the study material.
type studyItem struct {
	newsMentions // the players it names, those of the user first

	fields        map[string]any // as the tool returns it
	id            string
	story         string // the id of an article's story, if it has one
	title         string
	count         int // the articles of a story
	summary       string
	summarySource string // summaryOfAI, or summaryOfFeed as long as there is no other
	facts         []string
	tier          string // empty without the teams of a user
}

// The sources of a summary.
const (
	summaryOfAI   = "ai"
	summaryOfFeed = "feed"
)

// GetStudyMaterial returns the stories and the news of the last hours for an agent that
// studies them: as a digest, as lists, or both. With a user, the news about the user's
// players come first, then what changes the value of others, then the rest.
func (s *Service) GetStudyMaterial(ctx context.Context, opts *StudyOptions) (map[string]any, error) {
	format := cmp.Or(opts.Format, StudyBoth)
	if !slices.Contains([]string{StudyBoth, StudyMarkdown, StudyJSON}, format) {
		return nil, fmt.Errorf("%w, not %q", errStudyFormat, format)
	}
	material := &studyMaterial{hours: orDefaultPositive(opts.Hours, 24)}
	if opts.UserID != "" {
		material.rosters, material.rostersErr = s.studyRosters(ctx, opts.UserID)
		if material.rostersErr != nil {
			slog.Warn("study material without rosters", "err", material.rostersErr)
		}
	}
	maxStories, maxNews := opts.MaxStories, opts.MaxNews
	if maxStories < 0 {
		maxStories = DefaultStudyStories
	}
	if maxNews < 0 {
		maxNews = DefaultStudyNews
	}

	index, err := s.studyPlayers(ctx, material.rosters)
	if err != nil {
		return nil, err
	}
	news, err := s.studyNews(ctx, material.hours, index)
	if err != nil {
		return nil, err
	}
	stories, err := s.studyStories(ctx, material.hours, index, news)
	if err != nil {
		return nil, err
	}
	material.oldest = news.oldest
	material.selectItems(stories, news.shown, maxStories, maxNews)

	if format == StudyMarkdown {
		return map[string]any{"digest": material.digest()}, nil
	}
	result := material.lists(format == StudyJSON)
	if format == StudyBoth {
		result["digest"] = material.digest()
	}
	return result, nil
}

// studyPlayers returns the players that the news is searched for: those at a skill
// position, fullbacks and kickers who have a team, and everyone on a team of the user's
// leagues. Of players with one name the most valuable is meant. Team defenses are left
// out, because every article about a team has their name.
func (s *Service) studyPlayers(ctx context.Context, rosters *studyRosters) (playerIndex, error) {
	var rostered []string
	if rosters != nil {
		rostered = rosters.rostered()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.sleeper_player_id, `+playerNameSQL+`, COALESCE(p.position, ''),
		       COALESCE(NULLIF(p.team_abbr, ''), p.team, '') AS nfl_team, COALESCE(p.injury_status, ''),
		       COALESCE(NULLIF(p.fantasy_positions, '{}'), ARRAY[p.position])
		FROM player p
		LEFT JOIN player_ranking r ON r.player_id = p.id AND r.source = $2 AND r.market = $3
		WHERE p.position <> 'DEF' AND (p.sleeper_player_id = ANY($1)
		   OR p.active AND p.position IN ('QB', 'RB', 'FB', 'WR', 'TE', 'K') AND COALESCE(NULLIF(p.team_abbr, ''), p.team, '') <> '')
		ORDER BY r.trade_value DESC NULLS LAST, p.sleeper_player_id
	`, rostered, srcDynastyDaddy, dynastyDaddyMarket)
	if err != nil {
		return nil, fmt.Errorf("query players: %w", err)
	}
	players, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*studyPlayer, error) {
		var p studyPlayer
		return &p, row.Scan(&p.id, &p.name, &p.position, &p.team, &p.injuryStatus, &p.startsAs)
	})
	if err != nil {
		return nil, fmt.Errorf("read players: %w", err)
	}
	if rosters != nil {
		for _, p := range players {
			p.leagues, p.freeAgentIn = rosters.of(p.id, p.startsAs...)
			p.offMarket = (p.position == "K" || p.position == "FB") && !slices.Contains(rostered, p.id)
		}
	}
	firstNames, err := s.firstNames(ctx)
	if err != nil {
		return nil, err
	}
	index := newPlayerIndex(players)
	index.addFirstNames(firstNames)
	return index, nil
}

// firstNames returns the first names of all players, also of those that no news is searched for.
func (s *Service) firstNames(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT split_part(`+playerNameSQL+`, ' ', 1) FROM player p WHERE p.position <> 'DEF'`)
	if err != nil {
		return nil, fmt.Errorf("query first names: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read first names: %w", err)
	}
	return names, nil
}

// studyArticles are the articles of a digest, the newest first.
type studyArticles struct {
	shown   []*studyItem
	cluster []*studyItem // recent clustered articles past maxRowLimit
	kept    []string     // the ids of those that a story can have: read, and not for bettors
	oldest  string       // when the last one was published, if the window has more than one query returns
}

type clusterArticle struct {
	item   *studyItem
	recent bool
}

// studyNews returns the articles of the last hours with the players that they name. An
// article for bettors is hidden, unless something happened to one of its players.
func (s *Service) studyNews(ctx context.Context, hours int, index playerIndex) (*studyArticles, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT ni.id::text, COALESCE(ni.cluster_id::text, ''), COALESCE(ni.title, ''), COALESCE(ni.url, ''), s.name,
		       COALESCE(ni.published_at, ni.fetched_at), COALESCE(ni.news_story, ''), left(COALESCE(ni.summary_short, ''), 4000)
		FROM news_item ni JOIN source s ON s.id = ni.source_id
		WHERE COALESCE(ni.quality_score, 0) >= 0 AND `+studyArticle+`
		  AND COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(hours => $1)
		ORDER BY COALESCE(ni.published_at, ni.fetched_at) DESC LIMIT $2
	`, hours, maxRowLimit)
	if err != nil {
		return nil, fmt.Errorf("query study news: %w", err)
	}
	news, err := pgx.CollectRows(rows, scanStudyArticle)
	if err != nil {
		return nil, fmt.Errorf("read study news: %w", err)
	}
	result := &studyArticles{kept: []string{}}
	if len(news) == maxRowLimit {
		result.oldest = strField(news[len(news)-1].fields, colPublishedAt)
	}
	result.shown, err = s.classifyStudyArticles(ctx, index, news)
	if err != nil {
		return nil, err
	}
	for _, article := range result.shown {
		result.kept = append(result.kept, article.id)
	}
	if len(news) == maxRowLimit || slices.ContainsFunc(news, func(a *studyItem) bool { return a.story != "" }) {
		if err := s.studyClusterNews(ctx, hours, index, news, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *Service) classifyStudyArticles(
	ctx context.Context,
	index playerIndex,
	articles []*studyItem,
) ([]*studyItem, error) {
	facts, err := s.studyFacts(ctx, articles)
	if err != nil {
		return nil, err
	}
	var shown []*studyItem
	for _, article := range articles {
		mentions, known := index.read(article.title, article.summary)
		article.newsMentions = *mentions
		for i := range facts[article.id] {
			article.addFact(index.readFact(&facts[article.id][i], known), facts[article.id][i].text)
		}
		if forBettors(article.title) && article.allSignals()&signalEvents == 0 {
			continue
		}
		article.sortPlayers()
		shown = append(shown, article)
	}
	return shown, nil
}

func (s *Service) studyClusterNews(
	ctx context.Context,
	hours int,
	index playerIndex,
	seen []*studyItem,
	result *studyArticles,
) error {
	seenIDs := make([]string, len(seen))
	for i, a := range seen {
		seenIDs[i] = a.id
	}
	rows, err := s.pool.Query(ctx, `
		SELECT ni.id::text, ni.cluster_id::text, COALESCE(ni.title, ''),
		       COALESCE(ni.news_story, ''), left(COALESCE(ni.summary_short, ''), 4000),
		       COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(hours => $1)
		FROM news_item ni
		WHERE ni.cluster_id IN (
			SELECT ni.cluster_id FROM news_item ni
			WHERE ni.cluster_id IS NOT NULL AND COALESCE(ni.quality_score, 0) >= 0 AND `+studyArticle+`
			  AND COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(hours => $1)
		)
		  AND COALESCE(ni.quality_score, 0) >= 0 AND `+studyArticle+`
		  AND ni.id <> ALL($2::uuid[])
		ORDER BY COALESCE(ni.published_at, ni.fetched_at) DESC LIMIT $3
	`, hours, seenIDs, maxStoryArticles)
	if err != nil {
		return fmt.Errorf("query study cluster news: %w", err)
	}
	extra, err := pgx.CollectRows(rows, scanClusterArticle)
	if err != nil {
		return fmt.Errorf("read study cluster news: %w", err)
	}
	if len(extra) == 0 {
		return nil
	}
	items := make([]*studyItem, len(extra))
	recent := make(map[string]bool, len(extra))
	for i, row := range extra {
		items[i] = row.item
		recent[row.item.id] = row.recent
	}
	kept, err := s.classifyStudyArticles(ctx, index, items)
	if err != nil {
		return err
	}
	for _, item := range kept {
		result.kept = append(result.kept, item.id)
		if recent[item.id] {
			result.cluster = append(result.cluster, item)
		}
	}
	return nil
}

func scanClusterArticle(row pgx.CollectableRow) (clusterArticle, error) {
	var article studyItem
	var feedSummary string
	var recent bool
	err := row.Scan(&article.id, &article.story, &article.title, &article.summary, &feedSummary, &recent)
	if err != nil {
		return clusterArticle{}, err //nolint:wrapcheck // CollectRows returns it, and its caller wraps it
	}
	if article.summary == "" {
		article.summary = feedText(feedSummary)
	}
	return clusterArticle{item: &article, recent: recent}, nil
}

func scanStudyArticle(row pgx.CollectableRow) (*studyItem, error) {
	var article studyItem
	var url, source, feedSummary string
	var published time.Time
	err := row.Scan(&article.id, &article.story, &article.title, &url, &source, &published, &article.summary, &feedSummary)
	if err != nil {
		return nil, err //nolint:wrapcheck // CollectRows returns it, and its caller wraps it
	}
	article.summarySource = summaryOfAI
	if article.summary == "" {
		article.summary, article.summarySource = feedText(feedSummary), summaryOfFeed
	}
	article.fields = map[string]any{
		"id": article.id, colTitle: article.title, colURL: url, colSource: source, "is_relevant": true,
		colPublishedAt: published.UTC().Format(time.RFC3339),
	}
	return &article, nil
}

var feedFooterRe = regexp.MustCompile(
	`\s*(Visit RotoWire\.com for more analysis on this update\.|read more »|The post .* appeared first on .*)$`)

// feedText returns the text that a feed gives for an article, without markup and the
// footer of the website, and shortened: some feeds have the whole article.
func feedText(description string) string {
	text := feedFooterRe.ReplaceAllString(htmlx.ExtractText(description), "")
	if len(text) <= feedTextLimit {
		return text
	}
	short := util.TruncateRunes(text, feedTextLimit)
	if end := strings.LastIndexByte(short, ' '); end > 0 {
		short = short[:end]
	}
	return short + "…"
}

// studyFacts returns the facts of each article by its id.
func (s *Service) studyFacts(ctx context.Context, news []*studyItem) (map[string][]studyFact, error) {
	ids := make([]string, len(news))
	for i, article := range news {
		ids[i] = article.id
	}
	rows, err := s.pool.Query(ctx, `
		SELECT news_item_id::text, fact_text, topics FROM fact
		WHERE news_item_id = ANY($1::uuid[]) ORDER BY news_item_id, extracted_at, id`, ids)
	if err != nil {
		return nil, fmt.Errorf("query study facts: %w", err)
	}
	defer rows.Close()
	facts := map[string][]studyFact{}
	for rows.Next() {
		var id string
		var fact studyFact
		if err := rows.Scan(&id, &fact.text, &fact.topics); err != nil {
			return nil, fmt.Errorf("scan study fact: %w", err)
		}
		facts[id] = append(facts[id], fact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read study facts: %w", err)
	}
	return facts, nil
}

// addFact adds what a fact says about the players that the article names. The text of a
// long article names many others. Of those only the user's matter, and since neither the
// headline nor the summary has them, the fact is shown.
func (item *studyItem) addFact(fact *newsMentions, text string) {
	show := false
	for _, p := range fact.players {
		_, named := item.signals[p]
		if named || p.mine() {
			item.add(p, fact.signals[p])
			show = show || !named
		}
	}
	if show {
		item.facts = append(item.facts, text)
	}
}

// studyStories returns the most important stories of the last hours, made from the kept
// articles. A story is about the players that most of its articles name, or about all if
// they do not agree.
func (s *Service) studyStories(
	ctx context.Context,
	hours int,
	index playerIndex,
	news *studyArticles,
) ([]*studyItem, error) {
	rows, err := s.stories(ctx, hours, maxRowLimit, studyArticle+" AND ni.id = ANY($3::uuid[])", news.kept)
	if err != nil {
		return nil, err
	}
	articles := map[string][]*studyItem{}
	for _, article := range slices.Concat(news.shown, news.cluster) {
		articles[article.story] = append(articles[article.story], article)
	}
	stories := make([]*studyItem, len(rows))
	for i, row := range rows {
		story := &studyItem{fields: row, id: strField(row, "id"), title: strField(row, colTitle)}
		if count, ok := row["item_count"].(int); ok {
			story.count = count
		}
		story.newsMentions = storyMentions(story.title, articles[story.id], index)
		story.sortPlayers()
		stories[i] = story
	}
	return stories, nil
}

func storyMentions(title string, articles []*studyItem, index playerIndex) newsMentions {
	named := map[*studyPlayer]int{}
	var all newsMentions
	for _, article := range articles {
		for _, p := range article.players {
			named[p]++
			all.add(p, article.signals[p])
		}
	}
	var chosen newsMentions
	for _, p := range all.players {
		if 2*named[p] > len(articles) {
			chosen.add(p, all.signals[p])
		}
	}
	if len(chosen.players) == 0 {
		chosen = all
	}
	if len(chosen.players) == 0 {
		mentions, _ := index.read(title, "")
		chosen = *mentions
	}
	return chosen
}

// sortPlayers puts the players of the user first.
func (n *newsMentions) sortPlayers() {
	slices.SortStableFunc(n.players, func(a, b *studyPlayer) int {
		switch {
		case a.mine() && !b.mine():
			return -1
		case b.mine() && !a.mine():
			return 1
		}
		return 0
	})
}

// findTier returns the tier of news about these players: of the user's own, or of others
// if it changes what they are worth.
func (n *newsMentions) findTier() string {
	if len(n.players) > 0 && n.players[0].mine() {
		return tierMine
	}
	if slices.ContainsFunc(n.players, func(p *studyPlayer) bool { return n.signals[p].isMove() }) {
		return tierMarket
	}
	return tierOther
}

// allSignals returns what the news says about any player.
func (n *newsMentions) allSignals() signalSet {
	var all signalSet
	for _, said := range n.signals {
		all |= said
	}
	return all
}

// said returns the signals of the news: in the tier of the user's players those about
// them, else all.
func (item *studyItem) said() signalSet {
	var said signalSet
	for _, p := range item.players {
		if item.tier != tierMine || p.mine() {
			said |= item.signals[p]
		}
	}
	return said
}

// studyMaterial is what GetStudyMaterial returns, before it has its format.
type studyMaterial struct {
	hours         int
	rosters       *studyRosters // nil without the teams of a user
	rostersErr    error
	stories, news []*studyItem
	hidden        map[string]int // articles over the limit, by tier
	oldest        string         // see studyArticles
}

// selectItems keeps the stories and articles for the limits. Without tiers these are the
// first ones.
func (m *studyMaterial) selectItems(stories, news []*studyItem, maxStories, maxNews int) {
	if m.rosters != nil {
		for _, item := range slices.Concat(stories, news) {
			item.tier = item.findTier()
		}
	}
	m.stories, _ = mostRelevant(stories, maxStories)
	m.news, m.hidden = mostRelevant(news, maxNews)
}

// mostRelevant returns at most limit items, by tier, and how many of each tier are left
// out. The user's players come first, but a third is for the market if it has as much.
func mostRelevant(items []*studyItem, limit int) ([]*studyItem, map[string]int) {
	byTier := map[string][]*studyItem{}
	for _, item := range items {
		byTier[item.tier] = append(byTier[item.tier], item)
	}
	reserved := min(len(byTier[tierMarket]), limit/3)
	selected, hidden := []*studyItem{}, map[string]int{}
	for _, tier := range []string{tierMine, tierMarket, tierOther, ""} {
		places := limit - len(selected)
		if tier == tierMine {
			places -= reserved
		}
		places = min(places, len(byTier[tier]))
		selected = append(selected, byTier[tier][:places]...)
		hidden[tier] = len(byTier[tier]) - places
	}
	return selected, hidden
}

// lists returns the stories, the articles and, with the teams of a user, the players that
// they are about. withText adds the texts that the digest has otherwise.
func (m *studyMaterial) lists(withText bool) map[string]any {
	stories, news := make([]map[string]any, len(m.stories)), make([]map[string]any, len(m.news))
	for i, story := range m.stories {
		stories[i] = story.describe()
	}
	for i, article := range m.news {
		fields := article.describe()
		if withText && article.summary != "" {
			fields["summary"], fields["summary_source"] = article.summary, article.summarySource
		}
		if withText && len(article.facts) > 0 {
			fields["facts"] = article.facts
		}
		news[i] = fields
	}
	result := map[string]any{"stories": stories, "recent_news": news}
	switch {
	case m.rostersErr != nil:
		result["roster_context"] = map[string]any{"error": m.rostersErr.Error()}
	case m.rosters != nil:
		result["roster_context"] = m.rosters.describe()
		result[tierMine], result[tierMarket] = m.players()
	}
	return result
}

// describe returns a story or an article as the tool shows it.
func (item *studyItem) describe() map[string]any {
	ids, names := make([]string, len(item.players)), make([]string, len(item.players))
	for i, p := range item.players {
		ids[i], names[i] = p.id, p.name
	}
	item.fields["player_ids"], item.fields["player_names"] = ids, names
	item.fields["signals"] = item.said().names()
	if item.tier != "" {
		item.fields["tier"] = item.tier
	}
	return item.fields
}

// players returns the user's players with news, and the others that the news makes worth a
// look. Those that are free agents in a league of the user come first.
func (m *studyMaterial) players() ([]map[string]any, []map[string]any) {
	var all newsMentions
	for _, item := range slices.Concat(m.news, m.stories) {
		for _, p := range item.players {
			all.add(p, item.signals[p])
		}
	}
	mine, free, taken := []map[string]any{}, []map[string]any{}, []map[string]any{}
	for _, p := range all.players {
		entry := map[string]any{
			colPlayerID: p.id, colFullName: p.name, colPosition: p.position, colTeam: p.team, "signals": all.signals[p].names(),
		}
		if p.injuryStatus != "" {
			entry[colInjuryStatus] = p.injuryStatus
		}
		if len(p.freeAgentIn) > 0 {
			entry["free_agent_in"] = p.freeAgentIn
		}
		switch {
		case p.mine():
			entry[colLeagues] = p.leagues
			mine = append(mine, entry)
		case !all.signals[p].isMove():
		case len(p.freeAgentIn) > 0:
			free = append(free, entry)
		default:
			taken = append(taken, entry)
		}
	}
	return mine, append(free, taken...)
}
