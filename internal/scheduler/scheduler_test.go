package scheduler

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"ff-engine/internal/config"
)

func TestRunJob_EmitsSpan(t *testing.T) {
	spanExporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(spanExporter),
	)
	otel.SetTracerProvider(tp)
	once = sync.Once{} // bind the package's instruments to this test's provider
	defer tp.Shutdown(context.Background())

	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}
	s.RegisterStep("test.step", func(_ context.Context, _ config.JobConfig) error {
		return nil
	})

	job := &config.JobConfig{Name: "test-job", Step: "test.step"}
	s.runJob(context.Background(), job, s.steps["test.step"])

	spans := spanExporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	if spans[0].Name != "cron.test-job" {
		t.Errorf("span name = %q, want %q", spans[0].Name, "cron.test-job")
	}
}

func TestRunJob_EmitsMetrics(t *testing.T) {
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))
	otel.SetMeterProvider(mp)
	once = sync.Once{} // bind the package's instruments to this test's provider
	defer mp.Shutdown(context.Background())

	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	otel.SetTracerProvider(tp)
	defer tp.Shutdown(context.Background())

	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}
	s.RegisterStep("test.step", func(_ context.Context, _ config.JobConfig) error {
		return nil
	})

	job := &config.JobConfig{Name: "metric-job", Step: "test.step"}
	s.runJob(context.Background(), job, s.steps["test.step"])

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	foundDuration := false
	foundTotal := false
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch m.Name {
			case "ff.jobs.duration":
				foundDuration = true
			case "ff.jobs.total":
				foundTotal = true
			}
		}
	}
	if !foundDuration {
		t.Error("ff.jobs.duration histogram not emitted")
	}
	if !foundTotal {
		t.Error("ff.jobs.total counter not emitted")
	}
}

func TestRunJob_SkipsDuplicateRun(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	otel.SetTracerProvider(tp)
	defer tp.Shutdown(context.Background())

	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}

	block := make(chan struct{})
	s.RegisterStep("slow.step", func(_ context.Context, _ config.JobConfig) error {
		<-block
		return nil
	})

	job := &config.JobConfig{Name: "dupe-job", Step: "slow.step"}
	var first sync.WaitGroup
	first.Go(func() { s.runJob(context.Background(), job, s.steps["slow.step"]) })
	time.Sleep(50 * time.Millisecond)
	s.runJob(context.Background(), job, s.steps["slow.step"])
	close(block)
	first.Wait()
}

func TestStop_CancelsInFlightTriggerStepAndWaits(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	otel.SetTracerProvider(tp)
	defer tp.Shutdown(context.Background())

	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan context.Context, 1)
	var (
		finished atomic.Bool
		stepErr  atomic.Value
	)
	s.RegisterStep("long.step", func(ctx context.Context, _ config.JobConfig) error {
		started <- ctx
		<-ctx.Done()
		// Simulate brief cleanup work after cancellation so Stop must wait for it.
		time.Sleep(30 * time.Millisecond)
		stepErr.Store(ctx.Err())
		finished.Store(true)
		return ctx.Err()
	})

	// Cancel the caller's request context immediately after TriggerStep returns;
	// the job must remain running until Stop is called.
	reqCtx, reqCancel := context.WithCancel(context.Background())
	if err := s.TriggerStep(reqCtx, "long.step", &config.JobConfig{Name: "manual:long.step"}); err != nil {
		t.Fatalf("TriggerStep: %v", err)
	}
	stepCtx := <-started
	reqCancel()

	// reqCancel has already canceled every context derived from reqCtx.
	if err := stepCtx.Err(); err != nil {
		t.Fatalf("step context ended with the caller's (%v); expected it to survive until Stop", err)
	}

	s.Stop()

	if !finished.Load() {
		t.Fatal("Stop returned before TriggerStep goroutine finished")
	}
	gotErr, _ := stepErr.Load().(error)
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("step ctx.Err() = %v, want context.Canceled", gotErr)
	}
}

func TestStop_CancelsInFlightCronJob(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	otel.SetTracerProvider(tp)
	defer tp.Shutdown(context.Background())

	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	var (
		startOnce sync.Once
		finished  atomic.Bool
		stepErr   atomic.Value
	)
	s.RegisterStep("cron.step", func(ctx context.Context, _ config.JobConfig) error {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		stepErr.Store(ctx.Err())
		finished.Store(true)
		return ctx.Err()
	})
	if err := s.AddJob(&config.JobConfig{
		Name:     "every-second",
		Schedule: "* * * * * *",
		Step:     "cron.step",
	}); err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	s.Start()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		s.Stop()
		t.Fatal("cron job did not start in time")
	}

	s.Stop()

	if !finished.Load() {
		t.Fatal("Stop returned before running cron job finished")
	}
	gotErr, _ := stepErr.Load().(error)
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("cron step ctx.Err() = %v, want context.Canceled", gotErr)
	}
}

func TestTriggerStep_AfterStopReturnsError(t *testing.T) {
	s, err := New("UTC")
	if err != nil {
		t.Fatal(err)
	}
	s.RegisterStep("test.step", func(_ context.Context, _ config.JobConfig) error {
		return nil
	})
	s.Stop()

	err = s.TriggerStep(context.Background(), "test.step", &config.JobConfig{Name: "manual:test.step"})
	if !errors.Is(err, errSchedulerStopped) {
		t.Fatalf("TriggerStep after Stop = %v, want %v", err, errSchedulerStopped)
	}
}

func TestTriggerStep_ConcurrentWithStop(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
	otel.SetTracerProvider(tp)
	defer tp.Shutdown(context.Background())

	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			s, err := New("UTC")
			if err != nil {
				t.Fatal(err)
			}
			var started, running atomic.Int32
			s.RegisterStep("quick.step", func(ctx context.Context, _ config.JobConfig) error {
				n := started.Add(1)
				running.Add(1)
				defer running.Add(-1)
				<-ctx.Done()
				// Clean up for a while in fake time. The step that started last
				// is done first, so waiting for that one alone is not enough.
				time.Sleep(time.Minute / time.Duration(n))
				return ctx.Err()
			})

			var callers sync.WaitGroup
			trigger := func(id int) {
				job := &config.JobConfig{Name: "manual:quick-" + strconv.Itoa(id)}
				err := s.TriggerStep(context.Background(), "quick.step", job)
				if err != nil && !errors.Is(err, errSchedulerStopped) {
					t.Errorf("TriggerStep = %v, want nil or %v", err, errSchedulerStopped)
				}
			}
			for i := range 16 {
				callers.Go(func() { trigger(i) })
			}
			synctest.Wait() // these 16 steps are running

			// 16 more calls race with Stop.
			for i := range 16 {
				callers.Go(func() { trigger(16 + i) })
			}
			s.Stop()
			if n := running.Load(); n != 0 {
				t.Errorf("Stop returned with %d steps still running", n)
				time.Sleep(time.Hour) // the bubble must not end before its goroutines do
			}
			callers.Wait()
		})
	}
}

var errTestStep = errors.New("step failed")

// TestRunJob_RecordsStatus checks that a job cut short by Stop is told apart
// from one that finished and from one that failed by itself, whether or not
// its step reports the cancellation.
func TestRunJob_RecordsStatus(t *testing.T) {
	cases := []struct {
		name string
		step StepFunc
		want string
	}{
		{"finished", func(context.Context, config.JobConfig) error { return nil }, "ok"},
		{"failed", func(context.Context, config.JobConfig) error { return errTestStep }, "error"},
		{"canceled, error swallowed", func(ctx context.Context, _ config.JobConfig) error {
			<-ctx.Done()
			return nil
		}, "canceled"},
		{"canceled, error returned", func(ctx context.Context, _ config.JobConfig) error {
			<-ctx.Done()
			return ctx.Err()
		}, "canceled"},
		{"panic while canceled", func(ctx context.Context, _ config.JobConfig) error {
			<-ctx.Done()
			panic("boom")
		}, "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New("UTC")
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			finished := make(chan struct{})
			job := &config.JobConfig{Name: "job", Step: "step"}
			go func() {
				defer close(finished)
				s.runJob(context.Background(), job, func(ctx context.Context, job config.JobConfig) error {
					close(started)
					return tc.step(ctx, job)
				})
			}()
			<-started
			if tc.want == "canceled" || tc.name == "panic while canceled" {
				s.Stop()
			}
			<-finished
			if got := s.status["job"].LastStatus; got != tc.want {
				t.Errorf("status = %q, want %q", got, tc.want)
			}
		})
	}
}
