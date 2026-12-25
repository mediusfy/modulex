package modulex

import (
	"context"
	"log/slog"
)

// ManagerOption configures a Manager during construction.
type ManagerOption func(*Manager)

// WithEventBus configures the pluggable event bus. If nil, a no-op event bus
// is used so event publishing remains optional.
func WithEventBus(eb EventBus) ManagerOption {
	return func(m *Manager) {
		m.eventBus = eb
	}
}

// WithLogger configures the logger used by the manager and its modules. If
// nil, slog.Default() is used.
func WithLogger(logger *slog.Logger) ManagerOption {
	return func(m *Manager) {
		m.loggerCtx = logger
	}
}

// WithPanicPolicy sets the panic policy for supervised background tasks.
func WithPanicPolicy(policy PanicPolicy) ManagerOption {
	return func(m *Manager) {
		m.panicPolicy = policy
	}
}

// WithConfigLoader configures the config loader after construction. This is
// useful when using the options pattern and keeps the positional configLoader
// argument nil-safe.
func WithConfigLoader(loader func(target any) error) ManagerOption {
	return func(m *Manager) {
		m.configLoader = loader
	}
}

// WithTaskErrorHandler registers fn to be called each time a task started
// with Manager.Go fails, as the failure happens: when the task returns a
// non-nil error or panics. Returning context.Canceled after the manager
// cancelled the task (normal shutdown) is not a failure and does not call
// fn. Use it to alert, record metrics, or begin shutdown when a background
// task such as an HTTP server dies at runtime. fn runs on the task's
// goroutine after its TaskHandle is finished; it should not block for long.
func WithTaskErrorHandler(fn func(ctx context.Context, taskName string, err error)) ManagerOption {
	return func(m *Manager) {
		m.taskErrorHandler = fn
	}
}

// WithTracer injects a Tracer implementation into the Manager. If nil, a no-op
// tracer is used so tracing remains optional for core consumers.
func WithTracer(tracer Tracer) ManagerOption {
	return func(m *Manager) {
		m.tracer = tracer
	}
}
