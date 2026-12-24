package sleeper

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// RateLimiter spaces out requests so that no more than a set number is sent per
// minute. One limiter can serve several clients. A nil *RateLimiter does not
// limit anything.
type RateLimiter struct {
	interval time.Duration
	mu       sync.Mutex
	next     time.Time // when the next request may be sent
}

// NewRateLimiter returns a limiter for perMin requests per minute, or one that
// does not limit anything if perMin is not positive.
func NewRateLimiter(perMin int) *RateLimiter {
	if perMin <= 0 {
		return nil
	}
	return &RateLimiter{interval: time.Minute / time.Duration(perMin)}
}

// wait blocks until the caller may send a request or ctx ends.
func (l *RateLimiter) wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.interval)
	l.mu.Unlock()

	if !at.After(now) {
		return nil
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for rate limit: %w", ctx.Err())
	case <-time.After(at.Sub(now)):
		return nil
	}
}
