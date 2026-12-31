package otel

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"

	"github.com/mediusfy/modulex/apperrors"
)

// Provider configuration and setup errors.
const (
	// ErrUnsupportedProtocol is returned for an OTLP exporter protocol other
	// than "grpc" or "http".
	ErrUnsupportedProtocol apperrors.Error = "unsupported OTLP exporter protocol"
	// ErrResourceBuild is returned when constructing the OpenTelemetry resource fails.
	ErrResourceBuild apperrors.Error = "otel: failed to build resource"
	// ErrExporterBuild is returned when constructing an OTLP exporter fails.
	ErrExporterBuild apperrors.Error = "otel: failed to build exporter"
	// ErrInvalidEnvConfig is returned when an OpenTelemetry environment variable is malformed.
	ErrInvalidEnvConfig apperrors.Error = "otel: invalid environment configuration"
)

const (
	envExporterProtocol = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envExporterEndpoint = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envInsecure         = "OTEL_EXPORTER_OTLP_INSECURE"
	envSampleRatio      = "OTEL_TRACES_SAMPLER_ARG"

	defaultExporterProtocol = "grpc"
	defaultSampleRatio      = 1.0
)

type providerConfig struct {
	protocol      string
	endpoint      string
	insecure      *bool // Use pointer to distinguish set vs unset
	sampleRatio   float64
	resourceAttrs []attribute.KeyValue
	spanProcessor sdktrace.SpanProcessor
}

// ProviderOption configures NewProviderFromEnv.
type ProviderOption func(*providerConfig)

func WithExporterProtocol(protocol string) ProviderOption {
	return func(c *providerConfig) {
		c.protocol = protocol
	}
}

func WithExporterEndpoint(endpoint string) ProviderOption {
	return func(c *providerConfig) {
		c.endpoint = endpoint
	}
}

// WithInsecure explicitly forces enabling or disabling TLS on the exporter.
func WithInsecure(insecure bool) ProviderOption {
	return func(c *providerConfig) {
		c.insecure = &insecure
	}
}

func WithSampleRatio(ratio float64) ProviderOption {
	return func(c *providerConfig) {
		c.sampleRatio = ratio
	}
}

func WithResourceAttributes(attrs ...attribute.KeyValue) ProviderOption {
	return func(c *providerConfig) {
		c.resourceAttrs = append(c.resourceAttrs, attrs...)
	}
}

func WithSpanProcessor(sp sdktrace.SpanProcessor) ProviderOption {
	return func(c *providerConfig) {
		c.spanProcessor = sp
	}
}

func NewProviderFromEnv(serviceName string, opts ...ProviderOption) (*sdktrace.TracerProvider, func(context.Context) error, error) {
	sampleRatio, err := envFloatOrDefault(envSampleRatio, defaultSampleRatio)
	if err != nil {
		return nil, nil, err
	}

	cfg := providerConfig{
		protocol:    envOrDefault(envExporterProtocol, defaultExporterProtocol),
		endpoint:    os.Getenv(envExporterEndpoint),
		sampleRatio: sampleRatio,
	}

	if val := os.Getenv(envInsecure); val != "" {
		isInsecure := strings.EqualFold(val, "true") || val == "1"
		cfg.insecure = &isInsecure
	}

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		append([]attribute.KeyValue{semconv.ServiceName(serviceName)}, cfg.resourceAttrs...)...,
	))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrResourceBuild, err)
	}

	exporter, err := newExporter(&cfg)
	if err != nil {
		return nil, nil, err
	}

	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.sampleRatio))),
	}
	if exporter != nil {
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exporter))
	}
	if cfg.spanProcessor != nil {
		tpOpts = append(tpOpts, sdktrace.WithSpanProcessor(cfg.spanProcessor))
	}

	tp := sdktrace.NewTracerProvider(tpOpts...)
	return tp, tp.Shutdown, nil
}

func newExporter(cfg *providerConfig) (sdktrace.SpanExporter, error) {
	endpoint, path, isHTTP := sanitizeEndpoint(cfg.endpoint)
	insecure := resolveInsecure(cfg, endpoint, isHTTP)

	switch strings.ToLower(cfg.protocol) {
	case "none":
		return nil, nil
	case "http", "http/protobuf":
		return newHTTPExporter(endpoint, path, insecure)
	case "grpc", "":
		return newGRPCExporter(endpoint, insecure)
	default:
		return nil, fmt.Errorf("otel: %w %q", ErrUnsupportedProtocol, cfg.protocol)
	}
}

// resolveInsecure determines whether the exporter should use an insecure
// transport:
//  1. Explicit config choice (WithInsecure option or OTEL_EXPORTER_OTLP_INSECURE)
//  2. OR scheme was explicitly "http://"
//  3. Default to insecure for standard localhost/127.0.0.1 loopback testing
//     endpoints if unspecified
func resolveInsecure(cfg *providerConfig, endpoint string, isHTTP bool) bool {
	if cfg.insecure != nil {
		return *cfg.insecure
	}
	return isHTTP || isLoopbackHost(endpoint)
}

func newHTTPExporter(endpoint, path string, insecure bool) (sdktrace.SpanExporter, error) {
	httpOpts := []otlptracehttp.Option{}
	if endpoint != "" {
		httpOpts = append(httpOpts, otlptracehttp.WithEndpoint(endpoint))
	}
	if path != "" {
		httpOpts = append(httpOpts, otlptracehttp.WithURLPath(path))
	}
	if insecure {
		httpOpts = append(httpOpts, otlptracehttp.WithInsecure())
	}
	exporter, err := otlptracehttp.New(context.Background(), httpOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w (OTLP HTTP): %w", ErrExporterBuild, err)
	}
	return exporter, nil
}

func newGRPCExporter(endpoint string, insecure bool) (sdktrace.SpanExporter, error) {
	grpcOpts := []otlptracegrpc.Option{}
	if endpoint != "" {
		grpcOpts = append(grpcOpts, otlptracegrpc.WithEndpoint(endpoint))
	}
	if insecure {
		grpcOpts = append(grpcOpts, otlptracegrpc.WithInsecure())
	}
	exporter, err := otlptracegrpc.New(context.Background(), grpcOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w (OTLP gRPC): %w", ErrExporterBuild, err)
	}
	return exporter, nil
}

// sanitizeEndpoint splits a configured OTLP endpoint into the bare
// host[:port] (hostPort) the gRPC/HTTP exporters expect for
// WithEndpoint, and any URL path component (path), so that an endpoint
// like "http://host:4318/v1" does not end up passed whole as the host
// (which otlptracehttp would otherwise try to resolve literally,
// including the "/v1" suffix, and fail). isHTTP reports whether the
// endpoint explicitly used the "http://" scheme.
func sanitizeEndpoint(endpoint string) (hostPort string, path string, isHTTP bool) {
	if endpoint == "" {
		return "", "", false
	}
	if after, ok := strings.CutPrefix(endpoint, "http://"); ok {
		host, p := splitHostPath(after)
		return host, p, true
	}
	if after, ok := strings.CutPrefix(endpoint, "https://"); ok {
		host, p := splitHostPath(after)
		return host, p, false
	}
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		return u.Host, u.Path, u.Scheme == "http"
	}
	return endpoint, "", false
}

// splitHostPath splits a "host[:port][/path...]" string (with no scheme) into
// its host[:port] and path components; path is empty if s has no "/".
func splitHostPath(s string) (host string, path string) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

func isLoopbackHost(endpoint string) bool {
	host := endpoint
	// net.SplitHostPort strips IPv6 brackets (e.g. "[::1]:4317" -> "::1"),
	// unlike a plain last-colon split, which would leave the host as
	// "[::1]" and never match the bare "::1" literal below.
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		host = h
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envFloatOrDefault(key string, fallback float64) (float64, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: value %q for %s: %w", ErrInvalidEnvConfig, v, key, err)
	}
	return f, nil
}
