package query

import (
	"fmt"
	"slices"
	"strings"
)

// studySections are the headings of the tiers.
var studySections = [...]struct{ tier, heading string }{
	{tierMine, "My Rostered Players"},
	{tierMarket, "Market Watchlist"},
}

// digest returns the material as Markdown.
func (m *studyMaterial) digest() string {
	var md strings.Builder
	md.WriteString("# Self-Study Material\n\n")
	if m.rosters == nil {
		m.writeFlat(&md)
		return md.String()
	}

	reach := ""
	if m.oldest != "" {
		reach = fmt.Sprintf(", but only the newest %d articles, back to %s", maxRowLimit, m.oldest)
	}
	fmt.Fprintf(&md, "_The last %d hours%s. My leagues: %s.%s_\n\n", m.hours, reach, m.rosters.names(), m.rosters.skippedNote())
	for _, section := range studySections {
		fmt.Fprintf(&md, "## %s\n\n", section.heading)
		m.writeTier(&md, section.tier)
	}
	if m.count(tierOther)+m.hidden[tierOther] > 0 {
		md.WriteString("## Other Headlines\n\n")
		for _, article := range m.news {
			if article.tier == tierOther {
				fmt.Fprintf(&md, "- %s (%s)\n", article.title, article.fields[colSource])
			}
		}
		m.writeHidden(&md, tierOther)
	}
	return strings.TrimRight(md.String(), "\n") + "\n"
}

// writeFlat writes the stories and the news without tiers.
func (m *studyMaterial) writeFlat(md *strings.Builder) {
	fmt.Fprintf(md, "_Generated for the last %d hours._\n\n", m.hours)
	if m.rostersErr != nil {
		fmt.Fprintf(md, "_Without roster context: %v._\n\n", m.rostersErr)
	}
	md.WriteString("## Top Stories\n\n")
	for _, story := range m.stories {
		fmt.Fprintf(md, "### %s\n", story.title)
		fmt.Fprintf(md, "- Items: %v | Importance: %v\n\n", story.count, story.fields["importance_score"])
	}
	md.WriteString("## Recent News\n\n")
	if len(m.news) > 0 && (m.hidden[""] > 0 || m.oldest != "") {
		fmt.Fprintf(md, "_Only the newest %d articles, back to %v._\n\n", len(m.news), m.news[len(m.news)-1].fields[colPublishedAt])
	}
	for _, article := range m.news {
		fmt.Fprintf(md, "- **%s** (%s)\n", article.title, article.fields[colSource])
		article.writeText(md)
	}
}

func (m *studyMaterial) count(tier string) int {
	n := 0
	for _, article := range m.news {
		if article.tier == tier {
			n++
		}
	}
	return n
}

// writeTier writes the stories and the articles of a tier. A story of one article is
// left out if the article follows.
func (m *studyMaterial) writeTier(md *strings.Builder, tier string) {
	heading := "### Top Stories\n\n"
	for _, story := range m.stories {
		if story.tier != tier || (story.count == 1 && m.hasArticleOf(story)) {
			continue
		}
		articles := "1 article"
		if story.count != 1 {
			articles = fmt.Sprintf("%d articles", story.count)
		}
		fmt.Fprintf(md, "%s- **%s** (%s)%s\n", heading, story.title, articles, story.tags())
		story.writePlayers(md)
		heading = ""
	}
	if heading == "" {
		md.WriteString("\n")
	}

	if m.count(tier) > 0 {
		md.WriteString("### News\n\n")
	} else if m.hidden[tier] == 0 {
		if heading != "" {
			md.WriteString("_No news._\n\n")
		}
		return
	}
	for _, article := range m.news {
		if article.tier == tier {
			fmt.Fprintf(md, "- **%s** (%s)%s\n", article.title, article.fields[colSource], article.tags())
			article.writePlayers(md)
			article.writeText(md)
		}
	}
	if m.count(tier) > 0 {
		md.WriteString("\n")
	}
	m.writeHidden(md, tier)
}

// hasArticleOf tells whether an article of a story is in the news.
func (m *studyMaterial) hasArticleOf(story *studyItem) bool {
	return slices.ContainsFunc(m.news, func(article *studyItem) bool { return article.story == story.id })
}

// writeHidden says how many articles of a tier are over the limit.
func (m *studyMaterial) writeHidden(md *strings.Builder, tier string) {
	if n := m.hidden[tier]; n > 0 {
		fmt.Fprintf(md, "_%d more, see max_news._\n\n", n)
	}
}

// tags returns the signals in brackets.
func (item *studyItem) tags() string {
	if names := item.said().names(); len(names) > 0 {
		return " [" + strings.Join(names, ", ") + "]"
	}
	return ""
}

// writePlayers names the user's players, and the others that the news makes worth a look.
func (item *studyItem) writePlayers(md *strings.Builder) {
	var players []string
	for _, p := range item.players {
		if !p.mine() && !item.signals[p].isMove() {
			continue
		}
		about := []string{strings.TrimSpace(p.position + " " + p.team)}
		if p.mine() {
			about = append(about, strings.Join(p.leagues, ", "))
		}
		if len(p.freeAgentIn) > 0 {
			about = append(about, "free agent in "+strings.Join(p.freeAgentIn, ", "))
		}
		players = append(players, fmt.Sprintf("%s (%s)", p.name, strings.Join(about, "; ")))
	}
	if len(players) > 0 {
		fmt.Fprintf(md, "  Players: %s\n", strings.Join(players, ", "))
	}
}

// writeText writes the summary of an article and the facts that it does not have.
func (item *studyItem) writeText(md *strings.Builder) {
	source := ""
	if item.summarySource == summaryOfFeed {
		source = "From the feed: "
	}
	if item.summary != "" {
		fmt.Fprintf(md, "  > %s%s\n", source, item.summary)
	}
	for _, fact := range item.facts {
		fmt.Fprintf(md, "  - %s\n", fact)
	}
}

// names returns the names of the leagues.
func (r *studyRosters) names() string {
	names := make([]string, len(r.leagues))
	for i := range r.leagues {
		names[i] = r.leagues[i].name
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// skippedNote names the leagues that do not count, and why.
func (r *studyRosters) skippedNote() string {
	if len(r.skipped) == 0 {
		return ""
	}
	leagues := make([]string, len(r.skipped))
	for i, league := range r.skipped {
		leagues[i] = fmt.Sprintf("%s (%s)", league.name, league.reason)
	}
	return " Skipped: " + strings.Join(leagues, ", ") + "."
}
