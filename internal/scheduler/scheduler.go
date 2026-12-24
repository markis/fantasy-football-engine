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
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"ff-engine/internal/config"
)

var (
	errStepNotRegistered = errors.New("step not registered")
	errStepPanic         = errors.New("panic in step")
	errSchedulerStopped  = errors.New("scheduler stopped")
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

// Scheduler manages cron jobs for the daemon.
type Scheduler struct {
	cron    *cron.Cron
	steps   map[string]StepFunc
	mu      sync.RWMutex
	status  map[string]JobStatus
	running map[string]bool
	stopCh  chan struct{}
	stopped bool
	wg      sync.WaitGroup
}

// JobStatus tracks the last run of a job.
type JobStatus struct {
	Name         string    `json:"name"`
	LastRun      time.Time `json:"lastRun"`
	LastStatus   string    `json:"lastStatus"` // ok | error | canceled
	LastDuration string    `json:"lastDuration"`
	NextRun      time.Time `json:"nextRun"`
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
		status:  make(map[string]JobStatus),
		running: make(map[string]bool),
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

func (s *Scheduler) runJob(parent context.Context, job *config.JobConfig, fn StepFunc) {
	ensureInstruments()

	select {
	case <-s.stopCh:
		slog.Info("scheduler stopping — skipping job", "name", job.Name, "step", job.Step)
		return
	default:
	}

	s.mu.Lock()
	if s.running[job.Name] {
		s.mu.Unlock()
		slog.Warn("cron job already running — skipping this trigger", "name", job.Name)
		return
	}
	s.running[job.Name] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, job.Name)
		s.mu.Unlock()
	}()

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
		// err can't tell a run that was cut short from a complete one, because
		// most steps log a failed item and return nil.
		status = "canceled"
		slog.Warn("cron job canceled by shutdown", "name", job.Name, "err", err, "duration", duration)
	case err != nil:
		status = "error"
		span.RecordError(err)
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

	s.mu.Lock()
	s.status[job.Name] = JobStatus{
		Name:         job.Name,
		LastRun:      start,
		LastStatus:   status,
		LastDuration: duration.String(),
	}
	s.mu.Unlock()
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
// lifetime — but if the caller's context is already canceled or the
// scheduler has stopped, the step is never started. A nil error means that
// the step was accepted: it is still skipped if a job of the same name is
// running or if Stop comes first. Triggered goroutines are tracked so Stop
// waits for them to finish.
func (s *Scheduler) TriggerStep(ctx context.Context, step string, job *config.JobConfig) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("trigger step %s: %w", step, err)
	}
	s.mu.RLock()
	if s.stopped {
		s.mu.RUnlock()
		return fmt.Errorf("trigger step %s: %w", step, errSchedulerStopped)
	}
	fn, ok := s.steps[step]
	if !ok {
		s.mu.RUnlock()
		return fmt.Errorf("%w: %s", errStepNotRegistered, step)
	}
	s.wg.Add(1)
	s.mu.RUnlock()

	var jobCopy config.JobConfig
	if job != nil {
		jobCopy = *job
	}
	jobCopy.Step = step
	// Detach the caller's cancellation so the step runs to completion
	// independent of the request lifetime, while keeping its values and
	// the per-job timeout (see runJob's context.WithoutCancel).
	go func() {
		defer s.wg.Done()
		s.runJob(ctx, &jobCopy, fn)
	}()
	return nil
}
