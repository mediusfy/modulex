package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	grpcadapter "github.com/mediusfy/modulex/grpc"
)

func TestHealthServerCheckReportsLiveness(t *testing.T) {
	tests := []struct {
		name       string
		health     map[string]func(context.Context) error
		wantStatus healthpb.HealthCheckResponse_ServingStatus
	}{
		{
			name:       "all liveness checks pass",
			health:     map[string]func(context.Context) error{"db": func(context.Context) error { return nil }},
			wantStatus: healthpb.HealthCheckResponse_SERVING,
		},
		{
			name:       "no checks registered means healthy",
			health:     map[string]func(context.Context) error{},
			wantStatus: healthpb.HealthCheckResponse_SERVING,
		},
		{
			name: "a failing liveness check reports NOT_SERVING",
			health: map[string]func(context.Context) error{
				"db": func(context.Context) error { return nil },
				"mq": func(context.Context) error { return errors.New("connection refused") },
			},
			wantStatus: healthpb.HealthCheckResponse_NOT_SERVING,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checker := &staticChecker{health: tt.health}
			server := grpcadapter.NewHealthServer(checker)

			resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{Service: ""})
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, resp.GetStatus())
		})
	}
}

func TestHealthServerCheckReportsReadiness(t *testing.T) {
	tests := []struct {
		name       string
		readiness  map[string]func(context.Context) error
		wantStatus healthpb.HealthCheckResponse_ServingStatus
	}{
		{
			name:       "readiness checks pass",
			readiness:  map[string]func(context.Context) error{"cache-warm": func(context.Context) error { return nil }},
			wantStatus: healthpb.HealthCheckResponse_SERVING,
		},
		{
			name: "a failing readiness check reports NOT_SERVING",
			readiness: map[string]func(context.Context) error{
				"cache-warm": func(context.Context) error { return errors.New("cache not primed") },
			},
			wantStatus: healthpb.HealthCheckResponse_NOT_SERVING,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checker := &staticChecker{readiness: tt.readiness}
			server := grpcadapter.NewHealthServer(checker)

			resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{Service: grpcadapter.ReadinessService})
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, resp.GetStatus())
		})
	}
}

// TestHealthServerCheckRunsChecksConcurrently proves the fix for L5:
// multiple registered checks are evaluated concurrently, not serially. A
// serial loop over numChecks checks, each taking checkDelay, would take at
// least numChecks*checkDelay; this asserts Check returns in well under
// that, close to a single checkDelay.
func TestHealthServerCheckRunsChecksConcurrently(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "five 150ms checks run concurrently"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const (
				numChecks  = 5
				checkDelay = 150 * time.Millisecond
			)

			checks := make(map[string]func(context.Context) error, numChecks)
			for i := 0; i < numChecks; i++ {
				checks[fmt.Sprintf("check-%d", i)] = func(ctx context.Context) error {
					select {
					case <-time.After(checkDelay):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			checker := &staticChecker{health: checks}
			server := grpcadapter.NewHealthServer(checker)

			start := time.Now()
			resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
			elapsed := time.Since(start)

			require.NoError(t, err)
			assert.Equal(t, healthpb.HealthCheckResponse_SERVING, resp.GetStatus())
			// Serial evaluation of numChecks checks would take at least
			// numChecks*checkDelay (750ms). Concurrent evaluation takes roughly one
			// checkDelay; allow generous headroom for scheduling jitter while still
			// catching a regression to serial evaluation.
			assert.Less(t, elapsed, 3*checkDelay,
				"Check took %s for %d checks of %s each -- checks appear to run serially, not concurrently",
				elapsed, numChecks, checkDelay)
		})
	}
}

func TestHealthServerCheckUnknownServiceReturnsNotFound(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "unknown service"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := grpcadapter.NewHealthServer(&staticChecker{})
			_, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{Service: "unknown.Service"})
			require.Error(t, err)
			st, ok := status.FromError(err)
			require.True(t, ok)
			assert.Equal(t, codes.NotFound, st.Code())
		})
	}
}

// TestHealthServerReflectsLiveManagerState confirms the reported status
// changes when the underlying check's result changes, proving Check
// evaluates the checker's real state on every call rather than caching a
// snapshot from construction time.
func TestHealthServerReflectsLiveManagerState(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "status follows live check result"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			healthy := true
			checker := &staticChecker{health: map[string]func(context.Context) error{
				"toggle": func(context.Context) error {
					if healthy {
						return nil
					}
					return errors.New("now unhealthy")
				},
			}}
			server := grpcadapter.NewHealthServer(checker)

			resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
			require.NoError(t, err)
			assert.Equal(t, healthpb.HealthCheckResponse_SERVING, resp.GetStatus())

			healthy = false

			resp, err = server.Check(context.Background(), &healthpb.HealthCheckRequest{})
			require.NoError(t, err)
			assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, resp.GetStatus())
		})
	}
}

type mutableChecker struct {
	mu     sync.RWMutex
	health map[string]func(context.Context) error
}

func (c *mutableChecker) HealthChecks() map[string]func(context.Context) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]func(context.Context) error, len(c.health))
	for k, v := range c.health {
		out[k] = v
	}
	return out
}

func (c *mutableChecker) ReadinessChecks() map[string]func(context.Context) error {
	return nil
}

func (c *mutableChecker) setCheck(name string, fn func(context.Context) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.health == nil {
		c.health = make(map[string]func(context.Context) error)
	}
	c.health[name] = fn
}

type fakeWatchStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan healthpb.HealthCheckResponse_ServingStatus
}

func (s *fakeWatchStream) Context() context.Context { return s.ctx }

func (s *fakeWatchStream) Send(resp *healthpb.HealthCheckResponse) error {
	s.sent <- resp.GetStatus()
	return nil
}

func TestHealthServerWatchReflectsNewlyRegisteredChecks(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "watch picks up check added after stream starts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checker := &mutableChecker{}
			server := grpcadapter.NewHealthServer(checker, grpcadapter.WithWatchInterval(10*time.Millisecond))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			stream := &fakeWatchStream{
				ctx:  ctx,
				sent: make(chan healthpb.HealthCheckResponse_ServingStatus, 4),
			}

			errCh := make(chan error, 1)
			go func() {
				errCh <- server.Watch(&healthpb.HealthCheckRequest{}, stream)
			}()

			select {
			case status := <-stream.sent:
				assert.Equal(t, healthpb.HealthCheckResponse_SERVING, status)
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for initial SERVING status")
			}

			checker.setCheck("late-failing", func(context.Context) error {
				return errors.New("broken")
			})

			select {
			case status := <-stream.sent:
				assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, status)
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Watch to pick up newly registered check")
			}

			cancel()
			assert.ErrorIs(t, <-errCh, context.Canceled)
		})
	}
}

func TestHealthServerZeroValueWatchDoesNotPanic(t *testing.T) {
	var server grpcadapter.HealthServer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream := &fakeWatchStream{
		ctx:  ctx,
		sent: make(chan healthpb.HealthCheckResponse_ServingStatus, 2),
	}
	err := server.Watch(&healthpb.HealthCheckRequest{}, stream)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, healthpb.HealthCheckResponse_SERVING, <-stream.sent)
}
