package telemetry

import (
	"context"
	"sync"
	"time"
)

const (
	// patienceBudget is how long the failing requests of one job may take in all.
	// In an outage every request fails, and the job still has to end within the
	// scheduler's limit of an hour.
	patienceBudget = 10 * time.Minute

	// patientAttempts spreads the attempts over at least 31 s.
	patientAttempts = 6

	// patientRetryAfter is the longest Retry-After that a patient request waits out.
	patientRetryAfter = 5 * time.Minute
)

type patienceKey struct{}

// patience is what is left of a job's patienceBudget.
type patience struct {
	mu   sync.Mutex
	left time.Duration
}

// WithPatience returns a context whose requests DoWithRetry repeats for minutes
// instead of seconds, also after a timeout. It is for jobs, which nobody waits
// for. All requests of the context share patienceBudget; once it is used up, the
// usual limits apply.
func WithPatience(ctx context.Context) context.Context {
	return context.WithValue(ctx, patienceKey{}, &patience{left: patienceBudget})
}

// IsPatient reports whether ctx comes from WithPatience.
func IsPatient(ctx context.Context) bool {
	return patienceOf(ctx) != nil
}

func patienceOf(ctx context.Context) *patience {
	p, ok := ctx.Value(patienceKey{}).(*patience)
	if !ok {
		return nil
	}
	return p
}

// spend takes the time that a request with a failed attempt took off the budget.
func (p *patience) spend(d time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.left -= d
}

// retryLimits says how long DoWithRetry goes on.
type retryLimits struct {
	attempts   int
	retryAfter time.Duration // the longest Retry-After that is waited out
	window     time.Duration // how long after the first attempt another one may start
}

// limits returns the limits of the next request.
func (p *patience) limits() retryLimits {
	usual := retryLimits{attempts: retryAttempts, retryAfter: maxRetryAfter, window: retryWindow}
	if p == nil {
		return usual
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.left <= retryWindow {
		return usual
	}
	return retryLimits{attempts: patientAttempts, retryAfter: patientRetryAfter, window: p.left}
}
