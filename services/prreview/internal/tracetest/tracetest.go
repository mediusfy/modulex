// Package tracetest provides an in-memory modulex.Tracer test double for services/prreview tests.
package tracetest

import (
	"context"
	"testing"

	"github.com/mediusfy/modulex"
)

// Span records span lifecycle calls made through modulex.Span.
type Span struct {
	Name  string
	Attrs map[string]any
	Errs  []error
	Ended bool
}

// End marks the span as ended.
func (s *Span) End() { s.Ended = true }

// RecordError records non-nil errors on the span.
func (s *Span) RecordError(err error) {
	if err != nil {
		s.Errs = append(s.Errs, err)
	}
}

// SetAttributes merges attrs into the span's recorded attributes.
func (s *Span) SetAttributes(attrs map[string]any) {
	for k, v := range attrs {
		s.Attrs[k] = v
	}
}

// Tracer is a recording modulex.Tracer for unit tests.
type Tracer struct {
	Spans []*Span
}

// Start records a new Span and returns it alongside ctx.
func (t *Tracer) Start(ctx context.Context, name string, attrs map[string]any) (context.Context, modulex.Span) {
	cp := make(map[string]any, len(attrs))
	for k, v := range attrs {
		cp[k] = v
	}
	s := &Span{Name: name, Attrs: cp}
	t.Spans = append(t.Spans, s)
	return ctx, s
}

// SpanContextFromContext returns nil in this test double.
func (t *Tracer) SpanContextFromContext(context.Context) modulex.SpanContext { return nil }

// ContextWithSpanContext returns ctx unchanged in this test double.
func (t *Tracer) ContextWithSpanContext(ctx context.Context, _ modulex.SpanContext) context.Context {
	return ctx
}

// AssertSpan verifies a recorded span's name, ended state, error count, and expected attributes.
func AssertSpan(t *testing.T, sp *Span, wantName string, wantErrs int, wantAttrs map[string]any) {
	t.Helper()
	if sp.Name != wantName {
		t.Errorf("span.Name = %q, want %q", sp.Name, wantName)
	}
	if !sp.Ended {
		t.Errorf("span %q was not ended", sp.Name)
	}
	if len(sp.Errs) != wantErrs {
		t.Errorf("span %q recorded %d errors (%v), want %d", sp.Name, len(sp.Errs), sp.Errs, wantErrs)
	}
	for k, want := range wantAttrs {
		if got := sp.Attrs[k]; got != want {
			t.Errorf("span %q attr[%q] = %v, want %v", sp.Name, k, got, want)
		}
	}
}
