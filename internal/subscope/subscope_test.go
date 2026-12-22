package subscope

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"
)

func TestWarnIfBounded(t *testing.T) {
	bounded, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tests := []struct {
		name     string
		ctx      context.Context
		wantWarn bool
	}{
		{name: "no deadline", ctx: context.Background()},
		{name: "deadline", ctx: bounded, wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			WarnIfBounded(tt.ctx, slog.New(slog.NewTextHandler(&buf, nil)), slog.String("topic", "t"))
			if got := bytes.Contains(buf.Bytes(), []byte("has a deadline")); got != tt.wantWarn {
				t.Fatalf("warned = %v, want %v; log: %s", got, tt.wantWarn, buf.String())
			}
		})
	}
}

func TestNoteStopped(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name     string
		ctx      context.Context
		wantWarn bool
	}{
		{name: "parent still live", ctx: context.Background()},
		{name: "parent ended", ctx: ended, wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			NoteStopped(tt.ctx, slog.New(slog.NewTextHandler(&buf, nil)), slog.String("topic", "t"))
			if got := bytes.Contains(buf.Bytes(), []byte("subscription stopped")); got != tt.wantWarn {
				t.Fatalf("warned = %v, want %v; log: %s", got, tt.wantWarn, buf.String())
			}
		})
	}
}
