package modulex_test

// This file exercises modulex end-to-end the way a real service would wire
// it: a Manager with OpenTelemetry tracing, a Chi router, an httpx-served
// HTTP server exposing a business route plus health/readiness checks, an
// in-memory EventBus, and a supervised background task — composed by
// one Module and driven through the full Init -> Start -> exercise -> Stop
// lifecycle. Unlike example_test.go's single-concern Examples, this test
// asserts that every adapter package actually cooperates through the public
// Manager API in one realistic run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	gochi "github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/mediusfy/modulex"
	modulexchi "github.com/mediusfy/modulex/chi"
	"github.com/mediusfy/modulex/httpx"
	modulexotel "github.com/mediusfy/modulex/otel"
)

// e2eModule wires a business HTTP route, a health check, a readiness check,
// an EventBus subscriber, and a supervised background task through the
// Registry — mirroring what a real feature module does in Init/Start/Stop.
type e2eModule struct {
	receivedEvents chan string
}

func (m *e2eModule) Name() string        { return "e2e-module" }
func (m *e2eModule) DependsOn() []string { return nil }

func (m *e2eModule) Init(ctx context.Context, reg modulex.Registry) error {
	router, err := modulexchi.ResolveRouter(reg)
	if err != nil {
		return err
	}
	router.Get("/greet/{name}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"greeting": "hello " + gochi.URLParam(r, "name"),
		})
	})

	if err := reg.RegisterHealthCheck("e2e", func(context.Context) error { return nil }); err != nil {
		return err
	}
	if err := reg.RegisterReadinessCheck("e2e", func(context.Context) error { return nil }); err != nil {
		return err
	}

	return reg.EventBus().Subscribe(ctx, "e2e.events", func(_ context.Context, payload []byte) error {
		m.receivedEvents <- string(payload)
		return nil
	})
}

func (m *e2eModule) Start(ctx context.Context) error {
	return nil
}

func (m *e2eModule) Stop(ctx context.Context) error {
	return nil
}

// freeAddr reserves an ephemeral TCP port and returns "host:port" for the
// httpx.Serve-managed *http.Server to bind. There is a small unavoidable
// race between releasing the listener and the server rebinding it, which is
// an accepted tradeoff for a test wanting a real listening port.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestEndToEnd_FullStackLifecycle(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "full stack lifecycle",
			run: func(t *testing.T) {
				sr := tracetest.NewSpanRecorder()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
				logger := slog.New(slog.DiscardHandler)

				eventBus := NewInMemoryEventBus()

				manager, err := modulex.NewManager(
					modulex.WithLogger(logger),
					modulex.WithTracer(modulexotel.NewTracer(tp)),
					modulex.WithEventBus(eventBus),
				)
				require.NoError(t, err)

				router := gochi.NewRouter()
				require.NoError(t, modulexchi.RegisterRouter(manager, router))
				router.Get("/healthz", httpx.HealthHandler(manager))
				router.Get("/readyz", httpx.ReadinessHandler(manager))

				mod := &e2eModule{receivedEvents: make(chan string, 1)}
				require.NoError(t, manager.RegisterModule(mod))

				ctx := context.Background()
				require.NoError(t, manager.InitModules(ctx))
				require.NoError(t, manager.StartModules(ctx))
				assert.Equal(t, modulex.StateRunning, manager.State())

				addr := freeAddr(t)
				httpServer := &http.Server{Addr: addr, Handler: router}
				_, err = httpx.Serve(ctx, manager, "http-server", httpServer, 5*time.Second)
				require.NoError(t, err)

				baseURL := "http://" + addr
				client := &http.Client{}
				require.Eventually(t, func() bool {
					resp, err := client.Get(baseURL + "/healthz")
					if err != nil {
						return false
					}
					defer func() { _ = resp.Body.Close() }()
					return resp.StatusCode == http.StatusOK
				}, 2*time.Second, 10*time.Millisecond, "server did not start listening in time")

				t.Run("business route resolves the chi-registered handler", func(t *testing.T) {
					resp, err := client.Get(baseURL + "/greet/modulex")
					require.NoError(t, err)
					defer func() { _ = resp.Body.Close() }()

					var body map[string]string
					require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
					assert.Equal(t, http.StatusOK, resp.StatusCode)
					assert.Equal(t, "hello modulex", body["greeting"])
				})

				t.Run("health and readiness checks are exposed over HTTP", func(t *testing.T) {
					for _, path := range []string{"/healthz", "/readyz"} {
						resp, err := client.Get(baseURL + path)
						require.NoError(t, err)
						_ = resp.Body.Close()
						assert.Equal(t, http.StatusOK, resp.StatusCode, "GET %s", path)
					}
				})

				t.Run("event published through the registry EventBus reaches the module's subscriber", func(t *testing.T) {
					require.NoError(t, manager.EventBus().Publish(ctx, "e2e.events", []byte("order-created")))

					select {
					case got := <-mod.receivedEvents:
						assert.Equal(t, "order-created", got)
					case <-time.After(2 * time.Second):
						t.Fatal("timed out waiting for published event to reach subscriber")
					}
				})

				t.Run("supervised background task runs and is awaited on shutdown", func(t *testing.T) {
					taskRan := make(chan struct{})
					handle, err := manager.Go(ctx, "e2e-background-task", func(context.Context) error {
						close(taskRan)
						return nil
					})
					require.NoError(t, err)

					select {
					case <-taskRan:
					case <-time.After(2 * time.Second):
						t.Fatal("timed out waiting for background task to run")
					}
					require.NoError(t, handle.Wait())
				})

				// Close the client's pooled connections before shutting down. Since Go
				// 1.27 the client reuses keep-alive connections more aggressively, which
				// can leave a spare, never-used connection in its pool; server-side that
				// connection sits in StateNew, and Server.Shutdown only reaps StateNew
				// connections after a hardcoded ~5s grace -- longer than Serve's
				// shutdown window here, so shutdown would flakily time out.
				client.CloseIdleConnections()
				require.NoError(t, manager.StopModules(ctx))
				assert.Equal(t, modulex.StateStopped, manager.State())

				// The HTTP server was shut down by StopModules cancelling the supervised
				// task; a fresh request must fail rather than hang.
				_, err = client.Get(baseURL + "/healthz")
				assert.Error(t, err, "server should no longer be listening after StopModules")

				spanNames := make(map[string]struct{})
				for _, s := range sr.Ended() {
					spanNames[s.Name()] = struct{}{}
				}
				assert.Contains(t, spanNames, "InitModules")
				assert.Contains(t, spanNames, fmt.Sprintf("InitModule:%s", mod.Name()))
				assert.Contains(t, spanNames, "StopModules")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

type e2eDepModule struct {
	modulex.BaseModule
	name    string
	deps    []string
	initFn  func(context.Context, modulex.Registry) error
	startFn func(context.Context) error
	stopFn  func(context.Context) error
	stopped *atomic.Int32
}

func (m *e2eDepModule) Name() string        { return m.name }
func (m *e2eDepModule) DependsOn() []string { return m.deps }
func (m *e2eDepModule) Init(ctx context.Context, reg modulex.Registry) error {
	if m.initFn != nil {
		return m.initFn(ctx, reg)
	}
	return m.BaseModule.Init(ctx, reg)
}
func (m *e2eDepModule) Start(ctx context.Context) error {
	if m.startFn != nil {
		return m.startFn(ctx)
	}
	return m.BaseModule.Start(ctx)
}
func (m *e2eDepModule) Stop(ctx context.Context) error {
	if m.stopped != nil {
		m.stopped.Add(1)
	}
	if m.stopFn != nil {
		return m.stopFn(ctx)
	}
	return m.BaseModule.Stop(ctx)
}

func TestEndToEnd_DiagnosticsConfigAndTaskSupervision(t *testing.T) {
	type appCfg struct {
		Port int
	}
	var taskErrCalls atomic.Int32
	mgr, err := modulex.NewManager(
		modulex.WithTypedConfig(appCfg{Port: 9090}),
		modulex.WithPanicPolicy(modulex.PanicPolicyLog),
		modulex.WithTaskErrorHandler(func(_ context.Context, _ string, _ error) {
			taskErrCalls.Add(1)
		}),
	)
	require.NoError(t, err)
	require.NotNil(t, mgr.Logger())

	// Exercise default noopEventBus and noopTracer paths.
	ctx := context.Background()
	require.NoError(t, mgr.EventBus().Publish(ctx, "noop.topic", []byte("hi")))
	require.NoError(t, mgr.EventBus().Subscribe(ctx, "noop.topic", func(context.Context, []byte) error { return nil }))

	// Exercise typed config + wire key.
	var cfg appCfg
	require.NoError(t, mgr.GetConfig(&cfg))
	assert.Equal(t, 9090, cfg.Port)
	var wrongTarget int
	require.ErrorIs(t, mgr.GetConfig(&wrongTarget), modulex.ErrConfigTypeMismatch)

	key := modulex.NewKey[string]("greeting")
	assert.Equal(t, "greeting", key.Name())
	require.NoError(t, modulex.Provide(mgr, key, "hello"))
	gotVal, err := modulex.Resolve(mgr, key)
	require.NoError(t, err)
	assert.Equal(t, "hello", gotVal)

	// Exercise multi-module DAG, BaseModule, StartFunc, ExportDAG, Diagnostics, ModuleContract.
	var starterRan atomic.Bool
	modA := &e2eDepModule{name: "alpha [core]"}
	modB := modulex.StartFunc("beta", func(context.Context) error {
		starterRan.Store(true)
		return nil
	}, " alpha [core] ")
	baseMod := modulex.BaseModule{ModuleName: "base"}
	assert.Equal(t, "base", baseMod.Name())
	assert.Nil(t, baseMod.DependsOn())
	require.NoError(t, baseMod.Init(ctx, mgr))
	require.NoError(t, baseMod.Start(ctx))
	require.NoError(t, baseMod.Stop(ctx))

	require.NoError(t, mgr.RegisterModule(modA))
	require.NoError(t, mgr.RegisterModule(modB))
	require.NoError(t, mgr.RegisterHealthCheck("db", func(context.Context) error { return nil }))
	require.NoError(t, mgr.RegisterReadinessCheck("cache", func(context.Context) error { return nil }))

	dag := mgr.ExportDAG()
	assert.Contains(t, dag, "graph TD")
	contract := mgr.ModuleContract()
	assert.Len(t, contract.Modules, 2)

	require.NoError(t, mgr.InitModules(ctx))
	require.NoError(t, mgr.StartModules(ctx))
	assert.True(t, starterRan.Load())

	// Exercise supervised task failure + panic recovery + TaskHandle methods.
	failHandle, err := mgr.Go(ctx, "failing-task", func(context.Context) error {
		return errors.New("boom")
	})
	require.NoError(t, err)
	assert.Equal(t, "failing-task", failHandle.Name())
	require.Error(t, failHandle.Wait())
	assert.True(t, failHandle.Done())
	assert.Error(t, failHandle.Err())

	panicHandle, err := mgr.Go(ctx, "panicking-task", func(context.Context) error {
		panic("kaboom")
	})
	require.NoError(t, err)
	require.ErrorIs(t, panicHandle.Wait(), modulex.ErrTaskPanic)

	// Zero-value TaskHandle Wait returns ErrTaskHandleNotStarted.
	var zeroHandle modulex.TaskHandle
	assert.ErrorIs(t, zeroHandle.Wait(), modulex.ErrTaskHandleNotStarted)

	// Diagnostics snapshot while a task is in-flight, plus empty/self-dependency & String checks.
	inFlightStarted := make(chan struct{})
	inFlightRelease := make(chan struct{})
	inFlightHandle, err := mgr.Go(ctx, "in-flight-task", func(ctx context.Context) error {
		close(inFlightStarted)
		select {
		case <-inFlightRelease:
			return nil
		case <-ctx.Done():
			return errors.Join(ctx.Err(), fmt.Errorf("wrapped: %w", ctx.Err()))
		}
	})
	require.NoError(t, err)
	<-inFlightStarted

	diag := mgr.Diagnostics()
	assert.Equal(t, modulex.StateRunning.String(), diag.State)
	assert.NotEmpty(t, diag.Services)
	assert.NotEmpty(t, diag.Tasks)
	assert.NotEmpty(t, diag.HealthChecks)
	assert.NotEmpty(t, diag.ReadinessChecks)
	close(inFlightRelease)
	require.NoError(t, inFlightHandle.Wait())

	// Enum String & DurableSubscribeOption coverage.
	for _, st := range []modulex.LifecycleState{
		modulex.StateConfiguring,
		modulex.StateInitializing,
		modulex.StateInitialized,
		modulex.StateStarting,
		modulex.StateRunning,
		modulex.StateStopping,
		modulex.StateStopped,
		modulex.LifecycleState(99),
	} {
		assert.NotEmpty(t, st.String())
	}
	assert.Equal(t, "ack", modulex.Ack.String())
	assert.Equal(t, "nack", modulex.Nack.String())
	assert.Equal(t, "dead_letter", modulex.DeadLetter.String())
	assert.Equal(t, "unknown", modulex.AckDecision(99).String())
	assert.Equal(t, "replay_all", modulex.ReplayAll.String())
	assert.Equal(t, "replay_new", modulex.ReplayNew.String())
	assert.Equal(t, "unknown", modulex.ReplayPolicy(99).String())
	var dOpts modulex.DurableSubscribeOptions
	modulex.WithConsumerName("e2e-consumer")(&dOpts)
	modulex.WithReplayPolicy(modulex.ReplayAll)(&dOpts)

	// Exercise a task cancelled by StopModules returning joined/wrapped context.Canceled (onlyCanceled).
	cancelStarted := make(chan struct{})
	_, err = mgr.Go(ctx, "cancel-on-stop-task", func(ctx context.Context) error {
		close(cancelStarted)
		<-ctx.Done()
		return errors.Join(ctx.Err(), fmt.Errorf("wrapped: %w", ctx.Err()))
	})
	require.NoError(t, err)
	<-cancelStarted

	// StopModules collects task errors and closes noopEventBus.
	stopErr := mgr.StopModules(ctx)
	require.Error(t, stopErr)
	assert.Equal(t, modulex.StateStopped, mgr.State())
	// The task error handler runs after a task's handle finishes and the
	// task leaves m.tasks (tasks.go), so neither Wait nor StopModules
	// orders it before this check.
	assert.Eventually(t, func() bool { return taskErrCalls.Load() >= 2 }, 2*time.Second, 5*time.Millisecond)
	// Idempotent second StopModules returns nil.
	require.NoError(t, mgr.StopModules(ctx))
}

func TestEndToEnd_LifecycleErrorsAndValidation(t *testing.T) {
	ctx := context.Background()

	// Invalid panic policy rejected.
	_, err := modulex.NewManager(modulex.WithPanicPolicy(modulex.PanicPolicy(99)))
	require.ErrorIs(t, err, modulex.ErrInvalidPanicPolicy)

	// No config loader returns ErrNoConfigLoader.
	mgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.ErrorIs(t, mgr.GetConfig(&struct{}{}), modulex.ErrNoConfigLoader)

	// Registration validation errors.
	require.ErrorIs(t, mgr.RegisterModule(nil), modulex.ErrModuleNil)
	require.ErrorIs(t, mgr.RegisterModule(&e2eDepModule{name: " "}), modulex.ErrInvalidModuleName)
	require.ErrorIs(t, mgr.RegisterService(" ", "v"), modulex.ErrInvalidServiceName)
	require.ErrorIs(t, mgr.RegisterService("nil-svc", (*int)(nil)), modulex.ErrServiceNil)
	require.ErrorIs(t, mgr.RegisterService("ok", "v"), nil)
	require.ErrorIs(t, mgr.RegisterService("ok", "v2"), modulex.ErrDuplicateService)
	_, err = mgr.ResolveService("missing")
	require.ErrorIs(t, err, modulex.ErrServiceNotFound)

	intKey := modulex.NewKey[int]("ok")
	_, err = modulex.Resolve(mgr, intKey)
	require.ErrorIs(t, err, modulex.ErrServiceTypeMismatch)
	emptyKey := modulex.NewKey[string]("")
	require.ErrorIs(t, modulex.Provide(mgr, emptyKey, "x"), modulex.ErrInvalidServiceName)
	_, err = modulex.Resolve(mgr, emptyKey)
	require.ErrorIs(t, err, modulex.ErrInvalidServiceName)

	require.ErrorIs(t, mgr.RegisterHealthCheck(" ", func(context.Context) error { return nil }), modulex.ErrInvalidHealthCheckName)
	require.ErrorIs(t, mgr.RegisterHealthCheck("h", nil), modulex.ErrHealthCheckNil)
	require.NoError(t, mgr.RegisterHealthCheck("h", func(context.Context) error { return nil }))
	require.ErrorIs(t, mgr.RegisterHealthCheck("h", func(context.Context) error { return nil }), modulex.ErrDuplicateHealthCheck)

	require.ErrorIs(t, mgr.RegisterReadinessCheck(" ", func(context.Context) error { return nil }), modulex.ErrInvalidReadinessCheckName)
	require.ErrorIs(t, mgr.RegisterReadinessCheck("r", nil), modulex.ErrReadinessCheckNil)
	require.NoError(t, mgr.RegisterReadinessCheck("r", func(context.Context) error { return nil }))
	require.ErrorIs(t, mgr.RegisterReadinessCheck("r", func(context.Context) error { return nil }), modulex.ErrDuplicateReadinessCheck)

	// Duplicate module and missing dependency errors.
	dupMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, dupMgr.RegisterModule(&e2eDepModule{name: "dup"}))
	require.ErrorIs(t, dupMgr.RegisterModule(&e2eDepModule{name: "dup"}), modulex.ErrDuplicateModule)
	require.NoError(t, dupMgr.RegisterModule(&e2eDepModule{name: "needs-missing", deps: []string{"missing"}}))
	require.ErrorIs(t, dupMgr.InitModules(ctx), modulex.ErrDependencyNotFound)

	// Task validation errors.
	_, err = mgr.Go(ctx, " ", func(context.Context) error { return nil })
	require.ErrorIs(t, err, modulex.ErrInvalidTaskName)
	_, err = mgr.Go(ctx, "nil-fn", nil)
	require.ErrorIs(t, err, modulex.ErrTaskFuncNil)

	// Wrong lifecycle state transitions.
	require.ErrorIs(t, mgr.StartModules(ctx), modulex.ErrInvalidLifecycleState)

	// Cycle, self-dependency, and empty dependency detection.
	cycleMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, cycleMgr.RegisterModule(&e2eDepModule{name: "a", deps: []string{"b"}}))
	require.NoError(t, cycleMgr.RegisterModule(&e2eDepModule{name: "b", deps: []string{"a"}}))
	require.ErrorIs(t, cycleMgr.InitModules(ctx), modulex.ErrCircularDependency)

	selfMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, selfMgr.RegisterModule(&e2eDepModule{name: "self", deps: []string{"self"}}))
	require.ErrorIs(t, selfMgr.InitModules(ctx), modulex.ErrSelfDependency)

	emptyDepMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, emptyDepMgr.RegisterModule(&e2eDepModule{name: "empty", deps: []string{""}}))
	require.ErrorIs(t, emptyDepMgr.InitModules(ctx), modulex.ErrInvalidDependencyName)

	// Init failure rolls back previously initialized modules.
	var rolledBack atomic.Int32
	initFailMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, initFailMgr.RegisterModule(&e2eDepModule{name: "first", stopped: &rolledBack}))
	require.NoError(t, initFailMgr.RegisterModule(&e2eDepModule{
		name: "second",
		deps: []string{"first"},
		initFn: func(context.Context, modulex.Registry) error {
			return errors.New("init boom")
		},
	}))
	require.Error(t, initFailMgr.InitModules(ctx))
	assert.Equal(t, int32(1), rolledBack.Load())
	assert.Equal(t, modulex.StateStopped, initFailMgr.State())

	// Start failure rolls back all initialized modules (including Stop errors).
	var startRolledBack atomic.Int32
	startFailMgr, err := modulex.NewManager()
	require.NoError(t, err)
	require.NoError(t, startFailMgr.RegisterModule(&e2eDepModule{
		name:    "first",
		stopped: &startRolledBack,
		stopFn:  func(context.Context) error { return errors.New("stop boom") },
	}))
	require.NoError(t, startFailMgr.RegisterModule(&e2eDepModule{
		name:    "second",
		deps:    []string{"first"},
		stopped: &startRolledBack,
		startFn: func(context.Context) error { return errors.New("start boom") },
	}))
	require.NoError(t, startFailMgr.InitModules(ctx))
	err = startFailMgr.StartModules(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop boom")
	assert.Equal(t, int32(2), startRolledBack.Load())
	assert.Equal(t, modulex.StateStopped, startFailMgr.State())
}
