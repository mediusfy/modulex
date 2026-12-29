package modulex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mediusfy/modulex/internal/checkrun"
)

// DefaultCheckTimeout bounds each health or readiness check run by
// DiagnosticsWithChecks when CheckDiagnosticsOptions.Timeout is zero.
const DefaultCheckTimeout = 5 * time.Second

// CheckStatus values reported in CheckResult.Status.
const (
	CheckStatusPass    = "pass"
	CheckStatusFail    = "fail"
	CheckStatusTimeout = "timeout"
	CheckStatusPanic   = "panic"
	CheckStatusNil     = "nil"
)

// CheckResult is the outcome of running one health or readiness check.
//
// Error is set only when CheckDiagnosticsOptions.IncludeErrors is true. By
// default it is empty, so a snapshot stays safe to attach to a support
// ticket: a check's error commonly wraps driver errors carrying DSNs,
// hostnames, or SQL fragments.
type CheckResult struct {
	Name       string        `json:"name"`
	Status     string        `json:"status"`
	DurationNs time.Duration `json:"duration_ns"`
	Error      string        `json:"error,omitempty"`
}

// CheckDiagnosticsOptions configures DiagnosticsWithChecks.
type CheckDiagnosticsOptions struct {
	// Timeout bounds each check. Zero means DefaultCheckTimeout.
	Timeout time.Duration
	// IncludeErrors copies each failing check's error text (or a panicking
	// check's recovered value) into CheckResult.Error. Leave it false for
	// any output that may reach untrusted readers.
	IncludeErrors bool
}

// DiagnosticsWithChecks returns Diagnostics with HealthStatus and
// ReadinessStatus filled in by running every registered health and
// readiness check concurrently, each bounded by opts.Timeout and ctx.
//
// Unlike Diagnostics, this method runs application code (the checks), so it
// can be slow and is not side-effect free. A check that ignores its context
// keeps running in the background after its result is reported as a
// timeout; a later call that overlaps it waits on that same run instead of
// starting a second one.
func (m *Manager) DiagnosticsWithChecks(ctx context.Context, opts CheckDiagnosticsOptions) Diagnostics {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	d := m.Diagnostics()
	// Run both sets at once so a slow health check cannot use up the
	// caller's deadline before readiness checks start.
	health, readiness := m.HealthChecks(), m.ReadinessChecks()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.ReadinessStatus = runChecks(ctx, &m.readinessRunner, readiness, timeout, opts.IncludeErrors)
	}()
	d.HealthStatus = runChecks(ctx, &m.healthRunner, health, timeout, opts.IncludeErrors)
	<-done
	return d
}

// runChecks runs checks through runner and returns one CheckResult per
// check, sorted by name.
func runChecks(ctx context.Context, runner *checkrun.Runner, checks map[string]func(context.Context) error,
	timeout time.Duration, includeErrors bool) []CheckResult {
	if len(checks) == 0 {
		return []CheckResult{}
	}
	timed := make(map[string]func(context.Context) error, len(checks))
	durations := make(map[string]*time.Duration, len(checks))
	for name, check := range checks {
		if check == nil {
			timed[name] = nil
			continue
		}
		d := new(time.Duration)
		durations[name] = d
		timed[name] = func(ctx context.Context) error {
			start := time.Now()
			defer func() { *d = time.Since(start) }()
			return check(ctx)
		}
	}

	start := time.Now()
	outcomes, _ := runner.Run(ctx, timed, timeout)
	elapsed := time.Since(start)

	results := make([]CheckResult, 0, len(outcomes))
	for name, out := range outcomes {
		r := CheckResult{Name: name, Status: checkStatus(out)}
		// A check that finished reports its own duration; one that timed
		// out (or was joined while already running) reports how long this
		// call waited for it.
		r.DurationNs = elapsed
		if d, ok := durations[name]; ok && r.Status != CheckStatusTimeout && *d > 0 {
			r.DurationNs = *d
		}
		if includeErrors {
			r.Error = checkErrorText(out)
		}
		results = append(results, r)
	}
	slices.SortFunc(results, func(a, b CheckResult) int { return cmp.Compare(a.Name, b.Name) })
	return results
}

func checkStatus(out checkrun.Result) string {
	switch {
	case out.NilCheck:
		return CheckStatusNil
	case out.Panicked:
		return CheckStatusPanic
	case out.Err == nil:
		return CheckStatusPass
	case errors.Is(out.Err, context.DeadlineExceeded) || errors.Is(out.Err, context.Canceled):
		return CheckStatusTimeout
	default:
		return CheckStatusFail
	}
}

func checkErrorText(out checkrun.Result) string {
	switch {
	case out.NilCheck:
		return "check function is nil"
	case out.Panicked:
		return fmt.Sprintf("panic: %v", out.Panic)
	default:
		return out.ErrMsg
	}
}
