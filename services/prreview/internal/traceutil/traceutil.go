// Package traceutil provides nil-safe span helpers around modulex.Tracer.
package traceutil

import (
	"context"

	"github.com/mediusfy/modulex"
)

type noopSpan struct{}

// End is intentionally empty; a no-op span has nothing to finalize.
func (noopSpan) End() {
	// no-op: nil or missing span has nothing to finalize.
}

// RecordError is intentionally empty; a no-op span discards recorded errors.
func (noopSpan) RecordError(error) {
	// no-op: nil or missing span discards recorded errors.
}

// SetAttributes is intentionally empty; a no-op span discards attributes.
func (noopSpan) SetAttributes(map[string]any) {
	// no-op: nil or missing span discards attributes.
}

// Start starts a span using tracer when non-nil, returning a non-nil Span so
// callers can always defer span.End() safely.
func Start(ctx context.Context, tracer modulex.Tracer, name string, attrs map[string]any) (context.Context, modulex.Span) {
	if tracer == nil {
		return ctx, noopSpan{}
	}
	ctx, span := tracer.Start(ctx, name, attrs)
	if span == nil {
		return ctx, noopSpan{}
	}
	return ctx, span
}

// RecordError attaches err to span when both are non-nil.
func RecordError(span modulex.Span, err error) {
	if span != nil && err != nil {
		span.RecordError(err)
	}
}
