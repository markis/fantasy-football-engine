package sleeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ff-engine/internal/models"
	"ff-engine/internal/telemetry"
)

var (
	errSleeperHTTP        = errors.New("sleeper HTTP error")
	errPlayerDumpShape    = errors.New("player dump: unexpected top-level JSON shape")
	errInvalidPathSegment = errors.New("sleeper: invalid URL path segment")
	errInvalidTrendType   = errors.New("sleeper: invalid trend type")

	// maxJSONResponseBytes caps 200 OK JSON responses decoded via get().
	// It is a var so tests can lower it without allocating tens of MiB.
	maxJSONResponseBytes int64 = 16 << 20 // 16 MiB

	// maxPlayerDumpBytes caps the streaming /players/nfl response (~16-25 MiB).
	maxPlayerDumpBytes int64 = 64 << 20 // 64 MiB
)

// maxErrorBodyBytes caps how much of a non-200 response body is read for
// the error message — error paths must not become unbounded allocations.
const maxErrorBodyBytes = 64 << 10 // 64 KiB

// Client is a Sleeper Fantasy Football API client.
type Client struct {
	baseURL string
	client  *http.Client
	cache   map[string]cacheEntry
	mu      sync.RWMutex
}

type cacheEntry struct {
	data    any
	expires time.Time
}

// cacheSweepThreshold triggers an expired-entry sweep once the cache grows
// past this many entries, so paths that are cached once but never looked up
// again (a league that stops being synced, say) don't accumulate forever.
const cacheSweepThreshold = 200

// New creates a new Sleeper API client. Response caching lives for the
// whole process — this client is constructed once at daemon startup and
// kept for the daemon's entire lifetime, not just a single run.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  telemetry.NewHTTPClient(30 * time.Second),
		cache:   make(map[string]cacheEntry),
	}
}

// copyCacheEntry deep-copies a cached value into target via re-marshal.
func copyCacheEntry(data, target any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal cache entry: %w", err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("unmarshal cache entry: %w", err)
	}
	return nil
}

// get fetches JSON from the Sleeper API with caching and retry.
func (c *Client) get(ctx context.Context, path string, target any) error {
	c.mu.RLock()
	entry, ok := c.cache[path]
	c.mu.RUnlock()
	if ok {
		if time.Now().Before(entry.expires) {
			return copyCacheEntry(entry.data, target)
		}
		// Expired — evict now rather than leaving it for the size-triggered sweep.
		c.mu.Lock()
		delete(c.cache, path)
		c.mu.Unlock()
	}

	resp, err := c.doGet(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(target); decodeErr != nil {
		return fmt.Errorf("decode sleeper response %s: %w", path, decodeErr)
	}
	// Cache the result (re-marshal for storage)
	raw, marshalErr := json.Marshal(target)
	if marshalErr != nil {
		return fmt.Errorf("marshal for cache %s: %w", path, marshalErr)
	}
	var stored any
	if unmarshalErr := json.Unmarshal(raw, &stored); unmarshalErr != nil {
		return fmt.Errorf("unmarshal for cache %s: %w", path, unmarshalErr)
	}
	c.mu.Lock()
	c.cache[path] = cacheEntry{data: stored, expires: time.Now().Add(5 * time.Minute)}
	if len(c.cache) > cacheSweepThreshold {
		c.sweepExpiredLocked()
		// Hot entries never expire, so a sweep alone can leave the cache
		// above the threshold forever. Hard-reset once evicting expired
		// entries isn't enough — entries are fully decoded API payloads,
		// so an unbounded cache is an unbounded heap.
		if len(c.cache) > cacheSweepThreshold {
			c.cache = make(map[string]cacheEntry)
		}
	}
	c.mu.Unlock()
	return nil
}

// sweepExpiredLocked removes expired cache entries. Callers must hold c.mu
// for writing.
func (c *Client) sweepExpiredLocked() {
	now := time.Now()
	for k, v := range c.cache {
		if now.After(v.expires) {
			delete(c.cache, k)
		}
	}
}

// doGet performs an HTTP GET against the Sleeper API with the same
// retry-with-backoff behavior as get(), but returns the raw response
// instead of decoding+caching it — used for endpoints too large to cache
// (StreamPlayerDump's ~16MB player database).
func (c *Client) doGet(ctx context.Context, path string) (*http.Response, error) {
	reqURL := c.baseURL + "/" + path
	var lastErr error
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, http.NoBody)
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		resp, err := c.client.Do(req)
		if err != nil {
			lastErr = err
			if waitErr := waitBeforeRetry(ctx, attempt); waitErr != nil {
				return nil, fmt.Errorf("sleeper GET %s: %w", path, waitErr)
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
			if err != nil {
				body = []byte("(unable to read error body)")
			}
			resp.Body.Close()
			lastErr = fmt.Errorf("%s: %w (%d): %s", path, errSleeperHTTP, resp.StatusCode, string(body))
			if waitErr := waitBeforeRetry(ctx, attempt); waitErr != nil {
				return nil, fmt.Errorf("sleeper GET %s: %w", path, waitErr)
			}
			continue
		}
		return resp, nil
	}
	return nil, fmt.Errorf("sleeper GET %s failed after 3 attempts: %w", path, lastErr)
}

// waitBeforeRetry sits out the backoff that follows a failed attempt. It
// returns early once ctx is done: a canceled job or request has to fail at
// once, not sleep through every retry it has left, or the scheduler's Stop
// waits on it for as long as it has calls to make.
func waitBeforeRetry(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("retry canceled: %w", ctx.Err())
	case <-time.After(time.Duration(attempt+1) * time.Second):
		return nil
	}
}

// nflState mirrors the /state/<sport> payload. Sleeper names these keys in
// snake_case; models.NFLState keeps the repo's camelCase JSON, so it is built
// field by field rather than decoded straight from the payload. SeasonType is
// "pre", "post" or "regular", and the league year is sent as a string ("2026").
type nflState struct {
	Week       int     `json:"week"`
	Season     string  `json:"season"`
	SeasonType string  `json:"season_type"`
	LeagueYear FlexInt `json:"league_season"`
}

// GetNFLState returns the current NFL state.
func (c *Client) GetNFLState(ctx context.Context) (*models.NFLState, error) {
	var state nflState
	if err := c.get(ctx, "state/nfl", &state); err != nil {
		return nil, err
	}
	return &models.NFLState{
		Week:       state.Week,
		Season:     state.Season,
		SeasonType: state.SeasonType,
		LeagueYear: int(state.LeagueYear),
	}, nil
}

// sanitizePathSegment validates and URL-escapes a single Sleeper API path
// segment. Empty values, dot-segments ("." / ".."), path separators, query
// or fragment delimiters, and control characters are rejected so callers
// cannot traverse into unrelated endpoints (e.g. "../players/nfl").
func sanitizePathSegment(name, value string) (string, error) {
	if value == "" || value == "." || value == ".." ||
		strings.Contains(value, "..") ||
		strings.ContainsAny(value, "/\\?#\r\n\x00") {
		return "", fmt.Errorf("%w: %s", errInvalidPathSegment, name)
	}
	return url.PathEscape(value), nil
}

// GetUserInfo returns user info by username or user ID.
func (c *Client) GetUserInfo(ctx context.Context, usernameOrID string) (User, error) {
	seg, err := sanitizePathSegment("username_or_user_id", usernameOrID)
	if err != nil {
		return User{}, err
	}
	var u User
	if err := c.get(ctx, "user/"+seg, &u); err != nil {
		return User{}, err
	}
	return u, nil
}

// GetUserLeagues returns a user's leagues for a season.
func (c *Client) GetUserLeagues(ctx context.Context, userID, season string) ([]League, error) {
	uidSeg, err := sanitizePathSegment("user_id", userID)
	if err != nil {
		return nil, err
	}
	seasonSeg, err := sanitizePathSegment("season", season)
	if err != nil {
		return nil, err
	}
	var leagues []League
	if err := c.get(ctx, fmt.Sprintf("user/%s/leagues/nfl/%s", uidSeg, seasonSeg), &leagues); err != nil {
		return nil, err
	}
	return leagues, nil
}

// GetLeagueInfo returns league info.
func (c *Client) GetLeagueInfo(ctx context.Context, leagueID string) (League, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return League{}, err
	}
	var lg League
	if err := c.get(ctx, "league/"+seg, &lg); err != nil {
		return League{}, err
	}
	return lg, nil
}

// GetLeagueRosters returns rosters for a league.
func (c *Client) GetLeagueRosters(ctx context.Context, leagueID string) ([]Roster, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var rosters []Roster
	if err := c.get(ctx, "league/"+seg+"/rosters", &rosters); err != nil {
		return nil, err
	}
	return rosters, nil
}

// GetLeagueUsers returns users/managers for a league.
func (c *Client) GetLeagueUsers(ctx context.Context, leagueID string) ([]User, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var users []User
	if err := c.get(ctx, "league/"+seg+"/users", &users); err != nil {
		return nil, err
	}
	return users, nil
}

// GetLeagueMatchups returns matchups for a league/week.
func (c *Client) GetLeagueMatchups(ctx context.Context, leagueID string, week int) ([]Matchup, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var matchups []Matchup
	if err := c.get(ctx, fmt.Sprintf("league/%s/matchups/%d", seg, week), &matchups); err != nil {
		return nil, err
	}
	return matchups, nil
}

// GetLeagueTransactions returns transactions for a league/week.
func (c *Client) GetLeagueTransactions(ctx context.Context, leagueID string, week int) ([]Transaction, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var txns []Transaction
	if err := c.get(ctx, fmt.Sprintf("league/%s/transactions/%d", seg, week), &txns); err != nil {
		return nil, err
	}
	return txns, nil
}

// GetLeagueDrafts returns drafts for a league.
func (c *Client) GetLeagueDrafts(ctx context.Context, leagueID string) ([]Draft, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var drafts []Draft
	if err := c.get(ctx, "league/"+seg+"/drafts", &drafts); err != nil {
		return nil, err
	}
	return drafts, nil
}

// GetLeagueTradedPicks returns traded picks for a league.
func (c *Client) GetLeagueTradedPicks(ctx context.Context, leagueID string) ([]TradedPick, error) {
	seg, err := sanitizePathSegment("league_id", leagueID)
	if err != nil {
		return nil, err
	}
	var picks []TradedPick
	if err := c.get(ctx, "league/"+seg+"/traded_picks", &picks); err != nil {
		return nil, err
	}
	return picks, nil
}

// GetTrendingPlayers returns trending players.
func (c *Client) GetTrendingPlayers(ctx context.Context, trendType string, lookbackHours, limit int) ([]TrendingPlayer, error) {
	if trendType != "add" && trendType != "drop" {
		return nil, fmt.Errorf("%w: %q (must be \"add\" or \"drop\")", errInvalidTrendType, trendType)
	}
	var players []TrendingPlayer
	path := fmt.Sprintf("players/nfl/trending/%s?lookback_hours=%d&limit=%d", trendType, lookbackHours, limit)
	if err := c.get(ctx, path, &players); err != nil {
		return nil, err
	}
	return players, nil
}

// StreamPlayerDump streams the full Sleeper NFL player database (~16MB JSON)
// one player at a time, invoking fn for each (sleeperID, player) pair. The
// dump is far too large to materialize: decoding it wholesale (even into
// typed structs) holds every player object in the heap at once and has
// OOMed the daemon. Token-walking the top-level object keeps peak memory
// at one player. This is NOT cached due to size.
func (c *Client) StreamPlayerDump(ctx context.Context, fn func(pid string, p *Player) error) error {
	resp, err := c.doGet(ctx, "players/nfl")
	if err != nil {
		return fmt.Errorf("fetch player dump: %w", err)
	}
	defer resp.Body.Close()

	dec := json.NewDecoder(io.LimitReader(resp.Body, maxPlayerDumpBytes))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("decode player dump: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("%w: expected object, got %v", errPlayerDumpShape, tok)
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("decode player dump: %w", err)
		}
		pid, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("%w: expected object key, got %v", errPlayerDumpShape, keyTok)
		}
		var p Player
		if err := dec.Decode(&p); err != nil {
			return fmt.Errorf("decode player %s: %w", pid, err)
		}
		if err := fn(pid, &p); err != nil {
			return err
		}
	}
	return nil
}

// CurrentSeason returns the current NFL season string.
func (c *Client) CurrentSeason(ctx context.Context) string {
	state, err := c.GetNFLState(ctx)
	if err != nil || state.Season == "" {
		fallback := nflSeasonFromDate(time.Now())
		slog.Warn("sleeper: falling back to date-derived season", "err", err, "season", fallback)
		return fallback
	}
	return state.Season
}

// nflSeasonFromDate estimates the NFL season year for a given date. The NFL
// season runs roughly March-February, so January/February dates belong to
// the season that started the previous calendar year.
func nflSeasonFromDate(t time.Time) string {
	year := t.Year()
	if t.Month() < time.March {
		year--
	}
	return strconv.Itoa(year)
}

// CurrentWeek returns the current regular-season NFL week (1-18). During
// post-season ("post", where Sleeper resets week to 1..4) and off-season
// ("off"), all 18 regular-season weeks are complete so it returns 18. That is
// about the season just played: during the off-season CurrentSeason moves on to
// the next one, whose leagues book their transactions under week 1. Returns 0
// if the state cannot be fetched, the season type is unrecognized, or no
// preseason week has started.
func (c *Client) CurrentWeek(ctx context.Context) int {
	state, err := c.GetNFLState(ctx)
	if err != nil {
		return 0
	}
	switch state.SeasonType {
	case "regular", "pre":
		w := max(state.Week, 0)
		return min(w, 18)
	case "post", "off":
		return 18
	default:
		return 0
	}
}
