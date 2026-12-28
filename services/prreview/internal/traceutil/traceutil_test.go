package traceutil

import (
	"context"
	"errors"
	"testing"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/services/prreview/internal/tracetest"
)

type nilSpanTracer struct{}

func (nilSpanTracer) Start(ctx context.Context, _ string, _ map[string]any) (context.Context, modulex.Span) {
	return ctx, nil
}
func (nilSpanTracer) SpanContextFromContext(context.Context) modulex.SpanContext { return nil }
func (nilSpanTracer) ContextWithSpanContext(ctx context.Context, _ modulex.SpanContext) context.Context {
	return ctx
}

func TestStartNilAndNilSpanTracer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tracer modulex.Tracer
	}{
		{name: "nil tracer", tracer: nil},
		{name: "tracer returning nil span", tracer: nilSpanTracer{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gotCtx, span := Start(ctx, tc.tracer, "op", map[string]any{"k": "v"})
			if gotCtx != ctx {
				t.Fatal("expected original context")
			}
			span.SetAttributes(map[string]any{"a": 1})
			RecordError(span, errors.New("boom"))
			span.End()
		})
	}
}

func TestStartAndRecordError(t *testing.T) {
	tracer := &tracetest.Tracer{}
	_, span := Start(context.Background(), tracer, "worker.Handle", map[string]any{"owner": "mediusfy"})
	wantErr := errors.New("boom")
	RecordError(span, nil)
	RecordError(span, wantErr)
	span.End()

	if len(tracer.Spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(tracer.Spans))
	}
	got := tracer.Spans[0]
	tracetest.AssertSpan(t, got, "worker.Handle", 1, map[string]any{"owner": "mediusfy"})
	if !errors.Is(got.Errs[0], wantErr) {
		t.Fatalf("got errs %v, want [%v]", got.Errs, wantErr)
	}
}
