package traceutil

import (
	"context"
	"errors"
	"testing"

	"github.com/mediusfy/modulex"
)

type recordingSpan struct {
	name  string
	attrs map[string]any
	errs  []error
	ended bool
}

func (s *recordingSpan) End() { s.ended = true }
func (s *recordingSpan) RecordError(err error) {
	if err != nil {
		s.errs = append(s.errs, err)
	}
}
func (s *recordingSpan) SetAttributes(attrs map[string]any) {
	for k, v := range attrs {
		s.attrs[k] = v
	}
}

type recordingTracer struct {
	spans []*recordingSpan
}

func (t *recordingTracer) Start(ctx context.Context, name string, attrs map[string]any) (context.Context, modulex.Span) {
	cp := make(map[string]any, len(attrs))
	for k, v := range attrs {
		cp[k] = v
	}
	s := &recordingSpan{name: name, attrs: cp}
	t.spans = append(t.spans, s)
	return ctx, s
}

func (t *recordingTracer) SpanContextFromContext(context.Context) modulex.SpanContext { return nil }
func (t *recordingTracer) ContextWithSpanContext(ctx context.Context, _ modulex.SpanContext) context.Context {
	return ctx
}

func TestStartNilTracer(t *testing.T) {
	ctx := context.Background()
	gotCtx, span := Start(ctx, nil, "op", map[string]any{"k": "v"})
	if gotCtx != ctx {
		t.Fatal("expected original context when tracer is nil")
	}
	span.SetAttributes(map[string]any{"a": 1})
	RecordError(span, errors.New("boom"))
	span.End()
}

func TestStartAndRecordError(t *testing.T) {
	tracer := &recordingTracer{}
	_, span := Start(context.Background(), tracer, "worker.Handle", map[string]any{"owner": "mediusfy"})
	wantErr := errors.New("boom")
	RecordError(span, nil)
	RecordError(span, wantErr)
	span.End()

	if len(tracer.spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(tracer.spans))
	}
	got := tracer.spans[0]
	if got.name != "worker.Handle" || got.attrs["owner"] != "mediusfy" {
		t.Fatalf("unexpected span metadata: %+v", got)
	}
	if !got.ended {
		t.Fatal("expected span to be ended")
	}
	if len(got.errs) != 1 || !errors.Is(got.errs[0], wantErr) {
		t.Fatalf("got errs %v, want [%v]", got.errs, wantErr)
	}
}
