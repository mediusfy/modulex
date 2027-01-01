package backoff

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSleep(t *testing.T) {
	tests := []struct {
		name      string
		cancelCtx bool
		delay     time.Duration
		want      bool
	}{
		{name: "completes when duration elapses", delay: time.Millisecond, want: true},
		{name: "non-positive duration returns true on live context", delay: 0, want: true},
		{name: "cancelled context returns false", cancelCtx: true, delay: time.Second, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelCtx {
				cancel()
			}
			assert.Equal(t, tt.want, Sleep(ctx, tt.delay))
		})
	}
}

func TestExp(t *testing.T) {
	tests := []struct {
		name    string
		base    time.Duration
		max     time.Duration
		attempt int
		want    time.Duration
	}{
		{name: "first attempt returns base", base: 10 * time.Millisecond, max: 100 * time.Millisecond, attempt: 1, want: 10 * time.Millisecond},
		{name: "second attempt doubles", base: 10 * time.Millisecond, max: 100 * time.Millisecond, attempt: 2, want: 20 * time.Millisecond},
		{name: "caps at maxDelay", base: 10 * time.Millisecond, max: 50 * time.Millisecond, attempt: 5, want: 50 * time.Millisecond},
		{name: "overflow-safe near max", base: 60 * time.Millisecond, max: 100 * time.Millisecond, attempt: 3, want: 100 * time.Millisecond},
		{name: "non-positive base returns early", base: 0, max: 100 * time.Millisecond, attempt: 1000, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Exp(tt.base, tt.max, tt.attempt))
		})
	}
}
