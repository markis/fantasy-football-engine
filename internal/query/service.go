package query

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
	"ff-engine/internal/util"
)

const (
	colPlayerID       = "player_id"
	colFullName       = "full_name"
	colName           = "name"
	colTradeValue     = "trade_value"
	colPosition       = "position"
	colTeam           = "team"
	colLeagueID       = "league_id"
	colUserID         = "user_id"
	colRosterID       = "roster_id"
	colTeamName       = "team_name"
	colInjuryStatus   = "injury_status"
	colPoints         = "points"
	colLeagues        = "leagues"
	colPlayer         = "player"
	colTitle          = "title"
	colURL            = "url"
	colSimilarity     = "similarity"
	colSource         = "source"
	colStatus         = "status"
	colType           = "type"
	colRelevantFilter = " AND ni.is_relevant = true"
	srcFantasyCalc    = "FantasyCalc"
	srcFantasyPros    = "FantasyPros ECR"
	srcDynastyDaddy   = "Dynasty Daddy"
	statusFound       = "found"

	// dynastyDaddyMarket is the value market Dynasty Daddy publishes, and the
	// one a league without a configured FantasyCalc market is priced with.
	dynastyDaddyMarket = 14

	// Ranking column qualifiers used in SQL fragments.
	rankColTradeValue = "r.trade_value"
	rankColOverall    = "r.overall_rank"
	rankColPosRank    = "r.position_rank"

	// SearchNews KNN overfetch parameters: pull enough nearest chunks from the
	// HNSW index to absorb multi-chunk articles and post-filters (days,
	// relevantOnly, quality_score) before deduplicating to top-limit articles.
	// When that is not enough, SearchNews falls back to an exact search.
	searchNewsDefaultLimit     = 10
	searchNewsOverfetchFactor  = 6
	searchNewsMinOverfetchRows = 100

	// SearchFacts scores by similarity blended with recency, so a "latest X"
	// query returns what is recent rather than only what is nearest. The blend
	// is a single expression, which means the query cannot use the HNSW index;
	// the fact table is small enough for an exact scan (a few thousand rows).
	factRecencyWeight  = 0.15
	factRecencyTauDays = 45.0

	searchFactsSQL = `
		WITH scored AS (
			SELECT f.id, f.fact_text, f.confidence, f.occurred_at,
			       1 - (f.embedding <=> $1::vector) AS similarity,
			       GREATEST(EXTRACT(EPOCH FROM (now() - f.occurred_at))::float8 / 86400.0, 0) AS age_days
			FROM fact f
			WHERE f.embedding IS NOT NULL
			  AND ($2::int IS NULL OR f.occurred_at >= now() - make_interval(days => $2))
		)
		SELECT id, fact_text, confidence, occurred_at, similarity, age_days
		FROM scored
		WHERE similarity >= $5
		ORDER BY similarity + $3 * exp(-age_days / $4) DESC
		LIMIT $6`
)

var (
	errRosterNotFound = errors.New("roster not found")
	errUnknownFormat  = errors.New("cannot tell whether the league is superflex")
	errEmptyEmbedding = errors.New("embed query: the embedding server returned an all-zero vector")
)

// Service provides query implementations backing the MCP tools.
type Service struct {
	pool          *db.Pool
	embed         *embed.Client
	sleeper       *sleeper.Client
	gql           *sleeper.GraphQLClient
	leagueFormats map[string]models.LeagueFormat
}

// New creates a new query service.
func New(pool *db.Pool, embedClient *embed.Client, sleeperClient *sleeper.Client) *Service {
	return &Service{pool: pool, embed: embedClient, sleeper: sleeperClient}
}

// SetLeagueFormats replaces the leagues whose market selects the trade values, see
// leagueValues. NumQbs and Market also tell whether a league is superflex.
func (s *Service) SetLeagueFormats(formats map[string]models.LeagueFormat) {
	s.leagueFormats = formats
}

// maxRowLimit caps how many rows a caller can ask for, so that one tool call
// can't load a whole table into memory.
const maxRowLimit = 500

// rowLimit returns limit up to maxRowLimit, or def if limit is not positive.
func rowLimit(limit, def int) int {
	return min(orDefaultPositive(limit, def), maxRowLimit)
}

// buildSearchNewsQuery constructs a two-stage query for SearchNews. The inner
// CTE measures chunk distances, and the outer query joins news_item/source,
// applies filters, deduplicates by news_item_id (keeping the closest chunk per
// article), and returns the top limit results.
//
// Normally the CTE pulls only the top overfetch chunks, straight from
// news_chunk_embedding_idx (HNSW) via ORDER BY nc.embedding <=> $1::vector ASC
// LIMIT $2. The filters then see just those chunks, so the query can return
// fewer than limit articles although more match. With exact set the CTE covers
// every chunk: slower, but complete.
func buildSearchNewsQuery(v pgvector.Vector, limit int, since time.Time, relevantOnly, exact bool) (string, []any) {
	limit = rowLimit(limit, searchNewsDefaultLimit)

	params := []any{v}
	var sb strings.Builder
	sb.WriteString(`WITH nearest_chunks AS (
		SELECT nc.news_item_id, nc.embedding <=> $1::vector AS distance
		FROM news_chunk nc
		WHERE nc.embedding IS NOT NULL`)
	if !exact {
		params = append(params, max(limit*searchNewsOverfetchFactor, searchNewsMinOverfetchRows))
		sb.WriteString(`
		ORDER BY nc.embedding <=> $1::vector ASC
		LIMIT $2`)
	}
	sb.WriteString(`
	)
	SELECT * FROM (
		SELECT DISTINCT ON (ni.id)
		       ni.id, ni.title, ni.url, COALESCE(ni.published_at, ni.fetched_at) AS published_at, s.name AS source_name,
		       1 - nc.distance AS similarity,
		       ni.news_story
		FROM nearest_chunks nc
		JOIN news_item ni ON ni.id = nc.news_item_id
		JOIN source s ON s.id = ni.source_id
		WHERE COALESCE(ni.is_news, true) AND COALESCE(ni.quality_score, 0) >= 0`)

	params = append(params, since)
	fmt.Fprintf(&sb, " AND COALESCE(ni.published_at, ni.fetched_at) >= $%d", len(params))
	if relevantOnly {
		sb.WriteString(colRelevantFilter)
	}
	// The distance to an all-zero embedding is NaN, which sorts last here and
	// first below, and which JSON cannot hold.
	sb.WriteString(` ORDER BY ni.id, nc.distance ASC
	) AS ranked
	WHERE similarity <> 'NaN'
	ORDER BY similarity DESC`)
	params = append(params, limit)
	fmt.Fprintf(&sb, " LIMIT $%d", len(params))

	return sb.String(), params
}

// SearchNews performs semantic search over news_chunk embeddings, grouping
// results by parent news_item so an article appears once even if multiple
// chunks match. The highest-similarity chunk is used as the article's score.
// Without a positive days it searches the default period, see newsSince.
func (s *Service) SearchNews(ctx context.Context, query string, limit, days int, relevantOnly bool) ([]map[string]any, error) {
	limit = rowLimit(limit, searchNewsDefaultLimit)
	// Embed the query
	v, err := s.embedQuery(ctx, query)
	if err != nil {
		return nil, err
	}

	since := s.newsSince(ctx, time.Now(), days)
	return searchIndexThenExact(limit, func(exact bool) ([]map[string]any, error) {
		sql, params := buildSearchNewsQuery(v, limit, since, relevantOnly, exact)
		return s.queryNews(ctx, sql, params)
	})
}

// searchIndexThenExact runs search over the vector index first and repeats it
// as an exact search when that finds fewer than limit results. A full result
// needs no repeat: apart from the index being approximate, whatever its scan
// left out is farther away than what it returned.
func searchIndexThenExact(limit int, search func(exact bool) ([]map[string]any, error)) ([]map[string]any, error) {
	result, err := search(false)
	if err != nil || len(result) >= limit {
		return result, err
	}
	return search(true)
}

// queryNews runs a query built by buildSearchNewsQuery and maps its rows to
// search results.
func (s *Service) queryNews(ctx context.Context, sql string, params []any) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, sql, params...)
	if err != nil {
		return nil, fmt.Errorf("query similar news items: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var title, url, sourceName, newsStory *string
		var publishedAt *time.Time
		var similarity float64
		if err := rows.Scan(&id, &title, &url, &publishedAt, &sourceName, &similarity, &newsStory); err != nil {
			continue
		}
		item := map[string]any{
			"id":          id.String(),
			colTitle:      util.StrOrEmpty(title),
			colURL:        util.StrOrEmpty(url),
			colSimilarity: similarity,
			colSource:     util.StrOrEmpty(sourceName),
		}
		if publishedAt != nil {
			item["published_at"] = publishedAt.UTC().Format(time.RFC3339)
		}
		if newsStory != nil && *newsStory != "" {
			item["story"] = *newsStory
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read similar news items: %w", err)
	}
	return result, nil
}

// SQL conditions for articles in news_item ni.
const (
	newsArticle     = `ni.is_news = true`
	relevantArticle = newsArticle + ` AND ni.is_relevant = true`
	// studyArticle is an article for the digest: not for bettors, and the model
	// found something in it. An article that still waits for its summary counts.
	studyArticle = relevantArticle + ` AND ni.title !~* '\m(odds|bets?|betting|parlays?|promo codes?)\M'
		AND ni.news_story_model IS DISTINCT FROM 'skipped:nothing'`
)

// GetStories returns the most important stories of the last hours. A story
// counts for more the more articles and sources it had in that time, and the
// newer its last article is, whose headline is its title.
func (s *Service) GetStories(ctx context.Context, hours, limit int) ([]map[string]any, error) {
	return s.stories(ctx, hours, limit, relevantArticle)
}

// stories is GetStories for the articles that meet an SQL condition.
func (s *Service) stories(ctx context.Context, hours, limit int, articles string) ([]map[string]any, error) {
	limit = rowLimit(limit, 5)
	if hours <= 0 {
		hours = 24
	}
	rows, err := s.pool.Query(ctx, `
		WITH article AS (
			SELECT ni.cluster_id, ni.title, ni.source_id, ni.published_at,
			       ni.published_at >= now() - make_interval(hours => $1) AS recent
			FROM news_item ni
			WHERE ni.cluster_id IS NOT NULL AND `+articles+`
		), story AS (
			SELECT cluster_id,
			       (array_agg(title ORDER BY published_at DESC))[1] AS title,
			       min(published_at) AS first_seen_at, max(published_at) AS last_seen_at,
			       count(*) FILTER (WHERE recent) AS items,
			       count(DISTINCT source_id) FILTER (WHERE recent) AS sources
			FROM article
			GROUP BY cluster_id
			HAVING bool_or(recent)
		)
		SELECT cluster_id, title,
		       round(0.4 * least(1, 0.3 + 0.2 * log(2, items))
		             + 0.3 * greatest(0, 1 - extract(epoch FROM now() - last_seen_at) / (7 * 86400))
		             + 0.3 * least(1, 0.3 + 0.25 * log(2, sources)), 4)::float8 AS importance,
		       first_seen_at, last_seen_at, items
		FROM story
		ORDER BY importance DESC, last_seen_at DESC
		LIMIT $2
	`, hours, limit)
	if err != nil {
		return nil, fmt.Errorf("query stories: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var repTitle *string
		var importance *float64
		var firstSeen, lastSeen time.Time
		var itemCount int
		if err := rows.Scan(&id, &repTitle, &importance, &firstSeen, &lastSeen, &itemCount); err != nil {
			continue
		}
		item := map[string]any{
			"id":            id.String(),
			"title":         util.StrOrEmpty(repTitle),
			"item_count":    itemCount,
			"first_seen_at": firstSeen.UTC().Format(time.RFC3339),
			"last_seen_at":  lastSeen.UTC().Format(time.RFC3339),
		}
		if importance != nil {
			item["importance_score"] = *importance
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read stories: %w", err)
	}
	return result, nil
}

// SearchFacts performs semantic search over extracted facts, blending similarity
// with recency so that a "latest X" query prefers recent facts. days limits the
// search to facts from the last N days; minSimilarity drops facts below a
// similarity floor. Both may be nil.
func (s *Service) SearchFacts(
	ctx context.Context,
	query string,
	limit int,
	days *int,
	minSimilarity *float64,
) ([]map[string]any, error) {
	limit = rowLimit(limit, 10)
	v, err := s.embedQuery(ctx, query)
	if err != nil {
		return nil, err
	}

	var dayArg any
	if days != nil {
		dayArg = max(*days, 0)
	}
	floor := 0.0
	if minSimilarity != nil {
		floor = min(max(*minSimilarity, 0), 1)
	}
	return s.queryFacts(ctx, v, dayArg, floor, limit)
}

// queryFacts runs searchFactsSQL and maps its rows to search results.
func (s *Service) queryFacts(ctx context.Context, v pgvector.Vector, days any, floor float64, limit int) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, searchFactsSQL, v, days, factRecencyWeight, factRecencyTauDays, floor, limit)
	if err != nil {
		return nil, fmt.Errorf("query similar facts: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var factText string
		var confidence *string
		var occurredAt time.Time
		var similarity, ageDays float64
		if err := rows.Scan(&id, &factText, &confidence, &occurredAt, &similarity, &ageDays); err != nil {
			continue
		}
		if math.IsNaN(similarity) {
			continue // all-zero embedding, see SearchNews
		}
		item := map[string]any{
			"id":          id.String(),
			"fact_text":   factText,
			"similarity":  similarity,
			"occurred_at": occurredAt.UTC().Format(time.RFC3339),
			"age_days":    math.Round(ageDays*10) / 10,
		}
		if confidence != nil {
			item["confidence"] = *confidence
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read similar facts: %w", err)
	}
	return result, nil
}

// embedQuery embeds a search text. Some embedding servers answer a failure with
// an all-zero vector, which has no defined distance to any other.
func (s *Service) embedQuery(ctx context.Context, query string) (pgvector.Vector, error) {
	vec, err := s.embed.Embed(ctx, query)
	if err != nil {
		return pgvector.Vector{}, fmt.Errorf("embed query: %w", err)
	}
	if !slices.ContainsFunc(vec, func(v float32) bool { return v != 0 }) {
		return pgvector.Vector{}, errEmptyEmbedding
	}
	return pgvector.NewVector(vec), nil
}

// GetRecentNews returns the latest N news items.
func (s *Service) GetRecentNews(ctx context.Context, limit int, relevantOnly bool) ([]map[string]any, error) {
	articles := newsArticle
	if relevantOnly {
		articles = relevantArticle
	}
	return s.recentNews(ctx, rowLimit(limit, 10), articles)
}

// recentNews returns the newest articles that meet an SQL condition, whose
// arguments begin with $2.
func (s *Service) recentNews(ctx context.Context, limit int, articles string, args ...any) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT ni.id, ni.title, ni.url, COALESCE(ni.published_at, ni.fetched_at) AS published_at, ni.news_story,
		       s.name AS source_name, COALESCE(ni.is_relevant, false)
		FROM news_item ni JOIN source s ON s.id = ni.source_id
		WHERE COALESCE(ni.quality_score, 0) >= 0 AND `+articles+`
		ORDER BY COALESCE(ni.published_at, ni.fetched_at) DESC NULLS LAST LIMIT $1
	`, append([]any{limit}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("query recent news: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var title, url, newsStory, sourceName *string
		var publishedAt *time.Time
		var isRelevant bool
		if err := rows.Scan(&id, &title, &url, &publishedAt, &newsStory, &sourceName, &isRelevant); err != nil {
			continue
		}
		item := map[string]any{
			"id":          id.String(),
			"title":       util.StrOrEmpty(title),
			"url":         util.StrOrEmpty(url),
			"source":      util.StrOrEmpty(sourceName),
			"is_relevant": isRelevant,
		}
		if publishedAt != nil {
			item["published_at"] = publishedAt.UTC().Format(time.RFC3339)
		}
		if newsStory != nil && *newsStory != "" {
			item["story"] = *newsStory
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read recent news: %w", err)
	}
	return result, nil
}

// searchName reduces a name to the form of Sleeper's search_full_name, letters
// and digits in lower case and without accents: "A.J. Brown" and "AJ Brown" both
// become "ajbrown".
func searchName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return plainLetter(unicode.ToLower(r))
		}
		return -1
	}, name)
}

// buildSearchPlayersQuery constructs the SQL and bound parameters for SearchPlayers.
func buildSearchPlayersQuery(query string, position *string, limit int) (string, []any) {
	limit = rowLimit(limit, 25)
	name := strings.ToLower(strings.TrimSpace(query))
	sql := `SELECT ` + playerColumns + `
		FROM player p
		LEFT JOIN player_ranking r ON r.player_id = p.id AND r.source = 'Dynasty Daddy' AND r.market = 14
		WHERE (lower(p.full_name) LIKE $1 OR lower(p.search_full_name) LIKE $2 OR lower(p.last_name) LIKE $1)`
	params := []any{"%" + name + "%", "%" + cmp.Or(searchName(name), name) + "%"}
	if position != nil && *position != "" {
		params = append(params, *position)
		sql += fmt.Sprintf(" AND p.position = $%d", len(params))
	}
	// The table also holds retired players: without an order they push out active
	// ones when a common name has more matches than the limit.
	params = append(params, limit)
	sql += fmt.Sprintf(" ORDER BY p.active DESC, r.trade_value DESC NULLS LAST, p.sleeper_player_id LIMIT $%d", len(params))
	return sql, params
}

// SearchPlayers searches the player table by name.
func (s *Service) SearchPlayers(ctx context.Context, query string, position *string, limit int) ([]map[string]any, error) {
	sql, params := buildSearchPlayersQuery(query, position, limit)
	rows, err := s.pool.Query(ctx, sql, params...)
	if err != nil {
		return nil, fmt.Errorf("query players: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var p playerRow
		if err := p.scan(rows); err != nil {
			return nil, err
		}
		result = append(result, p.profile())
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read players: %w", err)
	}
	return result, nil
}

// GetPlayer returns the profile of a player, given by Sleeper id or by name. For a
// name that fits several players it returns their profiles as candidates.
func (s *Service) GetPlayer(ctx context.Context, ref string) (map[string]any, error) {
	ref = strings.TrimSpace(ref)
	found, err := s.matchPlayers(ctx, defaultValues, []string{ref})
	if err != nil {
		return nil, err
	}
	switch matches := found[0]; len(matches) {
	case 0:
		return nil, fmt.Errorf("%w: %q", errPlayerNotFound, ref)
	case 1:
		return matches[0].profile, nil
	default:
		return unclearPlayer(ref, matches), nil
	}
}

// maxPlayerIDs bounds one GetPlayers request. A league is far smaller than
// this, so the cap only guards against a client that pastes in every id it
// knows.
const maxPlayerIDs = 100

// errTooManyPlayerIDs reports a GetPlayers request over maxPlayerIDs.
var errTooManyPlayerIDs = errors.New("too many players")

// GetPlayers returns the profile of each player, given by Sleeper id or by name, in
// the order asked. One that is unknown reports found=false, and so does a name that
// fits several players, with their profiles as candidates.
func (s *Service) GetPlayers(ctx context.Context, refs []string) ([]map[string]any, error) {
	if len(refs) == 0 {
		return []map[string]any{}, nil
	}
	if len(refs) > maxPlayerIDs {
		return nil, fmt.Errorf("%w: %d requested, at most %d", errTooManyPlayerIDs, len(refs), maxPlayerIDs)
	}
	trimmed := make([]string, len(refs))
	for i, ref := range refs {
		trimmed[i] = strings.TrimSpace(ref)
	}
	found, err := s.matchPlayers(ctx, defaultValues, trimmed)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, len(refs))
	for i, ref := range trimmed {
		switch matches := found[i]; {
		case len(matches) == 1:
			result[i] = matches[0].profile
		case isPlayerName(ref):
			result[i] = unclearPlayer(ref, matches)
		default:
			result[i] = map[string]any{colPlayerID: ref, statusFound: false}
		}
	}
	return result, nil
}

// playerProfiles returns the profile of each player that the player table knows,
// by Sleeper id.
func (s *Service) playerProfiles(ctx context.Context, playerIDs []string) (map[string]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+playerColumns+` FROM player p WHERE p.sleeper_player_id = ANY($1)`, playerIDs)
	if err != nil {
		return nil, fmt.Errorf("query players: %w", err)
	}
	defer rows.Close()

	found := make(map[string]map[string]any, len(playerIDs))
	for rows.Next() {
		var p playerRow
		if err := p.scan(rows); err != nil {
			return nil, err
		}
		found[p.id] = p.profile()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read players: %w", err)
	}
	return found, nil
}

const (
	// playerNameSQL is a player's full name. Sleeper gives a team defense a first and
	// last name ("Buffalo", "Bills") but no full name.
	playerNameSQL = "COALESCE(NULLIF(p.full_name, ''), concat_ws(' ', p.first_name, p.last_name))"

	// playerColumns are the columns of a playerRow.
	playerColumns = `p.sleeper_player_id, ` + playerNameSQL + ` AS full_name, p.position,
		COALESCE(NULLIF(p.team_abbr, ''), p.team, '') AS team, p.status, p.active, p.age, p.years_exp,
		p.depth_chart_position, p.injury_status, p.injury_body_part, p.injury_notes`
)

// playerRow is what the player table says about a player.
type playerRow struct {
	id                                        string
	fullName, position, team, status          *string
	depthChart                                *string
	injuryStatus, injuryBodyPart, injuryNotes *string
	active                                    bool
	age, yearsExp                             *int
}

// scan reads a row of playerColumns, and the columns that follow them into more.
func (p *playerRow) scan(row pgx.Row, more ...any) error {
	columns := slices.Concat([]any{
		&p.id, &p.fullName, &p.position, &p.team, &p.status, &p.active, &p.age, &p.yearsExp,
		&p.depthChart, &p.injuryStatus, &p.injuryBodyPart, &p.injuryNotes,
	}, more)
	if err := row.Scan(columns...); err != nil {
		return fmt.Errorf("scan player: %w", err)
	}
	return nil
}

// profile returns the player as the tools show one. What Sleeper does not say is
// left out, except for an injury: a model that misses the field goes on looking for
// one in other tools.
func (p *playerRow) profile() map[string]any {
	item := map[string]any{
		colPlayerID:     p.id,
		colFullName:     util.StrOrEmpty(p.fullName),
		colPosition:     util.StrOrEmpty(p.position),
		colTeam:         util.StrOrEmpty(p.team),
		"active":        p.active,
		colInjuryStatus: nil,
	}
	if p.age != nil {
		item["age"] = *p.age
	}
	if p.yearsExp != nil {
		item["years_exp"] = *p.yearsExp
	}
	for field, value := range map[string]*string{
		colStatus:              p.status,
		"depth_chart_position": p.depthChart,
		colInjuryStatus:        p.injuryStatus,
		"injury_body_part":     p.injuryBodyPart,
		"injury_notes":         p.injuryNotes,
	} {
		if value != nil && *value != "" {
			item[field] = *value
		}
	}
	return item
}

// buildRankingsCountQuery constructs the count for GetRankings, with the same
// filters as buildRankingsQuery so the total matches the pages.
func buildRankingsCountQuery(position *string, source string, market int) (string, []any) {
	sql := `
		SELECT count(*)
		FROM player p JOIN player_ranking r ON r.player_id = p.id
		WHERE r.source = $1 AND r.market = $2`
	params := []any{source, market}
	if position != nil && *position != "" {
		params = append(params, *position)
		sql += fmt.Sprintf(" AND p.position = $%d", len(params))
	}
	return sql, params
}

// buildRankingsQuery constructs the SQL and bound parameters for GetRankings.
func buildRankingsQuery(position *string, limit, offset int, source string, market int, superflex bool) (string, []any) {
	limit = rowLimit(limit, 15)
	if source == "" {
		source = srcFantasyCalc
	}

	valueCol, overallCol, posRankCol := rankingColumns(source, superflex)
	orderBy := rankingsOrderBy(source, position, valueCol, overallCol, posRankCol)

	sql := fmt.Sprintf(`
		SELECT p.sleeper_player_id, p.full_name, p.position, r.team,
		       %s, %s, %s
		FROM player p JOIN player_ranking r ON r.player_id = p.id
		WHERE r.source = $1 AND r.market = $2
	`, valueCol, overallCol, posRankCol)
	params := []any{source, market}
	if position != nil && *position != "" {
		params = append(params, *position)
		sql += fmt.Sprintf(" AND p.position = $%d", len(params))
	}
	params = append(params, limit)
	sql += fmt.Sprintf(" ORDER BY %s, p.sleeper_player_id LIMIT $%d", orderBy, len(params))
	params = append(params, pageOffset(offset))
	sql += fmt.Sprintf(" OFFSET $%d", len(params))
	return sql, params
}

// rankingsSortLabel says how GetRankings orders its rows.
func rankingsSortLabel(source string, position *string) string {
	if source == srcFantasyPros {
		if position != nil && *position != "" {
			return "position_rank asc"
		}
		return "overall_rank asc"
	}
	return "trade_value desc"
}

func rankingsOrderBy(source string, position *string, valueCol, overallCol, posRankCol string) string {
	if source == srcFantasyPros {
		if position != nil && *position != "" {
			return posRankCol + " ASC NULLS LAST"
		}
		return overallCol + " ASC NULLS LAST"
	}
	return valueCol + " DESC NULLS LAST"
}

// GetRankings returns one page of dynasty trade values. The envelope reports the
// total for the filters, so a caller can tell a full list from a first page.
func (s *Service) GetRankings(
	ctx context.Context,
	position *string,
	limit, offset int,
	source string,
	market int,
	superflex bool,
) (map[string]any, error) {
	limit = rowLimit(limit, 15)
	offset = pageOffset(offset)
	if source == "" {
		source = srcFantasyCalc
	}

	countSQL, countParams := buildRankingsCountQuery(position, source, market)
	var total int
	if err := s.pool.QueryRow(ctx, countSQL, countParams...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count rankings: %w", err)
	}

	sql, params := buildRankingsQuery(position, limit, offset, source, market, superflex)
	rows, err := s.pool.Query(ctx, sql, params...)
	if err != nil {
		return nil, fmt.Errorf("query rankings: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var sleeperID string
		var fullName, pos, team *string
		var tradeValue, overallRank, posRank *int
		if err := rows.Scan(&sleeperID, &fullName, &pos, &team, &tradeValue, &overallRank, &posRank); err != nil {
			continue
		}
		item := map[string]any{
			colPlayerID: sleeperID,
			colFullName: util.StrOrEmpty(fullName),
			colPosition: util.StrOrEmpty(pos),
			colTeam:     util.StrOrEmpty(team),
		}
		if tradeValue != nil {
			item[colTradeValue] = *tradeValue
		}
		if overallRank != nil {
			item["overall_rank"] = *overallRank
		}
		if posRank != nil {
			item["position_rank"] = *posRank
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read rankings: %w", err)
	}
	return page(result, total, offset, limit, rankingsSortLabel(source, position)), nil
}

// GetNFLState returns the current NFL state.
func (s *Service) GetNFLState(ctx context.Context) (*models.NFLState, error) {
	return s.sleeper.GetNFLState(ctx)
}

// studyNewsLimit bounds the articles of a digest. A normal day has about 40, a
// busy Sunday can have 90.
const studyNewsLimit = 100

// GetStudyMaterial returns a digest for agent self-study.
func (s *Service) GetStudyMaterial(ctx context.Context, hours int) (map[string]any, error) {
	if hours <= 0 {
		hours = 24
	}
	stories, err := s.stories(ctx, hours, 10, studyArticle)
	if err != nil {
		return nil, err
	}
	// One more than the digest shows tells whether it is complete.
	recentNews, err := s.recentNews(ctx, studyNewsLimit+1,
		studyArticle+" AND COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(hours => $2)", hours)
	if err != nil {
		return nil, err
	}

	var md strings.Builder
	md.WriteString("# Self-Study Material\n\n")
	fmt.Fprintf(&md, "_Generated for the last %d hours._\n\n", hours)

	md.WriteString("## Top Stories\n\n")
	for _, story := range stories {
		fmt.Fprintf(&md, "### %s\n", story["title"])
		fmt.Fprintf(&md, "- Items: %v | Importance: %v\n\n",
			story["item_count"], story["importance_score"])
	}

	md.WriteString("## Recent News\n\n")
	if len(recentNews) > studyNewsLimit {
		recentNews = recentNews[:studyNewsLimit]
		fmt.Fprintf(&md, "_Only the newest %d articles, back to %v._\n\n", studyNewsLimit, recentNews[studyNewsLimit-1]["published_at"])
	}
	for _, news := range recentNews {
		fmt.Fprintf(&md, "- **%s** (%s)\n", news["title"], news["source"])
		if story, ok := news["story"].(string); ok && story != "" {
			fmt.Fprintf(&md, "  > %s\n", story)
			delete(news, "story") // once is enough
		}
	}

	return map[string]any{
		"digest":      md.String(),
		"stories":     stories,
		"recent_news": recentNews,
	}, nil
}

// trendingFetchLimit is how many trending players one Sleeper request asks for,
// so that the envelope can report a total and pages can be served locally.
const trendingFetchLimit = 200

// GetTrendingPlayers returns one page of trending players from Sleeper. The
// envelope reports how many the window holds, so a caller never has to guess a
// limit.
func (s *Service) GetTrendingPlayers(ctx context.Context, trendType string, limit, offset int) (map[string]any, error) {
	limit = min(rowLimit(limit, 25), trendingFetchLimit)
	offset = min(pageOffset(offset), trendingFetchLimit)
	if trendType == "" {
		trendType = "add"
	}
	all, err := s.sleeper.GetTrendingPlayers(ctx, trendType, 24, trendingFetchLimit)
	if err != nil {
		return nil, err
	}
	total := len(all)
	start := min(offset, total)
	end := min(start+limit, total)
	players, err := s.namedTrending(ctx, all[start:end])
	if err != nil {
		return nil, err
	}
	return page(players, total, offset, limit, "trending count desc"), nil
}

// namedTrending adds the name, position and team to trending players. Sleeper sends
// only their ids.
func (s *Service) namedTrending(ctx context.Context, trending []sleeper.TrendingPlayer) ([]map[string]any, error) {
	players := make([]map[string]any, len(trending))
	ids := make([]string, len(trending))
	for i, p := range trending {
		ids[i] = string(p.PlayerID)
		players[i] = map[string]any{colPlayerID: ids[i], "count": p.Count}
	}
	if len(ids) == 0 {
		return players, nil
	}
	profiles, err := s.playerProfiles(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if profile, ok := profiles[id]; ok {
			for _, field := range []string{colFullName, colPosition, colTeam} {
				players[i][field] = profile[field]
			}
		}
	}
	return players, nil
}

// collectOwnedPlayerIDs returns the deduplicated set of Sleeper player IDs
// rostered across active, taxi, and reserve slots in the given rosters.
func collectOwnedPlayerIDs(rosters []sleeper.Roster) []string {
	seen := make(map[string]struct{})
	owned := make([]string, 0)
	add := func(ids []string) {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			owned = append(owned, id)
		}
	}
	for i := range rosters {
		r := &rosters[i]
		add(r.Players)
		add(r.Taxi)
		add(r.Reserve)
	}
	return owned
}

// buildFreeAgentsCountQuery counts the free agents that buildFreeAgentsQuery
// pages through, with the same filters.
func buildFreeAgentsCountQuery(values valueSource, ownedIDs []string, position *string) (string, []any) {
	sql := `
		SELECT count(*)
		FROM player p JOIN player_ranking r ON r.player_id = p.id
		WHERE r.source = $1 AND r.market = $2`
	params := []any{values.name, values.market}
	if position != nil && *position != "" {
		params = append(params, *position)
		sql += fmt.Sprintf(" AND p.position = $%d", len(params))
	}
	if len(ownedIDs) > 0 {
		params = append(params, ownedIDs)
		sql += fmt.Sprintf(" AND NOT (p.sleeper_player_id = ANY($%d))", len(params))
	}
	return sql, params
}

// buildFreeAgentsQuery constructs the SQL and bound parameters for GetFreeAgents,
// filtering owned players in SQL before applying LIMIT so deep dynasty leagues
// return unowned players instead of being truncated.
func buildFreeAgentsQuery(values valueSource, ownedIDs []string, position *string, limit, offset int) (string, []any) {
	limit = rowLimit(limit, 15)
	valueCol := values.column()

	sql := fmt.Sprintf(`
		SELECT p.sleeper_player_id, p.full_name, p.position,
		       COALESCE(NULLIF(p.team_abbr, ''), p.team, '') AS team, %s
		FROM player p JOIN player_ranking r ON r.player_id = p.id
		WHERE r.source = $1 AND r.market = $2
	`, valueCol)
	params := []any{values.name, values.market}
	if position != nil && *position != "" {
		params = append(params, *position)
		sql += fmt.Sprintf(" AND p.position = $%d", len(params))
	}
	if len(ownedIDs) > 0 {
		params = append(params, ownedIDs)
		sql += fmt.Sprintf(" AND NOT (p.sleeper_player_id = ANY($%d))", len(params))
	}
	params = append(params, limit)
	sql += fmt.Sprintf(" ORDER BY %s DESC NULLS LAST, p.sleeper_player_id LIMIT $%d", valueCol, len(params))
	params = append(params, pageOffset(offset))
	sql += fmt.Sprintf(" OFFSET $%d", len(params))
	return sql, params
}

// leagueSuperflex reports whether a league can start two quarterbacks, which
// about doubles their value. The caller's word counts first, then the configured
// format, then the lineup that Sleeper has for the league. Without a league it is
// false. If none of them tells, it is an error: a guess could turn a verdict
// around without a sign.
func (s *Service) leagueSuperflex(ctx context.Context, leagueID string, explicit *bool) (bool, error) {
	if explicit != nil {
		return *explicit, nil
	}
	if leagueID == "" {
		return false, nil
	}
	if lf, ok := s.leagueFormats[leagueID]; ok {
		if numQbs := configuredQbs(&lf); numQbs > 0 {
			return numQbs >= 2, nil
		}
	}
	league, err := s.sleeper.GetLeagueInfo(ctx, leagueID)
	if err != nil {
		return false, fmt.Errorf("look up the format of league %s (or pass superflex): %w", leagueID, err)
	}
	if len(league.RosterPositions) == 0 {
		return false, fmt.Errorf("%w: league %s, pass superflex", errUnknownFormat, leagueID)
	}
	return league.StartsTwoQuarterbacks(), nil
}

// configuredQbs returns how many quarterbacks the format says a team can start,
// or 0 if it does not say.
func configuredQbs(lf *models.LeagueFormat) int {
	if lf.NumQbs > 0 || lf.Market == nil {
		return lf.NumQbs
	}
	for i := range models.FormatCombos {
		if models.FormatCombos[i].Market == *lf.Market {
			return models.FormatCombos[i].NumQbs
		}
	}
	return 0
}

// GetFreeAgents returns one page of the top ranked free agents in a league. The
// envelope reports the total available, so a caller can enumerate them instead
// of guessing a limit, and where the values come from, see leagueValues.
func (s *Service) GetFreeAgents(
	ctx context.Context,
	leagueID string,
	position *string,
	limit, offset int,
	superflex *bool,
) (map[string]any, error) {
	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	values, err := s.leagueValues(ctx, leagueID, superflex)
	if err != nil {
		return nil, err
	}
	ownedIDs := collectOwnedPlayerIDs(rosters)
	limit = rowLimit(limit, 15)
	offset = pageOffset(offset)

	countSQL, countParams := buildFreeAgentsCountQuery(values, ownedIDs, position)
	var total int
	if countErr := s.pool.QueryRow(ctx, countSQL, countParams...).Scan(&total); countErr != nil {
		return nil, fmt.Errorf("count free agents: %w", countErr)
	}

	sql, params := buildFreeAgentsQuery(values, ownedIDs, position, limit, offset)
	rows, err := s.pool.Query(ctx, sql, params...)
	if err != nil {
		return nil, fmt.Errorf("query free agent values: %w", err)
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		var sleeperID string
		var fullName, pos, team *string
		var tradeValue *int
		if err := rows.Scan(&sleeperID, &fullName, &pos, &team, &tradeValue); err != nil {
			continue
		}
		item := map[string]any{
			colPlayerID: sleeperID,
			colFullName: util.StrOrEmpty(fullName),
			colPosition: util.StrOrEmpty(pos),
			colTeam:     util.StrOrEmpty(team),
		}
		if tradeValue != nil {
			item[colTradeValue] = *tradeValue
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read free agent values: %w", err)
	}
	found := page(result, total, offset, limit, strings.TrimPrefix(values.column(), "r.")+" desc")
	values.describe(found)
	return found, nil
}

// EvaluateRoster returns structured roster data, priced as leagueValues says, and
// the team's place in its league.
func (s *Service) EvaluateRoster(ctx context.Context, leagueID, userID string, superflex *bool) (map[string]any, error) {
	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		return nil, err
	}

	mine := sleeper.RosterOf(rosters, userID)
	if mine < 0 {
		return nil, fmt.Errorf("%w for user %s in league %s", errRosterNotFound, userID, leagueID)
	}

	teams, err := s.leagueEvaluation(ctx, leagueID, rosters, superflex)
	if err != nil {
		return nil, err
	}
	teams[mine][colUserID] = userID // the user asked for, who can be a co-manager
	return teams[mine], nil
}

// leagueEvaluation prices every roster of a league, in one query for all of them,
// and returns one item per roster in the order given. A team's place in the league
// takes all of its rosters, also for a caller that wants one.
func (s *Service) leagueEvaluation(
	ctx context.Context,
	leagueID string,
	rosters []sleeper.Roster,
	superflex *bool,
) ([]map[string]any, error) {
	all := make([]string, 0, len(rosters)*rosterPlayerSlots)
	for i := range rosters {
		all = append(all, rosters[i].Players...)
	}

	values, err := s.leagueValues(ctx, leagueID, superflex)
	if err != nil {
		return nil, err
	}
	found, err := s.fetchRosterValues(ctx, all, values)
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, len(rosters))
	teams := make([]models.TeamValue, len(rosters))
	for i := range rosters {
		items[i], teams[i] = pricedRoster(leagueID, &rosters[i], found)
		values.describe(items[i])
	}
	if s.leagueFormats[leagueID].Type != models.LeagueTypeRedraft {
		addStandings(items, teams)
	}
	return items, nil
}

// pricedRoster returns one roster's players with their trade values and what they
// add up to, by position and by age too.
func pricedRoster(leagueID string, roster *sleeper.Roster, found map[string]rosterRow) (map[string]any, models.TeamValue) {
	rosterItems := make([]map[string]any, 0, len(roster.Players))
	value := newRosterValue()
	for _, sid := range roster.Players {
		r, ok := found[sid]
		if !ok {
			rosterItems = append(rosterItems, map[string]any{colPlayerID: sid, statusFound: false})
			continue
		}
		val, item := rosterPlayerItem(sid, r)
		value.add(r, val)
		rosterItems = append(rosterItems, item)
	}
	return map[string]any{
		colLeagueID:         leagueID,
		colUserID:           util.StrOrEmpty(roster.OwnerID.Ptr()),
		"roster":            rosterItems,
		"total_value":       value.total,
		"player_count":      len(rosterItems),
		"value_by_position": value.byPosition,
		"age_bands":         value.ageBands(),
	}, value.team
}

// maxLeagueUsers bounds the users of one EvaluateLeague request: no fantasy
// league has more teams than this.
const maxLeagueUsers = 32

// Top-player list bounds for EvaluateLeague. A summary names only the players
// worth trading for; the full roster is one argument away.
const (
	DefaultTopPlayers = 5
	MaxTopPlayers     = 10
)

// errTooManyUserIDs reports an EvaluateLeague request over maxLeagueUsers.
var errTooManyUserIDs = errors.New("too many user ids")

// errLeagueFiltersConflict reports an EvaluateLeague request that names both a
// roster and managers: the two filters would have to be intersected.
var errLeagueFiltersConflict = errors.New("roster_id cannot be combined with user_ids")

// LeagueEvaluationOptions selects what EvaluateLeague prices and how much of
// each roster it returns.
type LeagueEvaluationOptions struct {
	UserIDs  []string
	RosterID int // 0: every roster
	// IncludePlayers returns each team's full roster instead of its top players.
	IncludePlayers bool
	// TopPlayers is the number of players in a summary; 0 means the default.
	TopPlayers int
	Superflex  *bool
}

// EvaluateLeague returns one entry per team in a league, or per the users named
// in UserIDs, or for one roster named by RosterID. With UserIDs the result
// follows that order, and a user without a roster reports found=false. Entries
// are summaries (the totals and the top players) unless IncludePlayers asks for the
// full roster. All are priced as leagueValues says, and compared with every team of
// the league.
//
// user_id is the user asked for, who can be a co-manager, or else the owner.
func (s *Service) EvaluateLeague(
	ctx context.Context,
	leagueID string,
	opts LeagueEvaluationOptions,
) ([]map[string]any, error) {
	if len(opts.UserIDs) > maxLeagueUsers {
		return nil, fmt.Errorf("%w: %d requested, at most %d", errTooManyUserIDs, len(opts.UserIDs), maxLeagueUsers)
	}
	if opts.RosterID > 0 && len(opts.UserIDs) > 0 {
		return nil, errLeagueFiltersConflict
	}
	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		return nil, err
	}

	teams, err := s.leagueEvaluation(ctx, leagueID, rosters, opts.Superflex)
	if err != nil {
		return nil, err
	}
	for i := range teams {
		teams[i][colRosterID] = rosters[i].RosterID
	}
	teams = selectTeams(teams, rosters, opts)

	topPlayers := opts.TopPlayers
	if topPlayers <= 0 {
		topPlayers = DefaultTopPlayers
	}
	topPlayers = min(topPlayers, MaxTopPlayers)
	for i := range teams {
		teams[i] = summarizeRoster(teams[i], opts.IncludePlayers, topPlayers)
	}
	return teams, nil
}

// selectTeams returns the teams that the options ask for. teams has one entry per
// roster, in the same order.
func selectTeams(teams []map[string]any, rosters []sleeper.Roster, opts LeagueEvaluationOptions) []map[string]any {
	if opts.RosterID > 0 {
		for i := range rosters {
			if int(rosters[i].RosterID) == opts.RosterID {
				return teams[i : i+1]
			}
		}
		return []map[string]any{}
	}
	if len(opts.UserIDs) == 0 {
		return teams
	}
	// Keep the requested order, so a caller that asked for three managers gets
	// three items in that order, missing roster and all.
	selected := make([]map[string]any, len(opts.UserIDs))
	for i, userID := range opts.UserIDs {
		selected[i] = map[string]any{statusFound: false}
		if team := sleeper.RosterOf(rosters, userID); team >= 0 {
			selected[i] = maps.Clone(teams[team]) // two of the users can share a team
		}
		selected[i][colUserID] = userID
	}
	return selected
}

// selectRoster returns the rosters with the given roster id, or all of them
// when rosterID is not positive. An unknown id yields an empty list.
func selectRoster(rosters []sleeper.Roster, rosterID int) []sleeper.Roster {
	if rosterID <= 0 {
		return rosters
	}
	for i := range rosters {
		if int(rosters[i].RosterID) == rosterID {
			return []sleeper.Roster{rosters[i]}
		}
	}
	return []sleeper.Roster{}
}

// summarizeRoster replaces a priced roster's player list with its top players
// by trade value and leaves out the value by position and age, unless the caller
// asked for every player.
func summarizeRoster(item map[string]any, includePlayers bool, topPlayers int) map[string]any {
	if includePlayers || item[statusFound] == false {
		return item
	}
	players, ok := item["roster"].([]map[string]any)
	if !ok {
		players = nil
	}
	delete(item, "roster")
	delete(item, "value_by_position")
	delete(item, "age_bands")
	item["top_players"] = topRosterPlayers(players, topPlayers)
	return item
}

// topRosterPlayers returns the n most valuable players, compact enough for a
// league-wide summary.
func topRosterPlayers(players []map[string]any, n int) []map[string]any {
	ranked := make([]map[string]any, 0, len(players))
	for _, p := range players {
		if p[statusFound] == false {
			continue
		}
		value := intField(p, colTradeValue)
		ranked = append(ranked, map[string]any{
			colPlayerID:   p[colPlayerID],
			colFullName:   p[colFullName],
			colPosition:   p[colPosition],
			colTradeValue: value,
		})
	}
	slices.SortStableFunc(ranked, func(a, b map[string]any) int {
		return cmp.Compare(intField(b, colTradeValue), intField(a, colTradeValue))
	})
	return ranked[:min(n, len(ranked))]
}

// rosterPlayerItem returns the trade value and the tool-facing fields of one
// roster player.
func rosterPlayerItem(sid string, r rosterRow) (int, map[string]any) {
	val := 0
	if r.tradeValue != nil {
		val = *r.tradeValue
	}
	item := map[string]any{
		colPlayerID:   sid,
		colFullName:   util.StrOrEmpty(r.fullName),
		colPosition:   util.StrOrEmpty(r.pos),
		colTeam:       util.StrOrEmpty(r.team),
		colTradeValue: val,
	}
	if r.age != nil {
		item["age"] = *r.age
	}
	return val, item
}

// rosterPlayerSlots is the capacity hint for the player IDs of a league: a
// Sleeper roster has at most this many slots.
const rosterPlayerSlots = 40

// GetLeagueRostersFor returns every roster of a league, or only the roster with
// rosterID when it is positive. An unknown roster id yields an empty list. The
// metadata lacks what only Sleeper's app uses.
func (s *Service) GetLeagueRostersFor(ctx context.Context, leagueID string, rosterID int) ([]sleeper.Roster, error) {
	rosters, err := s.sleeper.GetLeagueRosters(ctx, leagueID)
	if err != nil {
		return nil, err
	}
	rosters = selectRoster(rosters, rosterID)
	for i := range rosters {
		maps.DeleteFunc(rosters[i].Metadata, isAppSetting)
	}
	return rosters, nil
}

// isAppSetting tells the metadata that only Sleeper's app uses: the nicknames that
// a manager gave players, such as p_nick_4034, and the push notification settings.
// Together they can take more room than the roster itself.
func isAppSetting(key string, _ any) bool {
	return strings.HasPrefix(key, "p_nick_") || strings.Contains(key, "_pn_")
}

// DefaultRosterPage is how many teams with their players a page has. A dynasty team
// takes about 4 KB, and a result should stay under 10.
const DefaultRosterPage = 2

// GetLeagueRostersWithPlayers returns a page of a league's rosters as
// resolveRosters does. Without a limit it has DefaultRosterPage teams.
func (s *Service) GetLeagueRostersWithPlayers(
	ctx context.Context, leagueID string, limit, offset int, superflex *bool,
) (map[string]any, error) {
	rosters, err := s.GetLeagueRostersFor(ctx, leagueID, 0)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rosters, func(a, b sleeper.Roster) int { return cmp.Compare(a.RosterID, b.RosterID) })
	if limit <= 0 {
		limit = DefaultRosterPage
	}
	offset = pageOffset(offset)
	start := min(offset, len(rosters))
	items, err := s.resolveRosters(ctx, leagueID, rosters[start:min(start+limit, len(rosters))], superflex)
	if err != nil {
		return nil, err
	}
	return page(items, len(rosters), offset, limit, colRosterID), nil
}

// GetLeagueRosterWithPlayers returns one roster of a league as resolveRosters does,
// or an empty list for an unknown roster id.
func (s *Service) GetLeagueRosterWithPlayers(
	ctx context.Context, leagueID string, rosterID int, superflex *bool,
) ([]map[string]any, error) {
	rosters, err := s.GetLeagueRostersFor(ctx, leagueID, rosterID)
	if err != nil {
		return nil, err
	}
	return s.resolveRosters(ctx, leagueID, rosters, superflex)
}

// resolveRosters returns rosters with their players resolved to names, positions and
// trade values. The player IDs stay in players and starters, so a caller can still
// tell starters from bench, and player_details holds one entry per player in the
// same order, with found=false for an ID the player table does not know. A player
// without a ranking has no trade_value, so that nobody takes it for a worthless one.
// The values are the ones that leagueValues selects.
func (s *Service) resolveRosters(
	ctx context.Context, leagueID string, rosters []sleeper.Roster, superflex *bool,
) ([]map[string]any, error) {
	all := make([]string, 0, len(rosters)*rosterPlayerSlots)
	for i := range rosters {
		all = append(all, rosters[i].Players...)
	}

	values, err := s.leagueValues(ctx, leagueID, superflex)
	if err != nil {
		return nil, err
	}
	found, err := s.fetchRosterValues(ctx, all, values)
	if err != nil {
		return nil, err
	}

	// The rosters go out as Sleeper sent them, settings and metadata included,
	// so encode them the way the tool will and add the resolved players to that.
	encoded, err := json.Marshal(rosters)
	if err != nil {
		return nil, fmt.Errorf("encode rosters: %w", err)
	}
	items := make([]map[string]any, 0, len(rosters))
	if err := json.Unmarshal(encoded, &items); err != nil {
		return nil, fmt.Errorf("decode rosters: %w", err)
	}

	for i := range rosters {
		details := make([]map[string]any, 0, len(rosters[i].Players))
		for _, sid := range rosters[i].Players {
			row, ok := found[sid]
			if !ok {
				details = append(details, map[string]any{colPlayerID: sid, statusFound: false})
				continue
			}
			_, item := rosterPlayerItem(sid, row)
			if row.tradeValue == nil {
				delete(item, colTradeValue)
			}
			details = append(details, item)
		}
		items[i]["player_details"] = details
		values.describe(items[i])
	}
	return items, nil
}

// rosterRow holds the player data EvaluateRoster reports for one roster slot.
type rosterRow struct {
	fullName, pos, team *string
	age                 *int
	tradeValue          *int
}

// fetchRosterValues looks up a roster's players by Sleeper ID, in one batched
// query instead of one QueryRow per player. The LEFT JOIN still means an
// unranked player gets a row with a nil trade value; a player missing from the
// player table entirely is missing from the result.
func (s *Service) fetchRosterValues(ctx context.Context, players []string, values valueSource) (map[string]rosterRow, error) {
	found := make(map[string]rosterRow, len(players))
	if len(players) == 0 {
		return found, nil
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT p.sleeper_player_id,
		       `+playerNameSQL+` AS full_name, p.position,
		       COALESCE(NULLIF(p.team_abbr, ''), p.team, '') AS team, p.age, %s
		FROM player p LEFT JOIN player_ranking r ON r.player_id = p.id AND r.source = $1 AND r.market = $2
		WHERE p.sleeper_player_id = ANY($3)
	`, values.column()), values.name, values.market, players)
	if err != nil {
		return nil, fmt.Errorf("query roster values: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var r rosterRow
		if err := rows.Scan(&sid, &r.fullName, &r.pos, &r.team, &r.age, &r.tradeValue); err != nil {
			continue
		}
		found[sid] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read roster values: %w", err)
	}
	return found, nil
}

// tradeValueColumn returns the player_ranking trade-value column to use
// for a superflex vs. standard query. FantasyCalc encodes the format in the
// market (each market row holds that format's dynasty value in trade_value),
// so the value is ALWAYS trade_value regardless of the superflex flag —
// sf_trade_value is NULL for FantasyCalc. For Dynasty Daddy / KeepTradeCut
// (single 1QB+SF row), superflex selects the sf_ column.
func tradeValueColumn(source string, superflex bool) string {
	if source == srcFantasyCalc {
		return rankColTradeValue
	}
	if superflex {
		return "r.sf_trade_value"
	}
	return rankColTradeValue
}

// rankingColumns returns the (value, overall_rank, position_rank) SQL column
// expressions for a GetRankings query. For FantasyCalc the trade_value is
// always r.trade_value (format is encoded in the market), but when superflex
// is requested the sf rank columns are used with a COALESCE fallback to the
// standard ranks for rows where sf data is NULL. FantasyPros ECR has no sf data
// at all, so it always falls back. For other sources, superflex selects the sf_
// columns outright.
func rankingColumns(source string, superflex bool) (string, string, string) {
	vCol := rankColTradeValue
	oCol := rankColOverall
	pCol := rankColPosRank
	if !superflex {
		return vCol, oCol, pCol
	}
	if source == srcFantasyCalc || source == srcFantasyPros {
		oCol = "COALESCE(r.sf_overall_rank, r.overall_rank)"
		pCol = "COALESCE(r.sf_position_rank, r.position_rank)"
		return vCol, oCol, pCol
	}
	vCol = "r.sf_trade_value"
	oCol = "r.sf_overall_rank"
	pCol = "r.sf_position_rank"
	return vCol, oCol, pCol
}

// intField returns the int a tool result map holds under key, or 0 when it holds
// something else or nothing at all.
func intField(m map[string]any, key string) int {
	n, ok := m[key].(int)
	if !ok {
		return 0
	}
	return n
}

// strField returns the string a tool result map holds under key, or "" when it
// holds something else or nothing at all.
func strField(m map[string]any, key string) string {
	s, ok := m[key].(string)
	if !ok {
		return ""
	}
	return s
}
