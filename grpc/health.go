package grpc

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/mediusfy/modulex/internal/checkrun"
)

// ReadinessService is the health-check "service" name (per the standard gRPC
// health-checking protocol's HealthCheckRequest.Service field) that reports a
// HealthChecker's readiness checks instead of its liveness checks. The empty
// string reports liveness, matching the protocol's convention that an empty
// service name means "the server's overall health".
const ReadinessService = "readiness"

// defaultWatchInterval bounds how often Watch re-evaluates checks while a
// client is streaming.
const defaultWatchInterval = 5 * time.Second

// defaultCheckTimeout bounds how long any single registered check may run
// before evaluateChecks treats it as failed, matching httpx.runChecks'
// identically-named constant. Without it, a context-aware but slow check
// is unbounded here: Check's ctx is the inbound RPC's own deadline (which a
// caller may not set), and Watch's stream.Context() typically carries none
// at all, so a hung check would otherwise block the Watch loop forever
// instead of promptly reporting NOT_SERVING.
//
// Each HealthServer carries its own checkTimeout field initialised from
// this constant, so tests can shrink it per server instead of mutating
// package state.
const defaultCheckTimeout = 5 * time.Second

// HealthChecker is the subset of modulex.Registry (and modulex.Manager, which
// implements the full Registry) that HealthServer needs to answer
// health-check requests from real, currently-registered checks rather than a
// hardcoded status.
type HealthChecker interface {
	// HealthChecks returns the currently registered liveness checks.
	HealthChecks() map[string]func(context.Context) error
	// ReadinessChecks returns the currently registered readiness checks.
	ReadinessChecks() map[string]func(context.Context) error
}

// HealthServer implements grpc_health_v1.HealthServer by evaluating a
// HealthChecker's registered health and readiness checks on every call,
// instead of reporting a hardcoded SERVING status. Register it with:
//
//	healthpb.RegisterHealthServer(grpcServer, grpcadapter.NewHealthServer(mgr))
//
// where mgr is a *modulex.Manager (or anything else implementing
// HealthChecker).
//
// # Service name convention
//
//   - "" (empty) evaluates the registered liveness checks
//     (modulex.Registry.RegisterHealthCheck).
//   - ReadinessService ("readiness") evaluates the registered readiness
//     checks (modulex.Registry.RegisterReadinessCheck).
//   - Any other service name is unrecognized: checksFor returns
//     codes.NotFound rather than falling back to liveness. This matches
//     the standard gRPC health-checking protocol, under which a server
//     reports NOT_FOUND for a service it does not know about, and is
//     safer than silently answering for the wrong (or a mistyped) service
//     name: a caller asking about a service this server doesn't host
//     should get an explicit "I don't know that service" error, not a
//     seemingly-valid liveness answer that has nothing to do with what it
//     asked for.
//
// Unlike the standard library's google.golang.org/grpc/health.Server (which
// requires a caller to push status updates via SetServingStatus),
// HealthServer never goes stale: every Check and Watch tick re-runs the
// checker's actual check functions, so the reported status always reflects
// the Manager's real state at the moment of the call.
type HealthServer struct {
	healthpb.UnimplementedHealthServer

	checker       HealthChecker
	watchInterval time.Duration
	checkTimeout  time.Duration
	// Liveness and readiness checks may share names, so each set has its
	// own runner (a runner keys in-flight checks by name).
	liveRunner  *checkrun.Runner
	readyRunner *checkrun.Runner
}

// HealthServerOption configures a HealthServer during construction.
type HealthServerOption func(*HealthServer)

// WithWatchInterval overrides how often Watch re-evaluates checks while a
// client is streaming. The default is 5 seconds.
func WithWatchInterval(d time.Duration) HealthServerOption {
	return func(h *HealthServer) {
		h.watchInterval = d
	}
}

// WithCheckTimeout overrides the per-check timeout applied when Watch or Check
// runs health checks. Non-positive durations are ignored. The default is 5 seconds.
func WithCheckTimeout(d time.Duration) HealthServerOption {
	return func(h *HealthServer) {
		if d > 0 {
			h.checkTimeout = d
		}
	}
}

// NewHealthServer creates a HealthServer backed by checker.
func NewHealthServer(checker HealthChecker, opts ...HealthServerOption) *HealthServer {
	h := &HealthServer{checker: checker, watchInterval: defaultWatchInterval, checkTimeout: defaultCheckTimeout,
		liveRunner: &checkrun.Runner{}, readyRunner: &checkrun.Runner{}}
	for _, opt := range opts {
		opt(h)
	}
	if h.watchInterval <= 0 {
		h.watchInterval = defaultWatchInterval
	}
	return h
}

// Check implements grpc_health_v1.HealthServer.
func (h *HealthServer) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	checks, runner, err := h.checksFor(req.GetService())
	if err != nil {
		return nil, err
	}
	return &healthpb.HealthCheckResponse{Status: servingStatus(h.evaluateChecks(ctx, checks, runner))}, nil
}

// Watch implements grpc_health_v1.HealthServer. It sends the current status
// immediately, then re-evaluates on an interval (see WithWatchInterval),
// sending a new message only when the status changes, until the stream's
// context is done. Each tick re-queries the checker so checks registered after
// Watch starts are reflected without restarting the stream.
func (h *HealthServer) Watch(req *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	interval := h.watchInterval
	if interval <= 0 {
		interval = defaultWatchInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastStatus := healthpb.HealthCheckResponse_SERVICE_UNKNOWN
	for {
		checks, runner, err := h.checksFor(req.GetService())
		if err != nil {
			return err
		}

		current := servingStatus(h.evaluateChecks(stream.Context(), checks, runner))
		if current != lastStatus {
			if err := stream.Send(&healthpb.HealthCheckResponse{Status: current}); err != nil {
				return err
			}
			lastStatus = current
		}

		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-ticker.C:
		}
	}
}

func (h *HealthServer) checksFor(service string) (map[string]func(context.Context) error, *checkrun.Runner, error) {
	switch service {
	case ReadinessService:
		if h.checker == nil {
			return nil, h.readyRunner, nil
		}
		return h.checker.ReadinessChecks(), h.readyRunner, nil
	case "":
		if h.checker == nil {
			return nil, h.liveRunner, nil
		}
		return h.checker.HealthChecks(), h.liveRunner, nil
	default:
		return nil, nil, status.Errorf(codes.NotFound, "unknown service %q", service)
	}
}

// evaluateChecks runs every check concurrently via runner, each bounded by
// h.checkTimeout, and reports whether all of them passed.
func (h *HealthServer) evaluateChecks(ctx context.Context, checks map[string]func(context.Context) error, runner *checkrun.Runner) bool {
	if runner == nil { // a HealthServer not built by NewHealthServer
		runner = &checkrun.Runner{}
	}
	_, healthy := runner.Run(ctx, checks, h.checkTimeout)
	return healthy
}

func servingStatus(healthy bool) healthpb.HealthCheckResponse_ServingStatus {
	if healthy {
		return healthpb.HealthCheckResponse_SERVING
	}
	return healthpb.HealthCheckResponse_NOT_SERVING
}

var _ healthpb.HealthServer = (*HealthServer)(nil)
