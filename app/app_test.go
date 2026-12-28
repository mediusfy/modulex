package app_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/app"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// recordingModule is a minimal modulex.Module that records Init/Start/Stop
// invocations and supports an optional Init hook and an artificial Stop
// delay, used to exercise app.Run's lifecycle wiring.
type recordingModule struct {
	name      string
	deps      []string
	stopDelay time.Duration
	onInit    func(reg modulex.Registry)
	initErr   error
	startedCh chan struct{}

	mu     sync.Mutex
	events []string
}

func (m *recordingModule) Name() string        { return m.name }
func (m *recordingModule) DependsOn() []string { return m.deps }

func (m *recordingModule) Init(_ context.Context, reg modulex.Registry) error {
	m.record("init")
	if m.onInit != nil {
		m.onInit(reg)
	}
	return m.initErr
}

func (m *recordingModule) Start(context.Context) error {
	m.record("start")
	if m.startedCh != nil {
		close(m.startedCh)
	}
	return nil
}

func (m *recordingModule) Stop(ctx context.Context) error {
	if m.stopDelay > 0 {
		select {
		case <-time.After(m.stopDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.record("stop")
	return nil
}

func (m *recordingModule) record(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
}

func (m *recordingModule) Events() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestRun_FullLifecycle(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				mod := &recordingModule{name: "mod-a", startedCh: make(chan struct{})}

				var mgr *modulex.Manager
				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(newTestLogger(), nil, []modulex.Module{mod},
						app.WithContext(ctx),
						app.WithSetup(func(m *modulex.Manager) error {
							mgr = m
							return nil
						}),
					)
				}()

				select {
				case <-mod.startedCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				cancel()

				select {
				case err := <-runErr:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}

				assert.Equal(t, []string{"init", "start", "stop"}, mod.Events())
				require.NotNil(t, mgr)
				assert.Equal(t, modulex.StateStopped, mgr.State())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_NilLoggerUsesDefaultLogger(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				mod := &recordingModule{name: "nil-logger", startedCh: make(chan struct{})}
				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(nil, nil, []modulex.Module{mod}, app.WithContext(ctx))
				}()

				select {
				case <-mod.startedCh:
					cancel()
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				select {
				case err := <-runErr:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_ManagerConstructionFailure(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				err := app.Run(newTestLogger(), nil, nil,
					app.WithManagerOptions(modulex.WithPanicPolicy(modulex.PanicPolicy(99))),
				)
				require.Error(t, err)
				assert.ErrorIs(t, err, modulex.ErrInvalidPanicPolicy)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_RegisterModuleFailure(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				modA := &recordingModule{name: "dup"}
				modB := &recordingModule{name: "dup"}

				err := app.Run(newTestLogger(), nil, []modulex.Module{modA, modB})
				require.Error(t, err)
				assert.ErrorIs(t, err, modulex.ErrDuplicateModule)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// fakeEventBus is a minimal modulex.EventBus used to prove app.Run cleans up
// a resource that was already constructed via WithManagerOptions when a
// later setup or module-registration failure causes Run to exit early.
type fakeEventBus struct {
	mu         sync.Mutex
	closeCount int
}

func (b *fakeEventBus) Publish(context.Context, string, []byte) error { return nil }
func (b *fakeEventBus) Subscribe(context.Context, string, modulex.EventHandler) error {
	return nil
}
func (b *fakeEventBus) Close(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeCount++
	return nil
}
func (b *fakeEventBus) CloseCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeCount
}

// TestRun_SetupFailureRunsCleanup is a regression test for a bug where Run
// returned immediately on a WithSetup failure, before its cleanup defer was
// even registered (the defer was declared after the setup call), so a
// resource already constructed via WithManagerOptions (here, an EventBus)
// and any registered pre/post-stop hooks were never invoked at all on this
// path.
func TestRun_SetupFailureRunsCleanup(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				eb := &fakeEventBus{}
				setupErr := errors.New("setup boom")

				var mu sync.Mutex
				var order []string
				record := func(name string) func(context.Context) error {
					return func(context.Context) error {
						mu.Lock()
						order = append(order, name)
						mu.Unlock()
						return nil
					}
				}

				err := app.Run(newTestLogger(), nil, nil,
					app.WithManagerOptions(modulex.WithEventBus(eb)),
					app.WithSetup(func(*modulex.Manager) error { return setupErr }),
					app.WithPreStop(record("pre")),
					app.WithPostStop(record("post")),
				)

				require.Error(t, err)
				assert.ErrorIs(t, err, setupErr)

				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"pre", "post"}, order, "pre/post-stop hooks must run even when WithSetup fails")
				assert.Equal(t, 1, eb.CloseCount(), "the event bus constructed via WithManagerOptions must be closed on a setup failure")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestRun_RegisterModuleFailureRunsCleanup is the module-registration
// analogue of TestRun_SetupFailureRunsCleanup: a duplicate module name used
// to make Run return before its cleanup defer was registered, so neither
// the pre/post-stop hooks nor an already-constructed EventBus were ever
// touched.
func TestRun_RegisterModuleFailureRunsCleanup(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				eb := &fakeEventBus{}
				modA := &recordingModule{name: "dup"}
				modB := &recordingModule{name: "dup"}

				var mu sync.Mutex
				var order []string
				record := func(name string) func(context.Context) error {
					return func(context.Context) error {
						mu.Lock()
						order = append(order, name)
						mu.Unlock()
						return nil
					}
				}

				err := app.Run(newTestLogger(), nil, []modulex.Module{modA, modB},
					app.WithManagerOptions(modulex.WithEventBus(eb)),
					app.WithPreStop(record("pre")),
					app.WithPostStop(record("post")),
				)

				require.Error(t, err)
				assert.ErrorIs(t, err, modulex.ErrDuplicateModule)

				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"pre", "post"}, order, "pre/post-stop hooks must run even when module registration fails")
				assert.Equal(t, 1, eb.CloseCount(), "the event bus constructed via WithManagerOptions must be closed on a register failure")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_SetupHookRunsBeforeInit(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				foundMarker := make(chan bool, 1)
				mod := &recordingModule{
					name:      "mod-a",
					startedCh: make(chan struct{}),
					onInit: func(reg modulex.Registry) {
						_, err := reg.ResolveService("setup.marker")
						foundMarker <- err == nil
					},
				}

				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(newTestLogger(), nil, []modulex.Module{mod},
						app.WithContext(ctx),
						app.WithSetup(func(m *modulex.Manager) error {
							return m.RegisterService("setup.marker", "present")
						}),
					)
				}()

				select {
				case ok := <-foundMarker:
					assert.True(t, ok, "setup hook should have registered the service before Init ran")
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module Init")
				}

				// Wait for StartModules to finish before cancelling, otherwise StartModules
				// may race with the cancelled context and return "start cancelled".
				select {
				case <-mod.startedCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				cancel()

				select {
				case err := <-runErr:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_PreStopAndPostStopHooksRunAroundStopModules(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				mod := &recordingModule{name: "mod-a", startedCh: make(chan struct{})}

				var mu sync.Mutex
				var order []string
				record := func(name string) func(context.Context) error {
					return func(context.Context) error {
						mu.Lock()
						order = append(order, name)
						mu.Unlock()
						return nil
					}
				}

				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(newTestLogger(), nil, []modulex.Module{mod},
						app.WithContext(ctx),
						app.WithPreStop(record("pre-1")),
						app.WithPreStop(record("pre-2")),
						app.WithPostStop(record("post-1")),
						app.WithPostStop(record("post-2")),
					)
				}()

				select {
				case <-mod.startedCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				cancel()

				select {
				case err := <-runErr:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}

				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"pre-1", "pre-2", "post-1", "post-2"}, order)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_PostStopHookRunsEvenWhenPreStopAndStopModulesFail(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				mod := &recordingModule{
					name:      "slow-stop",
					startedCh: make(chan struct{}),
					stopDelay: 2 * time.Second,
				}

				preStopErr := errors.New("pre-stop boom")
				postStopRan := make(chan struct{})

				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(newTestLogger(), nil, []modulex.Module{mod},
						app.WithContext(ctx),
						app.WithShutdownTimeout(100*time.Millisecond),
						app.WithPreStop(func(context.Context) error {
							return preStopErr
						}),
						app.WithPostStop(func(context.Context) error {
							close(postStopRan)
							return nil
						}),
					)
				}()

				select {
				case <-mod.startedCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				cancel()

				select {
				case <-postStopRan:
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for post-stop hook to run")
				}

				select {
				case err := <-runErr:
					require.Error(t, err)
					assert.ErrorIs(t, err, preStopErr)
					assert.ErrorIs(t, err, context.DeadlineExceeded)
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestRun_PreStopAndPostStopHooksRunOnInitFailure locks in the documented
// (see WithPreStop/WithPostStop) but easy-to-miss behavior that hooks also
// run on the early-exit cleanup path when InitModules fails, not just on a
// normal shutdown after the application fully started.
func TestRun_PreStopAndPostStopHooksRunOnInitFailure(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				initErr := errors.New("init boom")
				mod := &recordingModule{name: "failing-init", initErr: initErr}

				var mu sync.Mutex
				var order []string
				record := func(name string) func(context.Context) error {
					return func(context.Context) error {
						mu.Lock()
						order = append(order, name)
						mu.Unlock()
						return nil
					}
				}

				err := app.Run(newTestLogger(), nil, []modulex.Module{mod},
					app.WithPreStop(record("pre")),
					app.WithPostStop(record("post")),
				)

				require.Error(t, err)
				assert.ErrorIs(t, err, initErr)

				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"pre", "post"}, order)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestRun_CleanupHookErrorJoinedOnEarlyExit locks in WithPreStop/WithPostStop's
// documented contract that "all errors are joined into Run's return value,"
// including on the early-exit cleanup path triggered by an InitModules
// failure. A prior version of Run only logged the cleanup-path error from its
// deferred runStop() call and never incorporated it into the already-fixed
// return value, so a caller gating exit codes or alerting on Run's return
// value never saw a failed cleanup hook (e.g. a tracer-provider shutdown
// failure) on that path.
func TestRun_CleanupHookErrorJoinedOnEarlyExit(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				initErr := errors.New("init boom")
				preStopErr := errors.New("pre-stop cleanup boom")
				mod := &recordingModule{name: "failing-init", initErr: initErr}

				err := app.Run(newTestLogger(), nil, []modulex.Module{mod},
					app.WithPreStop(func(context.Context) error { return preStopErr }),
				)

				require.Error(t, err)
				assert.ErrorIs(t, err, initErr)
				assert.ErrorIs(t, err, preStopErr)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_ShutdownTimeout(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "scenario",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				mod := &recordingModule{
					name:      "slow-stop",
					startedCh: make(chan struct{}),
					stopDelay: 2 * time.Second,
				}

				runErr := make(chan error, 1)
				go func() {
					runErr <- app.Run(newTestLogger(), nil, []modulex.Module{mod},
						app.WithContext(ctx),
						app.WithShutdownTimeout(100*time.Millisecond),
					)
				}()

				select {
				case <-mod.startedCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for module to start")
				}

				cancel()

				select {
				case err := <-runErr:
					require.Error(t, err)
					assert.ErrorIs(t, err, context.DeadlineExceeded)
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for Run to return")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRun_WithModuleFactory(t *testing.T) {
	t.Run("appends factory modules after WithSetup and before InitModules", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var events []string
		staticMod := &recordingModule{name: "static-mod"}
		factoryMod := &recordingModule{name: "factory-mod", startedCh: make(chan struct{})}

		runErr := make(chan error, 1)
		go func() {
			runErr <- app.Run(newTestLogger(), nil, []modulex.Module{staticMod},
				app.WithContext(ctx),
				app.WithSetup(func(mgr *modulex.Manager) error {
					events = append(events, "setup")
					return mgr.RegisterService("setup.ready", true)
				}),
				app.WithModuleFactory(nil),
				app.WithModuleFactory(func(mgr *modulex.Manager) ([]modulex.Module, error) {
					events = append(events, "factory")
					v, err := mgr.ResolveService("setup.ready")
					if err != nil {
						return nil, err
					}
					if ready, ok := v.(bool); !ok || !ready {
						return nil, errors.New("setup service not ready")
					}
					return []modulex.Module{factoryMod}, nil
				}),
			)
		}()

		select {
		case <-factoryMod.startedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for factory module to start")
		}

		cancel()

		select {
		case err := <-runErr:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Run to return")
		}

		assert.Equal(t, []string{"setup", "factory"}, events)
		assert.Equal(t, []string{"init", "start", "stop"}, staticMod.Events())
		assert.Equal(t, []string{"init", "start", "stop"}, factoryMod.Events())
	})

	t.Run("factory error triggers post-stop cleanup", func(t *testing.T) {
		factoryErr := errors.New("factory boom")
		postStopCalled := false

		err := app.Run(newTestLogger(), nil, nil,
			app.WithModuleFactory(func(*modulex.Manager) ([]modulex.Module, error) {
				return nil, factoryErr
			}),
			app.WithPostStop(func(context.Context) error {
				postStopCalled = true
				return nil
			}),
		)

		require.Error(t, err)
		assert.ErrorIs(t, err, factoryErr)
		assert.True(t, postStopCalled)
	})

	t.Run("nil module returned by factory fails registration", func(t *testing.T) {
		err := app.Run(newTestLogger(), nil, nil,
			app.WithModuleFactory(func(*modulex.Manager) ([]modulex.Module, error) {
				return []modulex.Module{nil}, nil
			}),
		)

		require.Error(t, err)
		assert.ErrorIs(t, err, modulex.ErrModuleNil)
	})
}
