package connect

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	connectrpc "connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/checkrun"
)

// ReadinessService is the health-check service name that reports a
// HealthChecker's readiness checks. The empty name reports its liveness
// checks, following the health protocol's convention that an empty service
// means the whole server.
const ReadinessService = "readiness"

// ErrUnknownService is the cause of the connect.CodeNotFound error
// HealthService returns for a service name other than "" and
// ReadinessService.
const ErrUnknownService apperrors.Error = "connect: unknown health service"

const (
	defaultWatchInterval = 5 * time.Second
	defaultCheckTimeout  = 5 * time.Second
)

// HealthChecker is the subset of modulex.Registry (which *modulex.Manager
// implements) that HealthService reads its checks from.
type HealthChecker interface {
	// HealthChecks returns the currently registered liveness checks.
	HealthChecks() map[string]func(context.Context) error
	// ReadinessChecks returns the currently registered readiness checks.
	ReadinessChecks() map[string]func(context.Context) error
}

// HealthService implements grpchealth.Checker and grpchealth.Watcher by
// running a HealthChecker's registered checks on every call, so the reported
// status always reflects the Manager's state at that moment. Mount it with
// NewHealthHandler. It serves the grpc.health.v1 protocol to Connect, gRPC
// and gRPC-Web clients alike, the same service names and behavior as the grpc
// package's HealthServer:
//
//   - "" runs the liveness checks (modulex.Registry.RegisterHealthCheck).
//   - ReadinessService runs the readiness checks
//     (modulex.Registry.RegisterReadinessCheck).
//   - Any other name fails with connect.CodeNotFound, as the protocol asks.
//
// Every check runs concurrently, bounded by a per-check timeout, and a panic
// or nil check counts as a failure. A check that is still running from an
// earlier probe is joined instead of started again.
type HealthService struct {
	checker       HealthChecker
	watchInterval time.Duration
	checkTimeout  time.Duration
	// Liveness and readiness checks may share names, so each set has its
	// own runner (a runner keys in-flight checks by name).
	liveRunner  checkrun.Runner
	readyRunner checkrun.Runner
}

// HealthServiceOption configures a HealthService.
type HealthServiceOption func(*HealthService)

// WithWatchInterval sets how often a Watch stream re-runs the checks. A new
// message is sent only when the status changes. The default is 5 seconds;
// non-positive values keep the default.
func WithWatchInterval(d time.Duration) HealthServiceOption {
	return func(h *HealthService) { h.watchInterval = d }
}

// WithCheckTimeout sets how long a single check may run before it counts as
// failed. The default is 5 seconds; non-positive values keep the default.
func WithCheckTimeout(d time.Duration) HealthServiceOption {
	return func(h *HealthService) { h.checkTimeout = d }
}

// NewHealthService returns a HealthService backed by checker, typically a
// *modulex.Manager.
func NewHealthService(checker HealthChecker, opts ...HealthServiceOption) *HealthService {
	h := &HealthService{checker: checker, watchInterval: defaultWatchInterval, checkTimeout: defaultCheckTimeout}
	for _, opt := range opts {
		opt(h)
	}
	if h.watchInterval <= 0 {
		h.watchInterval = defaultWatchInterval
	}
	if h.checkTimeout <= 0 {
		h.checkTimeout = defaultCheckTimeout
	}
	return h
}

// NewHealthHandler returns the path and handler that serve checker's checks
// over the grpc.health.v1 protocol. Mount them on the same mux as the
// service handlers:
//
//	mux.Handle(modulexconnect.NewHealthHandler(mgr))
//
// To pass handler options, call grpchealth.NewHandler with NewHealthService
// yourself.
func NewHealthHandler(checker HealthChecker, opts ...HealthServiceOption) (string, http.Handler) {
	return grpchealth.NewHandler(NewHealthService(checker, opts...))
}

// Check implements grpchealth.Checker.
func (h *HealthService) Check(ctx context.Context, req *grpchealth.CheckRequest) (*grpchealth.CheckResponse, error) {
	checks, runner, err := h.checksFor(req.Service)
	if err != nil {
		return nil, err
	}
	status := grpchealth.StatusNotServing
	if _, healthy := runner.Run(ctx, checks, h.checkTimeout); healthy {
		status = grpchealth.StatusServing
	}
	return &grpchealth.CheckResponse{Status: status}, nil
}

// Watch implements grpchealth.Watcher. It asks the handler to re-run Check
// every watch interval until stop is called or ctx is cancelled; the handler
// sends a message only when the status changes. An unknown service fails with
// connect.CodeNotFound.
func (h *HealthService) Watch(ctx context.Context, req *grpchealth.CheckRequest, onChange func()) (func(), error) {
	if _, _, err := h.checksFor(req.Service); err != nil {
		return nil, err
	}
	interval := h.watchInterval
	if interval <= 0 {
		interval = defaultWatchInterval
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				onChange()
			}
		}
	})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			wg.Wait()
		})
	}
	return stop, nil
}

func (h *HealthService) checksFor(service string) (map[string]func(context.Context) error, *checkrun.Runner, error) {
	switch service {
	case "":
		if h.checker == nil {
			return nil, &h.liveRunner, nil
		}
		return h.checker.HealthChecks(), &h.liveRunner, nil
	case ReadinessService:
		if h.checker == nil {
			return nil, &h.readyRunner, nil
		}
		return h.checker.ReadinessChecks(), &h.readyRunner, nil
	default:
		return nil, nil, connectrpc.NewError(connectrpc.CodeNotFound, fmt.Errorf("%w %q", ErrUnknownService, service))
	}
}

var (
	_ grpchealth.Checker = (*HealthService)(nil)
	_ grpchealth.Watcher = (*HealthService)(nil)
)
