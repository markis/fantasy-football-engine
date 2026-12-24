package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const protocolGRPC = "grpc"

type Config struct {
	ServiceName  string
	OTelEndpoint string
	Protocol     string // "http" (default) or "grpc"
	MetricsAddr  string
	Env          string
	SampleRate   float64
}

type Provider struct {
	otel           bool
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	loggerProvider *sdklog.LoggerProvider
	promRegistry   *promclient.Registry
	shutdownFns    []func(ctx context.Context) error
}

func Init(cfg *Config) (*Provider, error) {
	res, err := resource.New(context.Background(),
		resource.WithAttributes(
			semconv.ServiceName(cfg.ServiceName),
			semconv.ServiceVersion("0.1.0"),
			attribute.String("deployment.environment", cfg.Env),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry resource: %w", err)
	}

	if cfg.OTelEndpoint == "" {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: logLevel,
		})))
		p := &Provider{otel: false}
		if cfg.MetricsAddr != "" {
			p.initMetrics(res, nil)
		}
		slog.Info("OTel export disabled — no OTel endpoint configured", "metricsAddr", cfg.MetricsAddr)
		return p, nil
	}

	traceExporter, err := newTraceExporter(cfg.Protocol, cfg.OTelEndpoint)
	if err != nil {
		slog.Warn("telemetry: trace exporter init failed — traces disabled", "err", err)
	}
	metricExporter, err := newMetricExporter(cfg.Protocol, cfg.OTelEndpoint)
	if err != nil {
		slog.Warn("telemetry: metric exporter init failed — OTLP metrics disabled", "err", err)
	}
	logExporter, err := newLogExporter(cfg.Protocol, cfg.OTelEndpoint)
	if err != nil {
		slog.Warn("telemetry: log exporter init failed — OTel logs disabled", "err", err)
	}

	p := &Provider{otel: true}

	if traceExporter != nil {
		// A parent-based sampler also records a request whose caller samples it,
		// whatever the ratio is, so it can't be used to record nothing.
		sampler := sdktrace.NeverSample()
		if cfg.SampleRate > 0 {
			sampler = sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRate))
		}
		tp := sdktrace.NewTracerProvider(
			sdktrace.WithBatcher(traceExporter),
			sdktrace.WithResource(res),
			sdktrace.WithSampler(sampler),
		)
		otel.SetTracerProvider(tp)
		p.tracerProvider = tp
		p.shutdownFns = append(p.shutdownFns, tp.Shutdown)
	}

	p.initMetrics(res, metricExporter)

	if logExporter != nil {
		lp := sdklog.NewLoggerProvider(
			sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
			sdklog.WithResource(res),
		)
		otel.SetLoggerProvider(lp)
		p.loggerProvider = lp
		p.shutdownFns = append(p.shutdownFns, lp.Shutdown)
	}

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	installSlogHandler(cfg.ServiceName)
	slog.Info("telemetry initialized", "service", cfg.ServiceName, "endpoint", cfg.OTelEndpoint, "metricsAddr", cfg.MetricsAddr)
	return p, nil
}

// initMetrics sets up the metrics: always for Prometheus to scrape, and for
// OTLP too unless metricExporter is nil.
func (p *Provider) initMetrics(res *resource.Resource, metricExporter sdkmetric.Exporter) {
	opts := []sdkmetric.Option{sdkmetric.WithResource(res)}
	if metricExporter != nil {
		opts = append(opts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter)))
	}

	// A registry of its own, with what the default one has: two providers in one
	// process, as in tests, would break the default one with duplicate metrics.
	registry := promclient.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	promExp, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		slog.Warn("telemetry: prometheus exporter init failed — /metrics disabled", "err", err)
	} else {
		opts = append(opts, sdkmetric.WithReader(promExp))
		p.promRegistry = registry
	}

	mp := sdkmetric.NewMeterProvider(opts...)
	otel.SetMeterProvider(mp)
	p.meterProvider = mp
	p.shutdownFns = append(p.shutdownFns, mp.Shutdown)
}

func (p *Provider) otelEnabled() bool {
	return p.otel
}

func (p *Provider) Shutdown(ctx context.Context) {
	for _, fn := range slices.Backward(p.shutdownFns) {
		if err := fn(ctx); err != nil {
			slog.Warn("telemetry shutdown error", "err", err)
		}
	}
	p.shutdownFns = nil
}

func (p *Provider) PrometheusHandler() http.HandlerFunc {
	if p.promRegistry == nil {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	handler := promhttp.HandlerFor(p.promRegistry, promhttp.HandlerOpts{})
	return promhttp.InstrumentMetricHandler(p.promRegistry, handler).ServeHTTP
}

// otlpGRPCEndpoint rewrites an OTLP-style gRPC endpoint URL into the form the
// OTLP gRPC exporters understand.
//
// Since otel v1.46 the gRPC exporters interpret WithEndpointURL themselves:
// only the http, https and scheme-less forms are reduced to a host:port target,
// while any other scheme is handed to the gRPC dialer verbatim. A "grpc://"
// endpoint therefore reaches the dialer intact, gets its port defaulted, and
// fails with "too many colons in address". Map grpc/grpcs onto http/https — the
// exporters derive transport security from the scheme (https → TLS) and ignore
// the path for gRPC.
func otlpGRPCEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint
	}

	switch strings.ToLower(u.Scheme) {
	case "grpc":
		u.Scheme = "http"
	case "grpcs":
		u.Scheme = "https"
	}

	return u.String()
}

// Paths that a collector takes each signal on over HTTP.
const (
	otlpTracesPath  = "/v1/traces"
	otlpMetricsPath = "/v1/metrics"
	otlpLogsPath    = "/v1/logs"
)

// otlpHTTPEndpoint returns the URL that one signal is sent to: a collector's
// base URL gets the signal's path. Without it the exporters would send to "/",
// which a collector answers with a 404. An endpoint with a path is left alone.
func otlpHTTPEndpoint(endpoint, signalPath string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return endpoint
	}
	u.Path = signalPath
	return u.String()
}

func newTraceExporter(protocol, endpoint string) (sdktrace.SpanExporter, error) {
	if protocol == protocolGRPC {
		exp, err := otlptracegrpc.New(context.Background(), otlptracegrpc.WithEndpointURL(otlpGRPCEndpoint(endpoint)))
		if err != nil {
			return nil, fmt.Errorf("trace grpc exporter: %w", err)
		}
		return exp, nil
	}
	exp, err := otlptracehttp.New(context.Background(), otlptracehttp.WithEndpointURL(otlpHTTPEndpoint(endpoint, otlpTracesPath)))
	if err != nil {
		return nil, fmt.Errorf("trace http exporter: %w", err)
	}
	return exp, nil
}

func newMetricExporter(protocol, endpoint string) (sdkmetric.Exporter, error) {
	if protocol == protocolGRPC {
		exp, err := otlpmetricgrpc.New(context.Background(), otlpmetricgrpc.WithEndpointURL(otlpGRPCEndpoint(endpoint)))
		if err != nil {
			return nil, fmt.Errorf("metric grpc exporter: %w", err)
		}
		return exp, nil
	}
	exp, err := otlpmetrichttp.New(context.Background(), otlpmetrichttp.WithEndpointURL(otlpHTTPEndpoint(endpoint, otlpMetricsPath)))
	if err != nil {
		return nil, fmt.Errorf("metric http exporter: %w", err)
	}
	return exp, nil
}

func newLogExporter(protocol, endpoint string) (sdklog.Exporter, error) {
	if protocol == protocolGRPC {
		exp, err := otlploggrpc.New(context.Background(), otlploggrpc.WithEndpointURL(otlpGRPCEndpoint(endpoint)))
		if err != nil {
			return nil, fmt.Errorf("log grpc exporter: %w", err)
		}
		return exp, nil
	}
	exp, err := otlploghttp.New(context.Background(), otlploghttp.WithEndpointURL(otlpHTTPEndpoint(endpoint, otlpLogsPath)))
	if err != nil {
		return nil, fmt.Errorf("log http exporter: %w", err)
	}
	return exp, nil
}
