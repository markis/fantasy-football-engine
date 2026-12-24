package scheduler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"ff-engine/internal/config"
)

func newRegistrationScheduler(t *testing.T, tz string) *Scheduler {
	t.Helper()
	s, err := New(tz)
	if err != nil {
		t.Fatalf("New(%q): %v", tz, err)
	}
	return s
}

func TestAddJob_RejectsBadJobs(t *testing.T) {
	s := newRegistrationScheduler(t, "UTC")
	s.RegisterStep("known", func(context.Context, config.JobConfig) error { return nil })

	if err := s.AddJob(&config.JobConfig{Name: "a", Schedule: "0 0 3 * * *", Step: "unknown"}); !errors.Is(err, errStepNotRegistered) {
		t.Errorf("unknown step: got %v, want %v", err, errStepNotRegistered)
	}
	// Five fields: the scheduler wants seconds first.
	if err := s.AddJob(&config.JobConfig{Name: "b", Schedule: "0 3 * * *", Step: "known"}); err == nil {
		t.Error("a schedule without seconds was accepted")
	}
	if n := len(s.cron.Entries()); n != 0 {
		t.Errorf("%d rejected jobs were scheduled", n)
	}
	if err := s.AddJob(&config.JobConfig{Name: "c", Schedule: "0 0 3 * * *", Step: "known"}); err != nil {
		t.Errorf("valid job: %v", err)
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Errorf("%d jobs scheduled, want 1", n)
	}
}

// TestAddJob_UsesTimezone checks that schedules are read in the configured
// timezone, and in UTC when that timezone is unknown.
func TestAddJob_UsesTimezone(t *testing.T) {
	for _, tc := range []struct {
		tz      string
		wantUTC int
	}{
		{"Asia/Tokyo", 18}, // 03:00 there, all year round
		{"Not/AZone", 3},
	} {
		s := newRegistrationScheduler(t, tc.tz)
		s.RegisterStep("known", func(context.Context, config.JobConfig) error { return nil })
		if err := s.AddJob(&config.JobConfig{Name: "nightly", Schedule: "0 0 3 * * *", Step: "known"}); err != nil {
			t.Fatalf("AddJob: %v", err)
		}
		entry := s.cron.Entries()[0]
		next := entry.Schedule.Next(time.Date(2026, 1, 15, 0, 0, 0, 0, s.cron.Location()))
		if got := next.UTC().Hour(); got != tc.wantUTC {
			t.Errorf("%s: 03:00 job runs at %d:00 UTC, want %d:00", tc.tz, got, tc.wantUTC)
		}
	}
}

func TestTriggerStep_RefusesBeforeStarting(t *testing.T) {
	s := newRegistrationScheduler(t, "UTC")
	var mu sync.Mutex
	var ran []config.JobConfig
	s.RegisterStep("known", func(_ context.Context, job config.JobConfig) error {
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, job)
		return nil
	})

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.TriggerStep(canceled, "known", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled caller: got %v, want %v", err, context.Canceled)
	}
	if err := s.TriggerStep(t.Context(), "unknown", nil); !errors.Is(err, errStepNotRegistered) {
		t.Errorf("unknown step: got %v, want %v", err, errStepNotRegistered)
	}
	s.wg.Wait()
	if len(ran) != 0 {
		t.Fatalf("a refused trigger ran %v", ran)
	}

	// The job says which options to use, not which step: that is the argument.
	job := config.JobConfig{Name: "manual", Step: "other", Limit: 7}
	if err := s.TriggerStep(t.Context(), "known", &job); err != nil {
		t.Fatalf("TriggerStep: %v", err)
	}
	s.wg.Wait()
	if err := s.TriggerStep(t.Context(), "known", nil); err != nil {
		t.Fatalf("TriggerStep without a job: %v", err)
	}
	s.wg.Wait()
	want := []config.JobConfig{{Name: "manual", Step: "known", Limit: 7}, {Step: "known"}}
	if !slices.Equal(ran, want) {
		t.Errorf("ran %+v, want %+v", ran, want)
	}
	if job.Step != "other" {
		t.Error("TriggerStep changed the caller's job")
	}
}

// A caller must not be told that a step was started if nothing runs.
func TestTriggerStep_RefusesRunningStep(t *testing.T) {
	s := newRegistrationScheduler(t, "UTC")
	started, release := make(chan struct{}), make(chan struct{})
	slow := func(context.Context, config.JobConfig) error {
		started <- struct{}{}
		<-release
		return nil
	}
	s.RegisterStep("slow", slow)
	var scheduled sync.WaitGroup
	scheduled.Go(func() { s.runJob(t.Context(), &config.JobConfig{Name: "hourly", Step: "slow"}, slow) })
	<-started
	if err := s.TriggerStep(t.Context(), "slow", nil); !errors.Is(err, errStepRunning) {
		t.Errorf("trigger during a scheduled run: got %v, want %v", err, errStepRunning)
	}
	release <- struct{}{}
	scheduled.Wait()

	if err := s.TriggerStep(t.Context(), "slow", nil); err != nil {
		t.Fatalf("trigger after the scheduled run: %v", err)
	}
	<-started
	if err := s.TriggerStep(t.Context(), "slow", nil); !errors.Is(err, errStepRunning) {
		t.Errorf("trigger during a triggered run: got %v, want %v", err, errStepRunning)
	}
	release <- struct{}{}
	s.wg.Wait()
	if len(s.running) != 0 {
		t.Errorf("%v still counts as running", s.running)
	}
}

// TestRunJob_CountsStatus checks the status label of ff.jobs.total, which is
// what tells a shutdown apart from a failing job on a dashboard.
func TestRunJob_CountsStatus(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	once = sync.Once{} // bind the package's instruments to this test's provider
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		once = sync.Once{}
	})

	s := newRegistrationScheduler(t, "UTC")
	started := make(chan struct{})
	s.RegisterStep("ok", func(context.Context, config.JobConfig) error { return nil })
	s.RegisterStep("bad", func(context.Context, config.JobConfig) error { return errors.ErrUnsupported })
	s.RegisterStep("slow", func(ctx context.Context, _ config.JobConfig) error {
		close(started)
		<-ctx.Done()
		return nil
	})
	for _, step := range []string{"ok", "bad", "slow"} {
		if err := s.TriggerStep(t.Context(), step, &config.JobConfig{Name: step}); err != nil {
			t.Fatalf("TriggerStep(%s): %v", step, err)
		}
		if step != "slow" {
			s.wg.Wait()
		}
	}
	<-started
	s.Stop()

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect: %v", err)
	}
	got := map[string]string{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			total, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != "ff.jobs.total" || !ok {
				continue
			}
			for _, point := range total.DataPoints {
				step, _ := point.Attributes.Value("step")
				status, _ := point.Attributes.Value("status")
				got[step.AsString()] = status.AsString()
			}
		}
	}
	for step, want := range map[string]string{"ok": "ok", "bad": "error", "slow": "canceled"} {
		if got[step] != want {
			t.Errorf("step %s counted as %q, want %q", step, got[step], want)
		}
	}
}
