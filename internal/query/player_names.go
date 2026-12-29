package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// maxCandidates bounds the players that an unclear name returns.
const maxCandidates = 10

var errPlayerNotFound = errors.New("no such player, try search_players")

// The ways to look for a player: what playerSearchSQL compares with a wanted text.
const (
	matchID       = "p.sleeper_player_id = wanted.text"
	matchFullName = searchNameSQL + " = wanted.text"
	matchPart     = playerNameSQL + " ~* wanted.text"
)

// searchNameSQL is a player's name as searchName writes it. Sleeper has none for
// a team defense.
const searchNameSQL = `COALESCE(NULLIF(lower(p.search_full_name), ''),
	regexp_replace(lower(` + playerNameSQL + `), '[^[:alnum:]]', '', 'g'))`

// playerSearchSQL finds the players that each wanted text can stand for, the most
// valuable first. An active player counts before one who retired, and the name as
// the caller wrote it before one with another suffix.
const playerSearchSQL = `
	SELECT ` + playerColumns + `, found.n, found.listed, found.value
	FROM (
		SELECT wanted.n, p.id, r.player_id IS NOT NULL AS listed, %[1]s AS value,
		       rank() OVER (PARTITION BY wanted.n ORDER BY p.active DESC, wanted.text = wanted.written DESC) AS fit,
		       row_number() OVER (PARTITION BY wanted.n ORDER BY p.active DESC, wanted.text = wanted.written DESC,
		                          %[3]s) AS place
		FROM unnest($1::int[], $2::text[], $3::text[]) AS wanted (n, text, written)
		JOIN player p ON %[2]s
		LEFT JOIN player_ranking r ON r.player_id = p.id AND r.source = $4 AND r.market = $5
	) AS found
	JOIN player p ON p.id = found.id
	WHERE found.fit = 1 AND found.place <= $6
	ORDER BY found.n, found.place`

// byValueSQL orders players by the trade value in a column of player_ranking, the most
// valuable first. Next come those that the source lists without a value, ahead of the ones
// it does not list, such as linemen and most defenders.
func byValueSQL(column string) string {
	return column + " DESC NULLS LAST, r.player_id IS NULL, p.sleeper_player_id"
}

// playerMatch is a player that a reference can stand for.
type playerMatch struct {
	profile map[string]any
	listed  bool // by the value source of the search
	value   *int // of that source, nil without one
}

// playerSearch is what playerSearchSQL looks for: texts that belong to the nth
// reference, which was written as given.
type playerSearch struct {
	n             []int
	text, written []string
}

func (q *playerSearch) add(n int, written string, texts ...string) {
	for _, text := range texts {
		q.n = append(q.n, n)
		q.text = append(q.text, text)
		q.written = append(q.written, written)
	}
}

// isPlayerName tells a name from a Sleeper id, such as "4034" or "BUF".
func isPlayerName(ref string) bool {
	return strings.ContainsFunc(ref, func(r rune) bool { return unicode.IsLower(r) || unicode.IsSpace(r) })
}

// matchPlayers returns the players that each reference can stand for, the most
// valuable first: one if it is clear, several if it is not, none if nobody fits. A
// reference is a Sleeper id or a name. A part of a name, such as "Chase", counts
// only if nobody is called just that.
func (s *Service) matchPlayers(ctx context.Context, values valueSource, refs []string) ([][]playerMatch, error) {
	found := make([][]playerMatch, len(refs))
	var ids, names, parts playerSearch
	for n, ref := range refs {
		if isPlayerName(ref) {
			names.add(n, searchName(ref), nameSpellings(ref)...)
		} else {
			ids.add(n, "", ref)
		}
	}
	if err := s.addMatches(ctx, values, matchID, &ids, found); err != nil {
		return nil, err
	}
	if err := s.addMatches(ctx, values, matchFullName, &names, found); err != nil {
		return nil, err
	}
	for n, ref := range refs {
		if len(found[n]) == 0 && isPlayerName(ref) && searchName(ref) != "" {
			parts.add(n, "", partPattern(ref))
		}
	}
	if err := s.addMatches(ctx, values, matchPart, &parts, found); err != nil {
		return nil, err
	}
	return found, nil
}

// addMatches adds the players of one search to those found for each reference.
func (s *Service) addMatches(
	ctx context.Context, values valueSource, match string, search *playerSearch, found [][]playerMatch,
) error {
	if len(search.n) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(playerSearchSQL, values.column(), match, byValueSQL(values.column())),
		search.n, search.text, search.written, values.name, values.market, maxCandidates)
	if err != nil {
		return fmt.Errorf("query players: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p playerRow
		var n int
		var player playerMatch
		if err := p.scan(rows, &n, &player.listed, &player.value); err != nil {
			return err
		}
		player.profile = p.profile()
		found[n] = append(found[n], player)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read players: %w", err)
	}
	return nil
}

// nameSuffixes are the generational suffixes as searchName writes them.
var nameSuffixes = []string{"jr", "sr", "ii", "iii", "iv", "v"}

// cutNameSuffix returns the parts of a name without a suffix such as "Jr.".
func cutNameSuffix(parts []string) []string {
	if last := len(parts) - 1; last > 1 && slices.Contains(nameSuffixes, searchName(parts[last])) {
		return parts[:last]
	}
	return parts
}

// nameSpellings returns a full name as search_full_name can have it. Sleeper gives
// some players their suffix and leaves out that of others.
func nameSpellings(name string) []string {
	spellings := make([]string, 1+len(nameSuffixes))
	spellings[0] = searchName(strings.Join(cutNameSuffix(strings.Fields(name)), ""))
	for i, suffix := range nameSuffixes {
		spellings[1+i] = spellings[0] + suffix
	}
	return spellings
}

// partPattern returns a Postgres regular expression that finds whole words of a
// name, however they are punctuated: "jamarr" is in "Ja'Marr Chase", but "hall" not
// in "Josh Allen".
func partPattern(name string) string {
	letters := []rune(searchName(name))
	patterns := make([]string, len(letters))
	for i, letter := range letters {
		patterns[i] = letterPattern(letter)
	}
	return `\m` + strings.Join(patterns, `\W*`) + `\M`
}

// unclearPlayer is the answer to a reference that no player fits, or several do.
func unclearPlayer(ref string, matches []playerMatch) map[string]any {
	answer := map[string]any{colName: ref, statusFound: false}
	if len(matches) > 0 {
		candidates := make([]map[string]any, len(matches))
		for i, match := range matches {
			candidates[i] = match.profile
		}
		answer["candidates"] = candidates
	}
	return answer
}

// PlayerID returns the Sleeper id of a player given by id or by name. A name that
// fits several players has none: the second result is then the answer to the caller,
// which lists them.
func (s *Service) PlayerID(ctx context.Context, ref string) (string, map[string]any, error) {
	ref = strings.TrimSpace(ref)
	if !isPlayerName(ref) {
		return ref, nil, nil // also one that the player table does not have yet
	}
	player, err := s.GetPlayer(ctx, ref)
	if err != nil {
		return "", nil, err
	}
	if player[statusFound] == false {
		return "", player, nil
	}
	return strField(player, colPlayerID), nil, nil
}
