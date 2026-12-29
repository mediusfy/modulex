package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/workerpool"
)

// DiagnosticsProvider is the part of *modulex.Manager DiagnosticsHandler
// needs.
type DiagnosticsProvider interface {
	DiagnosticsWithChecks(ctx context.Context, opts modulex.CheckDiagnosticsOptions) modulex.Diagnostics
}

// DiagnosticsOption configures DiagnosticsHandler.
type DiagnosticsOption func(*diagnosticsConfig)

type diagnosticsConfig struct {
	checks  modulex.CheckDiagnosticsOptions
	monitor *workerpool.Monitor
	logger  *slog.Logger
}

// WithDiagnosticsCheckErrors includes failing checks' error text in the
// response (modulex.CheckDiagnosticsOptions.IncludeErrors). Check errors
// commonly wrap DSNs, hostnames or SQL, so only set this on an endpoint
// that untrusted callers cannot reach.
func WithDiagnosticsCheckErrors() DiagnosticsOption {
	return func(c *diagnosticsConfig) { c.checks.IncludeErrors = true }
}

// WithDiagnosticsCheckTimeout bounds each health or readiness check. Zero or
// negative keeps modulex.DefaultCheckTimeout.
func WithDiagnosticsCheckTimeout(d time.Duration) DiagnosticsOption {
	return func(c *diagnosticsConfig) { c.checks.Timeout = d }
}

// WithWorkerPools adds every pool registered with m (see workerpool.Monitor)
// to the response as "worker_pools".
func WithWorkerPools(m *workerpool.Monitor) DiagnosticsOption {
	return func(c *diagnosticsConfig) { c.monitor = m }
}

// WithDiagnosticsLogger sets the logger used if writing the response fails.
// Nil keeps slog.Default().
func WithDiagnosticsLogger(logger *slog.Logger) DiagnosticsOption {
	return func(c *diagnosticsConfig) { c.logger = logger }
}

// diagnosticsResponse is DiagnosticsHandler's JSON body: the manager's
// Diagnostics fields, plus worker pool stats when WithWorkerPools is set.
type diagnosticsResponse struct {
	modulex.Diagnostics
	WorkerPools []workerpool.ProcessorStats `json:"worker_pools,omitempty"`
}

// DiagnosticsHandler serves p.DiagnosticsWithChecks as JSON: lifecycle
// state, module contract (with provided and resolved services), service
// names, supervised tasks, health and readiness status, lifecycle timings,
// and, with WithWorkerPools, worker pool stats.
//
// It always answers 200 when p is non-nil: it reports state, it is not a
// health probe (use HealthHandler and ReadinessHandler for that). Every
// request runs every check. The body names modules, services and checks,
// so mount it on an internal or authenticated listener, not a public one.
func DiagnosticsHandler(p DiagnosticsProvider, opts ...DiagnosticsOption) http.HandlerFunc {
	cfg := &diagnosticsConfig{logger: slog.Default()}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if p == nil {
			WriteJSON(w, r, cfg.logger, http.StatusServiceUnavailable,
				errorResponse{Error: "diagnostics provider is nil"})
			return
		}
		resp := diagnosticsResponse{Diagnostics: p.DiagnosticsWithChecks(r.Context(), cfg.checks)}
		if cfg.monitor != nil {
			resp.WorkerPools = cfg.monitor.Snapshot()
		}
		WriteJSON(w, r, cfg.logger, http.StatusOK, resp)
	}
}
