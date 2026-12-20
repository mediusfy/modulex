package checkrun

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name     string
		checks   map[string]func(context.Context) error
		timeout  time.Duration
		wantOK   bool
		validate func(t *testing.T, results map[string]Result)
	}{
		{
			name:   "empty checks returns healthy",
			checks: map[string]func(context.Context) error{},
			wantOK: true,
		},
		{
			name: "passing, failing, nil, and panicking checks",
			checks: map[string]func(context.Context) error{
				"ok":    func(context.Context) error { return nil },
				"fail":  func(context.Context) error { return errors.New("boom") },
				"nil":   nil,
				"panic": func(context.Context) error { panic("kaboom") },
			},
			timeout: time.Second,
			wantOK:  false,
			validate: func(t *testing.T, results map[string]Result) {
				t.Helper()
				assert.True(t, results["ok"].Passed())
				assert.False(t, results["fail"].Passed())
				assert.EqualError(t, results["fail"].Err, "boom")
				assert.True(t, results["nil"].NilCheck)
				assert.False(t, results["nil"].Passed())
				assert.True(t, results["panic"].Panicked)
				assert.Equal(t, "kaboom", results["panic"].Panic)
				assert.False(t, results["panic"].Passed())
			},
		},
		{
			name: "per-check timeout cancels slow check",
			checks: map[string]func(context.Context) error{
				"slow": func(ctx context.Context) error {
					<-ctx.Done()
					return ctx.Err()
				},
			},
			timeout: 15 * time.Millisecond,
			wantOK:  false,
			validate: func(t *testing.T, results map[string]Result) {
				t.Helper()
				require.Contains(t, results, "slow")
				assert.ErrorIs(t, results["slow"].Err, context.DeadlineExceeded)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, ok := Run(context.Background(), tt.checks, tt.timeout)
			assert.Equal(t, tt.wantOK, ok)
			if tt.validate != nil {
				tt.validate(t, results)
			}
		})
	}
}
