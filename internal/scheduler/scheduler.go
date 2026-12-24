package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"ff-engine/internal/config"
)

var (
	errStepNotRegistered = errors.New("step not registered")
	errStepPanic         = errors.New("panic in step")
	errSchedulerStopped  = errors.New("scheduler stopped")
	errStepRunning       = errors.New("step already running")
)

var (
	once     sync.Once
	tracer   trace.Tracer
	meter    metric.Meter
	jobDur   metric.Float64Histogram
	jobTotal metric.Int64Counter
)

func ensureInstruments() {
	once.Do(func() {
		tracer = otel.Tracer("ff-engine")
		meter = otel.Meter("ff-engine")
		jobDur, _ = meter.Float64Histogram("ff.jobs.duration", //nolint:errcheck // no-op if meter provider lacks this instrument
			metric.WithUnit("s"),
		)
		jobTotal, _ = meter.Int64Counter("ff.jobs.total", //nolint:errcheck // no-op if meter provider lacks this instrument
			metric.WithDescription("Total cron jobs run"),
		)
	})
}

// StepFunc is a function that runs a pipeline step.
type StepFunc func(ctx context.Context, job config.JobConfig) error

// runTarget is what a run works on: a step and, for the rankings sync, the
// ranking it syncs.
type runTarget struct {
	step   string
	source string
	market int
}

func targetOf(job *config.JobConfig) runTarget {
	return runTarget{step: job.Step, source: job.Source, market: job.Market}
}

// overlaps reports whether runs on t and other may do the same work. A run
// without a source and market, as a manual one, leaves the choice to the step,
// so it may overlap with every run of that step.
func (t runTarget) overlaps(other runTarget) bool {
	wholeStep := runTarget{step: t.step}
	return t.step == other.step && (t == other || t == wholeStep || other == wholeStep)
}

// Scheduler manages cron jobs for the daemon.
type Scheduler struct {
	cron    *cron.Cron
	steps   map[string]StepFunc
	mu      sync.RWMutex
	running map[runTarget]bool
	stopCh  chan struct{}
	stopped bool
	wg      sync.WaitGroup
}

// New creates a new scheduler.
func New(tz string) (*Scheduler, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	c := cron.New(cron.WithLocation(loc), cron.WithSeconds())
	s := &Scheduler{
		cron:    c,
		steps:   make(map[string]StepFunc),
		running: make(map[runTarget]bool),
		stopCh:  make(chan struct{}),
	}
	return s, nil
}

// RegisterStep registers a step function.
func (s *Scheduler) RegisterStep(name string, fn StepFunc) {
	s.mu.Lock()
	s.steps[name] = fn
	s.mu.Unlock()
}

// AddJob adds a cron job.
func (s *Scheduler) AddJob(job *config.JobConfig) error {
	s.mu.RLock()
	stepFn, ok := s.steps[job.Step]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %s", errStepNotRegistered, job.Step)
	}

	_, err := s.cron.AddFunc(job.Schedule, func() {
		s.runJob(context.Background(), job, stepFn)
	})
	if err != nil {
		return fmt.Errorf("add cron job %s: %w", job.Name, err)
	}
	slog.Info("registered cron job", "name", job.Name, "schedule", job.Schedule, "step", job.Step)
	return nil
}

// runJob runs a scheduled job, unless a run that may do the same work is already
// going.
func (s *Scheduler) runJob(parent context.Context, job *config.JobConfig, fn StepFunc) {
	s.mu.Lock()
	claimed := s.claimLocked(targetOf(job))
	s.mu.Unlock()
	if !claimed {
		slog.Warn("step already running — skipping this trigger", "name", job.Name, "step", job.Step)
		return
	}
	s.runClaimed(parent, job, fn)
}

// runClaimed runs job, whose target the caller has claimed, and then releases
// the target.
func (s *Scheduler) runClaimed(parent context.Context, job *config.JobConfig, fn StepFunc) {
	defer func() {
		s.mu.Lock()
		delete(s.running, targetOf(job))
		s.mu.Unlock()
	}()

	ensureInstruments()

	select {
	case <-s.stopCh:
		slog.Info("scheduler stopping — skipping job", "name", job.Name, "step", job.Step)
		return
	default:
	}

	// Detach the caller's cancellation so the job runs to completion
	// independent of the triggering request (or cron tick), while
	// inheriting its values and applying the per-job timeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 1*time.Hour)
	defer cancel()

	// Cancel the job context if Stop is called so in-flight jobs unwind
	// promptly instead of blocking shutdown for up to an hour.
	stopDone := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-s.stopCh:
			cancel()
		case <-stopDone:
		}
	}()
	defer func() {
		close(stopDone)
		<-watcherDone
	}()

	ctx, span := tracer.Start(ctx, "cron."+job.Name)
	defer span.End()

	start := time.Now()
	slog.Info("running cron job", "name", job.Name, "step", job.Step)
	err := runStep(ctx, job, fn)
	// Only Stop cancels ctx before this point: the caller's cancellation is
	// detached above, and the one-hour limit ends in DeadlineExceeded.
	canceled := errors.Is(ctx.Err(), context.Canceled)
	duration := time.Since(start)

	status := "ok"
	switch {
	case canceled && !errors.Is(err, errStepPanic):
		// err can't tell a run that was cut short from a complete one: a step
		// may only log a failed item and return nil.
		status = "canceled"
		slog.Warn("cron job canceled by shutdown", "name", job.Name, "err", err, "duration", duration)
	case err != nil:
		status = "error"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.Bool("error", true))
		slog.Error("cron job failed", "name", job.Name, "err", err, "duration", duration)
	default:
		slog.Info("cron job complete", "name", job.Name, "duration", duration)
	}
	attrs := []attribute.KeyValue{
		attribute.String("step", job.Step),
		attribute.String("status", status),
	}

	jobDur.Record(ctx, duration.Seconds(), metric.WithAttributes(attrs...))
	jobTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// claimLocked marks target as running, or returns false if a run that may do the
// same work is already going. Callers must hold s.mu.
func (s *Scheduler) claimLocked(target runTarget) bool {
	for other := range s.running {
		if target.overlaps(other) {
			return false
		}
	}
	s.running[target] = true
	return true
}

// runStep runs fn and recovers from a panic, converting it into an error so
// one bad step can't take down the whole scheduler (and the daemon along
// with it — cron dispatches jobs on unrecovered goroutines).
func runStep(ctx context.Context, job *config.JobConfig, fn StepFunc) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in cron step", "name", job.Name, "step", job.Step, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("%w (%s): %v", errStepPanic, job.Step, r)
		}
	}()
	return fn(ctx, *job)
}

// Start starts the cron scheduler.
func (s *Scheduler) Start() {
	s.cron.Start()
	slog.Info("scheduler started", "jobs", len(s.cron.Entries()))
}

// Stop stops the cron scheduler, cancels any in-flight job contexts, and waits
// for both cron-scheduled jobs and manually triggered steps to finish. It is
// final: a stopped scheduler can't be started again.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.stopCh)
	}
	s.mu.Unlock()

	ctx := s.cron.Stop()
	<-ctx.Done()
	s.wg.Wait()
	slog.Info("scheduler stopped")
}

// TriggerStep manually triggers a step. The step runs in the background
// (it may take up to an hour), independent of the caller's request
// lifetime — but it is not started, and an error tells why, if the caller's
// context is already canceled, the scheduler has stopped, or a run that may do
// the same work is already going, scheduled or not. A step that was accepted is
// still skipped if Stop comes first. Triggered goroutines are tracked so Stop
// waits for them to finish.
func (s *Scheduler) TriggerStep(ctx context.Context, step string, job *config.JobConfig) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("trigger step %s: %w", step, err)
	}
	var jobCopy config.JobConfig
	if job != nil {
		jobCopy = *job
	}
	jobCopy.Step = step

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return fmt.Errorf("trigger step %s: %w", step, errSchedulerStopped)
	}
	fn, ok := s.steps[step]
	if !ok {
		return fmt.Errorf("%w: %s", errStepNotRegistered, step)
	}
	if !s.claimLocked(targetOf(&jobCopy)) {
		return fmt.Errorf("trigger step %s: %w", step, errStepRunning)
	}
	// Detach the caller's cancellation so the step runs to completion
	// independent of the request lifetime, while keeping its values and
	// the per-job timeout (see runClaimed's context.WithoutCancel).
	s.wg.Go(func() { s.runClaimed(ctx, &jobCopy, fn) })
	return nil
}
