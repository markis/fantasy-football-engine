package telemetry

import (
	"context"
	"testing"
	"time"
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
