package query

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"ff-engine/internal/util"
)

const (
	// maxNewsPlayers and maxPlayerNews bound the players of one GetPlayerNews
	// request and the items of each.
	maxNewsPlayers = 20
	maxPlayerNews  = 10

	defaultPlayerNews     = 3
	defaultPlayerNewsDays = 30
)

// playerNewsSQL finds the newest articles that match each name pattern, anywhere
// in the title, story or body. A semantic search is no help here: it ranks by
// likeness, so it misses articles that name a player and returns ones that don't.
// The excerpt shows what the article says about the player, which its title and
// story can leave out.
//
// Searching the texts is the slow part, so recent first picks the articles of the
// period. With the date and the name in one WHERE, Postgres searches every stored
// article before it looks at the date. MATERIALIZED prevents that, and it reads
// each text once instead of once per player.
const playerNewsSQL = `
	WITH recent AS MATERIALIZED (
		SELECT ni.id, ni.title, ni.url, COALESCE(ni.published_at, ni.fetched_at) AS published_at,
		       ni.news_story, s.name AS source_name,
		       concat_ws(E'\n', ni.content_text, ni.news_story, ni.title) AS body
		FROM news_item ni JOIN source s ON s.id = ni.source_id
		WHERE COALESCE(ni.is_news, true) AND COALESCE(ni.quality_score, 0) >= 0
		  AND COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(days => $2)
	)
	SELECT wanted.n, ni.id, ni.title, ni.url, ni.published_at, ni.source_name, ni.news_story,
	       substring(ni.body FROM '(?i).{0,120}' || wanted.pattern || '.{0,200}') AS excerpt
	FROM unnest($1::text[]) WITH ORDINALITY AS wanted (pattern, n)
	CROSS JOIN LATERAL (
		SELECT * FROM recent
		WHERE recent.body ~* wanted.pattern
		ORDER BY recent.published_at DESC NULLS LAST
		LIMIT $3
	) AS ni
	ORDER BY wanted.n, ni.published_at DESC NULLS LAST`

// GetPlayerNews returns the newest articles that name each player, in one query
// for all of them. A player is a Sleeper id or a name; one that is unknown or unclear
// reports found=false, as in GetPlayers. Without a positive days or perPlayer the defaults apply; story
// text is included only when includeStory is set.
func (s *Service) GetPlayerNews(ctx context.Context, refs []string, days, perPlayer int, includeStory bool) ([]map[string]any, error) {
	if len(refs) > maxNewsPlayers {
		return nil, fmt.Errorf("%w: %d requested, at most %d", errTooManyPlayerIDs, len(refs), maxNewsPlayers)
	}
	players, err := s.GetPlayers(ctx, refs)
	if err != nil {
		return nil, err
	}

	result := make([]map[string]any, 0, len(players))
	var named []map[string]any // the entries to find news for
	var names, patterns []string
	for _, p := range players {
		if p[statusFound] == false {
			result = append(result, p)
			continue
		}
		name := strField(p, colFullName)
		entry := map[string]any{
			colPlayerID: p[colPlayerID],
			colFullName: name,
			colPosition: p[colPosition],
			colTeam:     p[colTeam],
			"items":     []map[string]any{},
		}
		result = append(result, entry)
		if pattern := namePattern(name); pattern != "" {
			named = append(named, entry)
			names = append(names, strings.ToLower(name))
			patterns = append(patterns, pattern)
		}
	}
	if len(named) == 0 {
		return result, nil
	}

	shared, err := s.sharedNames(ctx, names)
	if err != nil {
		return nil, err
	}
	items, err := s.newsMatching(ctx, patterns,
		orDefaultPositive(days, defaultPlayerNewsDays),
		min(orDefaultPositive(perPlayer, defaultPlayerNews), maxPlayerNews), includeStory)
	if err != nil {
		return nil, err
	}
	for i, entry := range named {
		if len(items[i]) > 0 {
			entry["items"] = items[i]
		}
		if slices.Contains(shared, names[i]) {
			entry["shared_name"] = true
		}
	}
	return result, nil
}

// newsMatching runs playerNewsSQL and returns the items of each pattern.
func (s *Service) newsMatching(ctx context.Context, patterns []string, days, limit int, includeStory bool) ([][]map[string]any, error) {
	rows, err := s.pool.Query(ctx, playerNewsSQL, patterns, days, limit)
	if err != nil {
		return nil, fmt.Errorf("query player news: %w", err)
	}
	defer rows.Close()

	result := make([][]map[string]any, len(patterns))
	for rows.Next() {
		var n int
		var id uuid.UUID
		var title, url, sourceName, story, excerpt *string
		var publishedAt time.Time
		if err := rows.Scan(&n, &id, &title, &url, &publishedAt, &sourceName, &story, &excerpt); err != nil {
			return nil, fmt.Errorf("scan player news: %w", err)
		}
		item := map[string]any{
			"id":           id.String(),
			colTitle:       util.StrOrEmpty(title),
			colURL:         util.StrOrEmpty(url),
			colSource:      util.StrOrEmpty(sourceName),
			"published_at": publishedAt.UTC().Format(time.RFC3339),
			"excerpt":      strings.TrimSpace(util.StrOrEmpty(excerpt)),
		}
		if includeStory && story != nil && *story != "" {
			item["story"] = *story
		}
		result[n-1] = append(result[n-1], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read player news: %w", err)
	}
	return result, nil
}

// sharedNames returns those of the lower-case names that several active players
// have. An article that names one of them can be about another.
func (s *Service) sharedNames(ctx context.Context, names []string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT lower(p.full_name) FROM player p
		WHERE p.active AND lower(p.full_name) = ANY($1)
		GROUP BY 1 HAVING count(*) > 1`, names)
	if err != nil {
		return nil, fmt.Errorf("query shared names: %w", err)
	}
	defer rows.Close()
	var shared []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan shared name: %w", err)
		}
		shared = append(shared, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read shared names: %w", err)
	}
	return shared, nil
}

// nameGap matches what stands between two parts of a name: spaces, also
// non-breaking ones, and hyphens.
const nameGap = "[\\s\u00a0\u2010\u2011\u2013-]+"

// accented lists the spellings of the letters that names have with accents, the
// plain one first.
var accented = []string{"aáàâäãå", "cç", "eéèêë", "iíìîï", "nñ", "oóòôöõ", "uúùûü"}

// namePattern returns a case-insensitive Postgres regular expression that finds a
// whole name in a text however it is punctuated, or "" for a blank name: "A.J."
// is also "AJ" and "A. J.", and "Ja'Marr" is also "Ja’Marr" and "JaMarr". It
// leaves a suffix such as "Jr." out, because articles often do.
func namePattern(name string) string {
	parts := cutNameSuffix(strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || r == '-' }))
	patterns := make([]string, 0, len(parts))
	for _, part := range parts {
		if pattern := namePartPattern(part); pattern != "" {
			patterns = append(patterns, pattern)
		}
	}
	if len(patterns) == 0 {
		return ""
	}
	return `\m` + strings.Join(patterns, nameGap) + `\M`
}

// namePartPattern is namePattern for a part of a name without spaces.
func namePartPattern(part string) string {
	letters := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, part)
	// "A.J." and "DJ", but not "St."
	initials := len(letters) > 1 && len(letters) <= 3 && letters == strings.ToUpper(letters)

	var sb strings.Builder
	for _, r := range part {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if initials && sb.Len() > 0 {
				sb.WriteString(`\.?\s?`)
			}
			sb.WriteString(letterPattern(unicode.ToLower(r)))
		case strings.ContainsRune("'’‘`", r) && sb.Len() > 0:
			sb.WriteString("['’‘`]?")
		}
	}
	if letters != "" && (initials || strings.HasSuffix(part, ".")) {
		sb.WriteString(`\.?`)
	}
	return sb.String()
}

// plainLetter returns a lower-case letter without its accent.
func plainLetter(r rune) rune {
	for _, spellings := range accented {
		if strings.ContainsRune(spellings, r) {
			return rune(spellings[0])
		}
	}
	return r
}

func letterPattern(r rune) string {
	for _, spellings := range accented {
		if strings.ContainsRune(spellings, r) {
			return "[" + spellings + "]"
		}
	}
	return string(r)
}
