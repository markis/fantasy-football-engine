package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"go.opentelemetry.io/otel"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

func TestSlogHandler_NoOpMode(t *testing.T) {
	p, err := Init(&Config{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(context.Background())

	slog.Info("test message", "key", "val")
}

func TestSlogHandler_StdoutJSON(t *testing.T) {
	p, err := Init(&Config{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(context.Background())

	handler := slog.Default().Handler()
	if handler == nil {
		t.Fatal("default slog handler is nil")
	}
	slog.Info("stdout test message")
}

// recordingExporter keeps the text of every record sent to OTel.
type recordingExporter struct{ messages []string }

func (e *recordingExporter) Export(_ context.Context, records []sdklog.Record) error {
	for i := range records {
		body := records[i].Body()
		e.messages = append(e.messages, body.AsString())
	}
	return nil
}
func (*recordingExporter) Shutdown(context.Context) error   { return nil }
func (*recordingExporter) ForceFlush(context.Context) error { return nil }

func TestSlogHandler_DebugStaysOutOfOTel(t *testing.T) {
	exporter := &recordingExporter{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exporter)))
	prevProvider, prevLogger := otel.GetLoggerProvider(), slog.Default()
	otel.SetLoggerProvider(provider)
	t.Cleanup(func() {
		otel.SetLoggerProvider(prevProvider)
		slog.SetDefault(prevLogger)
	})
	installSlogHandler("test")

	slog.Debug("debug")
	slog.Info("info")
	slog.With("k", "v").WithGroup("g").Debug("debug with attributes")
	slog.With("k", "v").WithGroup("g").Warn("warn")

	if want := []string{"info", "warn"}; !slices.Equal(exporter.messages, want) {
		t.Errorf("OTel got %v, want %v", exporter.messages, want)
	}
}

var errHandler = errors.New("handler failed")

// stubHandler counts its records and answers each with err.
type stubHandler struct {
	slog.Handler
	err     error
	handled int
}

func (*stubHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *stubHandler) Handle(context.Context, slog.Record) error {
	h.handled++
	return h.err
}

func TestFanoutHandler_FailedHandlerDoesNotStopTheRest(t *testing.T) {
	failing, healthy := &stubHandler{err: errHandler}, &stubHandler{}
	err := newFanoutHandler(failing, healthy).Handle(t.Context(), slog.Record{})
	if !errors.Is(err, errHandler) {
		t.Errorf("error = %v, want %v", err, errHandler)
	}
	if healthy.handled != 1 {
		t.Errorf("the second handler got %d records, want 1", healthy.handled)
	}
}
