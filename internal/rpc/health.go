// Package rpc holds health-check routing and error-mapping primitives shared
// by the connect and grpc adapter packages.
package rpc

import (
	"context"
	"time"

	"github.com/mediusfy/modulex/internal/checkrun"
)

// ReadinessService is the health-check service name that reports a
// HealthChecker's readiness checks instead of its liveness checks. The empty
// string reports liveness, following the health protocol's convention that an
// empty service means the whole server.
const ReadinessService = "readiness"

const (
	// DefaultWatchInterval is the default interval between Watch evaluations.
	DefaultWatchInterval = 5 * time.Second
	// DefaultCheckTimeout is the default per-check timeout.
	DefaultCheckTimeout = 5 * time.Second
)

// HealthChecker is the subset of modulex.Registry (which *modulex.Manager
// implements) that health services read their checks from.
type HealthChecker interface {
	// HealthChecks returns the currently registered liveness checks.
	HealthChecks() map[string]func(context.Context) error
	// ReadinessChecks returns the currently registered readiness checks.
	ReadinessChecks() map[string]func(context.Context) error
}

// HealthRouter routes health-check service names ("", ReadinessService) to a
// HealthChecker's check maps and separate in-flight checkrun.Runners.
//
// The zero value is ready to use; a HealthRouter must not be copied after
// first use because its runners hold sync.Mutex state.
type HealthRouter struct {
	Checker     HealthChecker
	liveRunner  checkrun.Runner
	readyRunner checkrun.Runner
}

// ChecksFor resolves service to its check map and runner. It reports known=false
// for any service name other than "" and ReadinessService.
func (r *HealthRouter) ChecksFor(service string) (map[string]func(context.Context) error, *checkrun.Runner, bool) {
	switch service {
	case "":
		if r.Checker == nil {
			return nil, &r.liveRunner, true
		}
		return r.Checker.HealthChecks(), &r.liveRunner, true
	case ReadinessService:
		if r.Checker == nil {
			return nil, &r.readyRunner, true
		}
		return r.Checker.ReadinessChecks(), &r.readyRunner, true
	default:
		return nil, nil, false
	}
}

// Evaluate runs the checks for service under timeout and reports whether all
// checks passed and whether service is a known health service name.
func (r *HealthRouter) Evaluate(ctx context.Context, service string, timeout time.Duration) (healthy, known bool) {
	checks, runner, ok := r.ChecksFor(service)
	if !ok {
		return false, false
	}
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	_, healthy = runner.Run(ctx, checks, timeout)
	return healthy, true
}

// NormalizeDuration returns d when positive, or fallback otherwise.
func NormalizeDuration(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}
