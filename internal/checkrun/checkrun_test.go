package checkrun

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type typedNilErr struct{ msg string }

func (e *typedNilErr) Error() string { return e.msg }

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
				assert.Equal(t, "boom", results["fail"].ErrMsg)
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
		{
			name: "typed-nil error panicking in Error() is recovered",
			checks: map[string]func(context.Context) error{
				"typed-nil": func(context.Context) error {
					var e *typedNilErr
					return e
				},
			},
			timeout: time.Second,
			wantOK:  false,
			validate: func(t *testing.T, results map[string]Result) {
				t.Helper()
				assert.True(t, results["typed-nil"].Panicked)
				assert.False(t, results["typed-nil"].Passed())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, ok := (&Runner{}).Run(context.Background(), tt.checks, tt.timeout)
			assert.Equal(t, tt.wantOK, ok)
			if tt.validate != nil {
				tt.validate(t, results)
			}
		})
	}
}

// A check that ignores its context must not hold the whole run open past
// the timeout, and must be reported as failed rather than passing late.
func TestRun_ReturnsAtTimeoutWhenCheckIgnoresContext(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	checks := map[string]func(context.Context) error{
		"stuck": func(context.Context) error { <-release; return nil },
		"ok":    func(context.Context) error { return nil },
	}

	start := time.Now()
	results, ok := (&Runner{}).Run(context.Background(), checks, 50*time.Millisecond)
	elapsed := time.Since(start)

	assert.False(t, ok)
	assert.Less(t, elapsed, time.Second, "Run waited for a check that ignores its context")
	assert.ErrorIs(t, results["stuck"].Err, context.DeadlineExceeded)
	assert.True(t, results["ok"].Passed())
}

// A check that ignores its context must not pile up goroutines: while one
// run is stuck, later probes of that check wait on it instead of starting
// another, and once it returns the next probe runs the check afresh.
func TestRunner_DoesNotStackStuckRuns(t *testing.T) {
	var (
		calls   atomic.Int32
		release = make(chan struct{})
	)
	checks := map[string]func(context.Context) error{
		"stuck": func(context.Context) error {
			if calls.Add(1) == 1 {
				<-release // ignores ctx
			}
			return nil
		},
	}
	var r Runner

	for range 5 {
		results, ok := r.Run(context.Background(), checks, 20*time.Millisecond)
		require.False(t, ok)
		require.Error(t, results["stuck"].Err)
	}
	assert.Equal(t, int32(1), calls.Load(), "a stuck check must not be started again while it is still running")

	// A probe that joins the stuck run gets its result once it finishes.
	joined := make(chan struct{}, 1)
	r.onJoin = func() { joined <- struct{}{} }
	type outcome struct {
		results map[string]Result
		ok      bool
	}
	done := make(chan outcome, 1)
	go func() {
		results, ok := r.Run(context.Background(), checks, 5*time.Second)
		done <- outcome{results, ok}
	}()
	<-joined
	close(release)
	out := <-done
	require.True(t, out.ok, "result: %+v", out.results["stuck"])
	assert.Equal(t, int32(1), calls.Load())
	r.onJoin = nil

	// With nothing stuck, the check runs again.
	_, ok := r.Run(context.Background(), checks, time.Second)
	require.True(t, ok)
	assert.Equal(t, int32(2), calls.Load())
}

// panickyIsErr is an error whose Is method panics.
type panickyIsErr struct{}

func (panickyIsErr) Error() string { return "boom" }
func (panickyIsErr) Is(error) bool { panic("is exploded") }
func (panickyIsErr) Unwrap() error { return nil }

func TestRun_ClassifiesErrorsInsideRecovery(t *testing.T) {
	var r Runner
	res, _ := r.Run(context.Background(), map[string]func(context.Context) error{
		"panicky":  func(context.Context) error { return panickyIsErr{} },
		"canceled": func(context.Context) error { return fmt.Errorf("wrapped: %w", context.Canceled) },
		"plain":    func(context.Context) error { return errors.New("plain") },
	}, time.Second)

	assert.True(t, res["panicky"].Panicked, "a panic in the error's Is method must be recovered")
	assert.True(t, res["canceled"].ContextErr)
	assert.False(t, res["plain"].ContextErr)
}

func TestRun_WaitedIsPerCheck(t *testing.T) {
	var r Runner
	res, _ := r.Run(context.Background(), map[string]func(context.Context) error{
		"fast": func(context.Context) error { return nil },
		"slow": func(context.Context) error { time.Sleep(150 * time.Millisecond); return nil },
	}, time.Second)

	assert.GreaterOrEqual(t, res["slow"].Waited, 150*time.Millisecond)
	assert.Less(t, res["fast"].Waited, 75*time.Millisecond, "a fast check must not report the batch duration")
}
