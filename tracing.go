package modulex

import "context"

// Tracer abstracts span creation so the core package does not depend on a
// concrete OpenTelemetry implementation. A nil Tracer defaults to a no-op
// implementation.
type Tracer interface {
	// Start creates a new span and returns a context that carries it.
	Start(ctx context.Context, spanName string, attrs map[string]any) (context.Context, Span)
	// SpanContextFromContext extracts the current span context from ctx.
	SpanContextFromContext(ctx context.Context) SpanContext
	// ContextWithSpanContext returns a new context carrying the provided span
	// context. It is used to propagate trace ancestry to manager-owned task
	// goroutines that run on a different base context.
	ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context
}

// SpanContext is an opaque span context used for trace propagation.
type SpanContext interface {
	IsValid() bool
	TraceID() string
	SpanID() string
}

// Span is a minimal lifecycle span created by a Tracer.
type Span interface {
	// End completes the span.
	End()
	// RecordError attaches an error to the span.
	RecordError(err error)
	// SetAttributes attaches key-value pairs to the span.
	SetAttributes(attrs map[string]any)
}

type noopSpanContext struct{}

func (noopSpanContext) IsValid() bool   { return false }
func (noopSpanContext) TraceID() string { return "" }
func (noopSpanContext) SpanID() string  { return "" }

type noopSpan struct{}

// End is intentionally empty; a no-op span has nothing to finalize.
func (noopSpan) End() {
	// Nothing to finalize.
}

// RecordError is intentionally empty; a no-op span discards recorded errors.
func (noopSpan) RecordError(err error) {
	// Recorded errors are discarded.
}

// SetAttributes is intentionally empty; a no-op span discards attributes.
func (noopSpan) SetAttributes(attrs map[string]any) {
	// Attributes are discarded.
}

type noopTracer struct{}

func (noopTracer) Start(ctx context.Context, spanName string, attrs map[string]any) (context.Context, Span) {
	return ctx, noopSpan{}
}

func (noopTracer) SpanContextFromContext(ctx context.Context) SpanContext {
	return noopSpanContext{}
}

func (noopTracer) ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context {
	return ctx
}
