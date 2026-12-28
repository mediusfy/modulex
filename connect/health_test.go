package connect_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	modulexconnect "github.com/mediusfy/modulex/connect"
)

// fakeChecker is a HealthChecker whose checks a test can replace.
type fakeChecker struct {
	mu        sync.Mutex
	liveness  map[string]func(context.Context) error
	readiness map[string]func(context.Context) error
}

func (f *fakeChecker) HealthChecks() map[string]func(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.liveness
}

func (f *fakeChecker) ReadinessChecks() map[string]func(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readiness
}

func (f *fakeChecker) setReadiness(checks map[string]func(context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readiness = checks
}

func passing(context.Context) error { return nil }

func failing(context.Context) error { return errors.New("db down") }

func TestHealthServiceCheck(t *testing.T) {
	checker := &fakeChecker{
		liveness:  map[string]func(context.Context) error{"loop": passing},
		readiness: map[string]func(context.Context) error{"db": failing, "cache": passing},
	}
	svc := modulexconnect.NewHealthService(checker)

	live, err := svc.Check(t.Context(), &grpchealth.CheckRequest{})
	require.NoError(t, err)
	assert.Equal(t, grpchealth.StatusServing, live.Status)

	ready, err := svc.Check(t.Context(), &grpchealth.CheckRequest{Service: modulexconnect.ReadinessService})
	require.NoError(t, err)
	assert.Equal(t, grpchealth.StatusNotServing, ready.Status)

	_, err = svc.Check(t.Context(), &grpchealth.CheckRequest{Service: "other"})
	assert.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err))
	assert.ErrorIs(t, err, modulexconnect.ErrUnknownService)
}

func TestHealthServiceNoChecksIsServing(t *testing.T) {
	svc := modulexconnect.NewHealthService(&fakeChecker{})

	resp, err := svc.Check(t.Context(), &grpchealth.CheckRequest{})

	require.NoError(t, err)
	assert.Equal(t, grpchealth.StatusServing, resp.Status)
}

func TestHealthServicePanicAndNilChecksFail(t *testing.T) {
	for name, check := range map[string]func(context.Context) error{
		"panic": func(context.Context) error { panic("boom") },
		"nil":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			svc := modulexconnect.NewHealthService(&fakeChecker{
				liveness: map[string]func(context.Context) error{"c": check},
			})

			resp, err := svc.Check(t.Context(), &grpchealth.CheckRequest{})

			require.NoError(t, err)
			assert.Equal(t, grpchealth.StatusNotServing, resp.Status)
		})
	}
}

func TestHealthServiceCheckTimeout(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	svc := modulexconnect.NewHealthService(&fakeChecker{
		liveness: map[string]func(context.Context) error{"stuck": func(context.Context) error {
			<-release
			return nil
		}},
	}, modulexconnect.WithCheckTimeout(20*time.Millisecond))

	start := time.Now()
	resp, err := svc.Check(t.Context(), &grpchealth.CheckRequest{})

	require.NoError(t, err)
	assert.Equal(t, grpchealth.StatusNotServing, resp.Status)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestHealthHandlerRoundTrip(t *testing.T) {
	checker := &fakeChecker{readiness: map[string]func(context.Context) error{"db": failing}}
	mux := http.NewServeMux()
	mux.Handle(modulexconnect.NewHealthHandler(checker))

	for _, tc := range []struct {
		name string
		opts []connectrpc.ClientOption
	}{
		{name: "connect"},
		{name: "grpc", opts: []connectrpc.ClientOption{connectrpc.WithGRPC()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseURL, httpClient := newH2CServer(t, mux)
			client := grpchealth.NewClient(httpClient, baseURL, tc.opts...)

			live, err := client.Check(t.Context(), &grpchealth.CheckRequest{})
			require.NoError(t, err)
			assert.Equal(t, grpchealth.StatusServing, live.Status)

			ready, err := client.Check(t.Context(), &grpchealth.CheckRequest{Service: modulexconnect.ReadinessService})
			require.NoError(t, err)
			assert.Equal(t, grpchealth.StatusNotServing, ready.Status)

			_, err = client.Check(t.Context(), &grpchealth.CheckRequest{Service: "nope"})
			assert.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err))
		})
	}
}

func TestHealthWatchReportsChanges(t *testing.T) {
	checker := &fakeChecker{readiness: map[string]func(context.Context) error{"db": failing}}
	mux := http.NewServeMux()
	mux.Handle(modulexconnect.NewHealthHandler(checker, modulexconnect.WithWatchInterval(10*time.Millisecond)))
	baseURL, httpClient := newH2CServer(t, mux)
	client := grpchealth.NewClient(httpClient, baseURL)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := client.Watch(ctx, &grpchealth.CheckRequest{Service: modulexconnect.ReadinessService})

	first := <-events
	require.NoError(t, first.Err)
	assert.Equal(t, grpchealth.StatusNotServing, first.Response.Status)

	checker.setReadiness(map[string]func(context.Context) error{"db": passing})

	select {
	case next := <-events:
		require.NoError(t, next.Err)
		assert.Equal(t, grpchealth.StatusServing, next.Response.Status)
	case <-time.After(5 * time.Second):
		t.Fatal("no status change from Watch")
	}

	cancel()
	for range events {
		// Drain until the client closes the channel.
	}
}

func TestHealthWatchUnknownService(t *testing.T) {
	svc := modulexconnect.NewHealthService(&fakeChecker{})

	stop, err := svc.Watch(t.Context(), &grpchealth.CheckRequest{Service: "nope"}, func() {})

	assert.Nil(t, stop)
	assert.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err))
}

func TestHealthWatchStopEndsCallbacks(t *testing.T) {
	svc := modulexconnect.NewHealthService(&fakeChecker{}, modulexconnect.WithWatchInterval(time.Millisecond))
	var calls atomic.Int64
	called := make(chan struct{}, 1)

	stop, err := svc.Watch(t.Context(), &grpchealth.CheckRequest{}, func() {
		calls.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
	})
	require.NoError(t, err)
	<-called
	stop()
	stop() // idempotent
	after := calls.Load()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, after, calls.Load(), "onChange must not run after stop returns")
}

func TestHealthWatchCancelContextStopsCallbacks(t *testing.T) {
	svc := modulexconnect.NewHealthService(&fakeChecker{}, modulexconnect.WithWatchInterval(time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	var calls atomic.Int64
	called := make(chan struct{}, 1)

	stop, err := svc.Watch(ctx, &grpchealth.CheckRequest{}, func() {
		calls.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
	})
	require.NoError(t, err)
	defer stop()

	<-called
	cancel()
	// Give the goroutine a brief moment to observe ctx.Done(), then verify
	// callbacks have stopped even before stop() is called.
	time.Sleep(5 * time.Millisecond)
	after := calls.Load()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, after, calls.Load(), "onChange must not keep running after ctx is cancelled")
}
