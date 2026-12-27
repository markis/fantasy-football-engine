package query

import (
	"context"
	"log/slog"
	"time"
)

const (
	// newsOffseasonDays is how far a news search looks back by default outside the
	// season.
	newsOffseasonDays = 30

	// seasonCheckTimeout is how long a news search waits for Sleeper, which it only
	// asks for its default period.
	seasonCheckTimeout = 2 * time.Second
)

// newsSince returns when the news to search begins: days before now or, without a
// positive days, on the last Sunday. A search ranks by likeness alone, so without
// a period it finds the injuries of last summer. Outside the season no games make
// the news obsolete, and the default is newsOffseasonDays.
func (s *Service) newsSince(ctx context.Context, now time.Time, days int) time.Time {
	if days <= 0 {
		if s.inSeason(ctx) {
			return lastSunday(now)
		}
		days = newsOffseasonDays
	}
	return now.AddDate(0, 0, -days)
}

// inSeason reports whether the regular season or the playoffs are on. Sleeper
// says "pre" or "off" for the rest of the year. Without an answer it is false,
// because the longer period leaves out less.
func (s *Service) inSeason(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, seasonCheckTimeout)
	defer cancel()
	state, err := s.sleeper.GetNFLState(ctx)
	if err != nil {
		slog.Warn("news search: season unknown", "err", err)
		return false
	}
	return state.SeasonType == seasonTypeRegular || state.SeasonType == seasonTypePost
}

// lastSunday returns the start of the last Sunday before today, by the Eastern
// Time of the NFL schedule. On a Sunday that is a week ago: its games are still
// to come, and the news of the whole week is about them.
func lastSunday(now time.Time) time.Time {
	eastern, err := time.LoadLocation("America/New_York")
	if err != nil {
		eastern = time.UTC // no time zone data: Sunday starts a few hours early
	}
	today := now.In(eastern)
	daysAgo := orDefaultPositive(int(today.Weekday()), 7) // Sunday is 0
	return time.Date(today.Year(), today.Month(), today.Day()-daysAgo, 0, 0, 0, 0, eastern)
}
