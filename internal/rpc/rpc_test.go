package rpc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubChecker struct {
	live  map[string]func(context.Context) error
	ready map[string]func(context.Context) error
}

func (s stubChecker) HealthChecks() map[string]func(context.Context) error    { return s.live }
func (s stubChecker) ReadinessChecks() map[string]func(context.Context) error { return s.ready }

func TestHealthRouter(t *testing.T) {
	t.Run("nil checker is healthy for live and readiness", func(t *testing.T) {
		var r HealthRouter
		for _, svc := range []string{"", ReadinessService} {
			healthy, known := r.Evaluate(t.Context(), svc, time.Second)
			assert.True(t, known)
			assert.True(t, healthy)
		}
		healthy, known := r.Evaluate(t.Context(), "other", time.Second)
		assert.False(t, known)
		assert.False(t, healthy)
	})

	t.Run("routes liveness and readiness separately", func(t *testing.T) {
		r := HealthRouter{
			Checker: stubChecker{
				live:  map[string]func(context.Context) error{"db": func(context.Context) error { return nil }},
				ready: map[string]func(context.Context) error{"db": func(context.Context) error { return errors.New("warming") }},
			},
		}
		healthy, known := r.Evaluate(t.Context(), "", 0)
		assert.True(t, known)
		assert.True(t, healthy)

		healthy, known = r.Evaluate(t.Context(), ReadinessService, time.Second)
		assert.True(t, known)
		assert.False(t, healthy)
	})
}

func TestNormalizeDuration(t *testing.T) {
	assert.Equal(t, DefaultWatchInterval, NormalizeDuration(0, DefaultWatchInterval))
	assert.Equal(t, DefaultWatchInterval, NormalizeDuration(-time.Second, DefaultWatchInterval))
	assert.Equal(t, 2*time.Second, NormalizeDuration(2*time.Second, DefaultWatchInterval))
}

func TestDefaultCodeAndConfig(t *testing.T) {
	assert.Equal(t, "canceled", DefaultCode(context.Canceled, "canceled", "deadline", "internal"))
	assert.Equal(t, "deadline", DefaultCode(context.DeadlineExceeded, "canceled", "deadline", "internal"))
	assert.Equal(t, "internal", DefaultCode(errors.New("boom"), "canceled", "deadline", "internal"))

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := NewServerErrorConfig(
		func(c *ServerErrorConfig) { c.ExposeInternal = true },
		func(c *ServerErrorConfig) { c.Logger = logger },
	)
	require.True(t, cfg.ExposeInternal)
	require.Same(t, logger, cfg.Logger)

	LogHiddenError(t.Context(), logger, "hidden", "method", "/svc/Call", "Internal", errors.New("dsn"))
	assert.Contains(t, buf.String(), "dsn")
	assert.Contains(t, buf.String(), "/svc/Call")

	// Nil logger falls back to slog.Default() without panicking.
	require.NotPanics(t, func() {
		LogHiddenError(t.Context(), nil, "hidden", "method", "/svc/Call", "Internal", errors.New("dsn"))
	})
}
