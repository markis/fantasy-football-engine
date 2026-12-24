package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

const testTimeout = 5 * time.Second

func TestInit_NoOpWhenEndpointEmpty(t *testing.T) {
	p, err := Init(&Config{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		t.Fatal("Init returned nil provider")
	}
	if p.otelEnabled() {
		t.Fatal("provider should be in no-op mode when OTelEndpoint is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	p.Shutdown(ctx)
}

func TestInit_OTelEnabledWhenEndpointSet(t *testing.T) {
	p, err := Init(&Config{
		ServiceName:  "test",
		OTelEndpoint: "http://localhost:4318",
		MetricsAddr:  "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p.otelEnabled() {
		t.Fatal("provider should be in OTel mode when OTelEndpoint is set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	p.Shutdown(ctx)
}

func TestShutdown_Idempotent(t *testing.T) {
	p, err := Init(&Config{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p.Shutdown(ctx)
	p.Shutdown(ctx)
}

func TestOTLPGRPCEndpoint_MapsSchemesForGRPCExporters(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			// The regression this guards: otel >=1.46 passes unknown schemes
			// through to the gRPC dialer verbatim, which appends :443 and fails
			// with "too many colons in address".
			name:     "grpc scheme becomes http so the exporter uses the host",
			endpoint: "grpc://otel-collector.observability.svc.cluster.local:4317",
			want:     "http://otel-collector.observability.svc.cluster.local:4317",
		},
		{
			name:     "grpcs scheme becomes https (TLS)",
			endpoint: "grpcs://collector.example.com:4317",
			want:     "https://collector.example.com:4317",
		},
		{
			name:     "http scheme is left alone",
			endpoint: "http://collector:4318",
			want:     "http://collector:4318",
		},
		{
			name:     "https scheme is left alone",
			endpoint: "https://collector:4318",
			want:     "https://collector:4318",
		},
		{
			name:     "scheme-less host:port is left alone",
			endpoint: "collector:4317",
			want:     "collector:4317",
		},
		{
			name:     "unparseable endpoint is left alone",
			endpoint: "://nonsense",
			want:     "://nonsense",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := otlpGRPCEndpoint(tt.endpoint); got != tt.want {
				t.Fatalf("otlpGRPCEndpoint(%q) = %q, want %q", tt.endpoint, got, tt.want)
			}
		})
	}
}

// scrape returns the status and body of the provider's /metrics.
func scrape(t *testing.T, p *Provider) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	p.PrometheusHandler()(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	return rec.Code, rec.Body.String()
}

func TestMetrics_ServedWithoutOTelEndpoint(t *testing.T) {
	p, err := Init(&Config{ServiceName: "test", MetricsAddr: ":3101"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(context.Background())

	counter, err := otel.Meter("test").Int64Counter("ff.test.total")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(t.Context(), 1)

	code, body := scrape(t, p)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	for _, want := range []string{"ff_test_total", "go_goroutines", "process_start_time_seconds", "promhttp_metric_handler_requests_total"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in /metrics", want)
		}
	}
}

// Each provider has metrics of its own, so a second one in the same process
// must not break the page.
func TestMetrics_ServedByEveryProvider(t *testing.T) {
	for range 2 {
		p, err := Init(&Config{ServiceName: "test", OTelEndpoint: "http://127.0.0.1:1", MetricsAddr: ":3101"})
		if err != nil {
			t.Fatal(err)
		}
		if code, body := scrape(t, p); code != http.StatusOK {
			t.Errorf("status = %d, want 200: %s", code, body)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		p.Shutdown(ctx)
	}
}

func TestOTLPHTTPEndpoint(t *testing.T) {
	for endpoint, want := range map[string]string{
		"http://collector:4318":           "http://collector:4318/v1/traces",
		"http://collector:4318/":          "http://collector:4318/v1/traces",
		"https://collector.example.com":   "https://collector.example.com/v1/traces",
		"http://collector:4318/v1/traces": "http://collector:4318/v1/traces",
		"http://collector:4318/custom":    "http://collector:4318/custom",
		"://nonsense":                     "://nonsense",
	} {
		if got := otlpHTTPEndpoint(endpoint, "/v1/traces"); got != want {
			t.Errorf("otlpHTTPEndpoint(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

// TestHTTPExporters_SendToSignalPaths checks the paths that a collector gets.
func TestHTTPExporters_SendToSignalPaths(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths[r.URL.Path] = true
	}))
	defer srv.Close()

	p, err := Init(&Config{ServiceName: "test", OTelEndpoint: srv.URL, SampleRate: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(t.Context(), "span")
	span.End()
	slog.Info("a log record")
	p.Shutdown(t.Context()) // flushes all three signals

	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		if !paths[want] {
			t.Errorf("nothing sent to %s; got %v", want, paths)
		}
	}
}

// A caller that samples its request decides for a ratio, but does not turn
// tracing back on.
func TestInit_SampledParent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	for rate, want := range map[float64]bool{0: false, 0.01: true} {
		p, err := Init(&Config{ServiceName: "test", OTelEndpoint: srv.URL, SampleRate: rate})
		if err != nil {
			t.Fatal(err)
		}
		_, span := otel.Tracer("test").Start(trace.ContextWithSpanContext(t.Context(), parent), "request")
		if got := span.IsRecording(); got != want {
			t.Errorf("sample rate %v: recording = %v, want %v", rate, got, want)
		}
		span.End()
		p.Shutdown(t.Context())
	}
}
