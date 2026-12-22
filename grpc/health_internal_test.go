package grpc

import (
	"context"
	"testing"
	"time"

	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// internalStaticChecker mirrors health_test.go's staticChecker, duplicated
// here (rather than exported) since this file needs package grpc itself to
// reach the unexported defaultCheckTimeout var.
type internalStaticChecker struct {
	health    map[string]func(context.Context) error
	readiness map[string]func(context.Context) error
}

func (c *internalStaticChecker) HealthChecks() map[string]func(context.Context) error {
	return c.health
}

func (c *internalStaticChecker) ReadinessChecks() map[string]func(context.Context) error {
	return c.readiness
}

// TestEvaluateChecksBoundsAHungCheck proves evaluateChecks never blocks
// longer than defaultCheckTimeout even when the caller's own ctx carries no
// deadline at all (Watch's stream.Context() typically doesn't) and the
// check itself never returns on its own — the gap this test guards against
// regressing.
func TestEvaluateChecksBoundsAHungCheck(t *testing.T) {
	tests := []struct {
		name         string
		checkTimeout time.Duration
	}{
		{name: "hung check bounded by 10ms timeout", checkTimeout: 10 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			checker := &internalStaticChecker{health: map[string]func(context.Context) error{
				"hung": func(ctx context.Context) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				},
			}}
			server := NewHealthServer(checker)
			server.checkTimeout = tt.checkTimeout

			done := make(chan *healthpb.HealthCheckResponse, 1)
			go func() {
				resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
				if err != nil {
					t.Error(err)
					return
				}
				done <- resp
			}()

			<-started
			select {
			case resp := <-done:
				if resp.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING {
					t.Errorf("Status = %v, want NOT_SERVING", resp.GetStatus())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Check did not return within 2s of a hung check and a 10ms timeout — evaluateChecks is not bounding it")
			}
		})
	}
}

// A readiness check stuck past its timeout must not decide a liveness probe
// for a liveness check of the same name: the two sets are run separately.
func TestCheckKeepsLivenessAndReadinessApart(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	checker := &internalStaticChecker{
		health: map[string]func(context.Context) error{
			"db": func(context.Context) error { return nil },
		},
		readiness: map[string]func(context.Context) error{
			"db": func(context.Context) error { <-release; return nil }, // ignores ctx
		},
	}
	server := NewHealthServer(checker)
	server.checkTimeout = 20 * time.Millisecond

	resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{Service: ReadinessService})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetStatus(); got != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("readiness: got %v, want NOT_SERVING", got)
	}
	resp, err = server.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetStatus(); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("liveness: got %v, want SERVING", got)
	}
}
