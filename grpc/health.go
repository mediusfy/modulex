package grpc

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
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

// NewHealthServer creates a HealthServer backed by checker.
func NewHealthServer(checker HealthChecker, opts ...HealthServerOption) *HealthServer {
	h := &HealthServer{checker: checker, watchInterval: defaultWatchInterval, checkTimeout: defaultCheckTimeout}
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
	checks, err := h.checksFor(req.GetService())
	if err != nil {
		return nil, err
	}
	return &healthpb.HealthCheckResponse{Status: servingStatus(h.evaluateChecks(ctx, checks))}, nil
}

// Watch implements grpc_health_v1.HealthServer. It sends the current status
// immediately, then re-evaluates on an interval (see WithWatchInterval),
// sending a new message only when the status changes, until the stream's
// context is done. Each tick re-queries the checker so checks registered after
// Watch starts are reflected without restarting the stream.
func (h *HealthServer) Watch(req *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	ticker := time.NewTicker(h.watchInterval)
	defer ticker.Stop()

	lastStatus := healthpb.HealthCheckResponse_SERVICE_UNKNOWN
	for {
		checks, err := h.checksFor(req.GetService())
		if err != nil {
			return err
		}

		current := servingStatus(h.evaluateChecks(stream.Context(), checks))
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

func (h *HealthServer) checksFor(service string) (map[string]func(context.Context) error, error) {
	switch service {
	case ReadinessService:
		return h.checker.ReadinessChecks(), nil
	case "":
		return h.checker.HealthChecks(), nil
	default:
		return nil, status.Errorf(codes.NotFound, "unknown service %q", service)
	}
}

// evaluateChecks runs every check concurrently, each bounded by
// defaultCheckTimeout, and reports whether all of them passed. A nil check
// function, a non-nil error, or a check that outlives its timeout all
// count as a failure, mirroring httpx.runChecks' treatment of nil checks
// and per-check timeouts.
//
// Checks run concurrently (via a WaitGroup, mirroring httpx.runChecks'
// existing parallel pattern) rather than serially: a serial loop over N
// checks, each individually bounded by defaultCheckTimeout, still takes up
// to N*defaultCheckTimeout in the worst case, which Check and Watch would
// otherwise impose on every caller even though each check only needs its
// own timeout budget, not an additive share of everyone else's.
func (h *HealthServer) evaluateChecks(ctx context.Context, checks map[string]func(context.Context) error) bool {
	if len(checks) == 0 {
		return true
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		healthy = true
	)
	wg.Add(len(checks))

	for _, check := range checks {
		go func(check func(context.Context) error) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					healthy = false
					mu.Unlock()
				}
			}()

			ok := check != nil && runCheckWithTimeout(ctx, check, h.checkTimeout)
			if !ok {
				mu.Lock()
				healthy = false
				mu.Unlock()
			}
		}(check)
	}

	wg.Wait()
	return healthy
}

// runCheckWithTimeout runs check under a context derived from ctx via
// WithTimeout, which automatically enforces whichever deadline is shorter
// (ctx's own deadline, if any, or timeout).
func runCheckWithTimeout(ctx context.Context, check func(context.Context) error, timeout time.Duration) bool {
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return check(checkCtx) == nil
}

func servingStatus(healthy bool) healthpb.HealthCheckResponse_ServingStatus {
	if healthy {
		return healthpb.HealthCheckResponse_SERVING
	}
	return healthpb.HealthCheckResponse_NOT_SERVING
}

var _ healthpb.HealthServer = (*HealthServer)(nil)
