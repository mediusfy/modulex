package modulex_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestManagerGo_TaskFailuresAreReportedAsTheyHappen(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		fn       func(ctx context.Context) error
		stop     bool // stop the manager while the task runs
		wantHook bool
		wantLog  string
	}{
		{name: "returned error", fn: func(context.Context) error { return boom }, wantHook: true, wantLog: "background task failed"},
		{name: "panic", fn: func(context.Context) error { panic("kaboom") }, wantHook: true, wantLog: "recovered from background task panic"},
		{name: "cancelled at shutdown", fn: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, stop: true},
		{name: "success", fn: func(context.Context) error { return nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			var (
				mu     sync.Mutex
				hooked []string
			)
			m, err := modulex.NewManager(
				modulex.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
				modulex.WithTaskErrorHandler(func(_ context.Context, name string, err error) {
					mu.Lock()
					hooked = append(hooked, fmt.Sprintf("%s: %v", name, err))
					mu.Unlock()
				}),
			)
			require.NoError(t, err)

			h, err := m.Go(context.Background(), "worker", tt.fn)
			require.NoError(t, err)
			if tt.stop {
				// StopModules still reports the task's own return value;
				// only the hook and the failure log skip it.
				_ = m.StopModules(context.Background())
			}
			_ = h.Wait()
			// The hook runs just after the handle finishes.
			time.Sleep(50 * time.Millisecond)

			mu.Lock()
			defer mu.Unlock()
			if tt.wantHook {
				require.Len(t, hooked, 1)
				assert.Contains(t, hooked[0], "worker")
			} else {
				assert.Empty(t, hooked)
				assert.NotContains(t, logs.String(), "background task failed")
			}
			if tt.wantLog != "" {
				assert.Contains(t, logs.String(), tt.wantLog)
			}
		})
	}
}

func TestManagerGo_StoredTaskErrorsAreCapped(t *testing.T) {
	m, err := modulex.NewManager(modulex.WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)

	const failures = 250
	for i := range failures {
		h, err := m.Go(context.Background(), "flaky", func(context.Context) error { return fmt.Errorf("failure %d", i) })
		require.NoError(t, err)
		require.Error(t, h.Wait())
		// The task leaves the registry just before Wait returns; retry the
		// name until it is free.
		require.Eventually(t, func() bool { return !hasTask(m, "flaky") }, time.Second, time.Millisecond)
	}

	stopErr := m.StopModules(context.Background())
	require.Error(t, stopErr)
	var joined interface{ Unwrap() []error }
	require.ErrorAs(t, stopErr, &joined)
	assert.Contains(t, stopErr.Error(), "150 more task errors were not kept")
}

func hasTask(m *modulex.Manager, name string) bool {
	for _, task := range m.Diagnostics().Tasks {
		if task.Name == name {
			return true
		}
	}
	return false
}
