package modulex_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/mocks"
	watermilladapter "github.com/mediusfy/modulex/watermill"
)

func TestMain(m *testing.M) {
	// Some timeout tests intentionally spawn supervised tasks that ignore
	// context cancellation (e.g. blocking forever on a nil channel) in order to
	// force StopModules to time out. Those goroutines never exit by design, so
	// ignore the manager's task-spawning goroutine rather than the specific
	// test helper closures, which all share the same runtime function name.
	goleak.VerifyTestMain(m,
		goleak.IgnoreAnyFunction("github.com/mediusfy/modulex.(*Manager).superviseTask"),
	)
}

type MockConfig struct {
	Value string `json:"value"`
}

type MockDoer interface {
	DoSomething() string
}

type MockServiceImpl struct{}

func (s *MockServiceImpl) DoSomething() string {
	return "mocked"
}

// mockModuleConfig configures a testModule for use in tests.
type mockModuleConfig struct {
	name     string
	deps     []string
	initErr  error
	startErr error
	stopErr  error
	onInit   func(reg modulex.Registry)
	onStart  func()
	onStop   func()
}

// testModule is a test double that implements modulex.Module and the optional
// Starter/Stopper lifecycle capabilities. It is used in place of mockery
// mocks because Start and Stop are no longer part of the base Module interface.
type testModule struct {
	cfg mockModuleConfig
}

func newMockModule(t *testing.T, cfg mockModuleConfig) *testModule {
	return &testModule{cfg: cfg}
}

func (m *testModule) Name() string { return m.cfg.name }

func (m *testModule) DependsOn() []string { return m.cfg.deps }

func (m *testModule) Init(ctx context.Context, reg modulex.Registry) error {
	if m.cfg.onInit != nil {
		m.cfg.onInit(reg)
	}
	return m.cfg.initErr
}

func (m *testModule) Start(ctx context.Context) error {
	if m.cfg.onStart != nil {
		m.cfg.onStart()
	}
	return m.cfg.startErr
}

func (m *testModule) Stop(ctx context.Context) error {
	if m.cfg.onStop != nil {
		m.cfg.onStop()
	}
	return m.cfg.stopErr
}

// initOnlyModule implements only the base Module interface. It is used to assert
// that the manager skips Start and Stop for modules that do not opt into those
// lifecycle capabilities.
type initOnlyModule struct {
	name string
	deps []string
}

func (m *initOnlyModule) Name() string                                 { return m.name }
func (m *initOnlyModule) DependsOn() []string                          { return m.deps }
func (m *initOnlyModule) Init(context.Context, modulex.Registry) error { return nil }

// startOnlyModule implements Module and Starter but not Stopper.
type startOnlyModule struct {
	name    string
	started bool
}

func (m *startOnlyModule) Name() string                                 { return m.name }
func (m *startOnlyModule) DependsOn() []string                          { return nil }
func (m *startOnlyModule) Init(context.Context, modulex.Registry) error { return nil }
func (m *startOnlyModule) Start(context.Context) error                  { m.started = true; return nil }

// stopOnlyModule implements Module and Stopper but not Starter.
type stopOnlyModule struct {
	name    string
	stopped bool
}

func (m *stopOnlyModule) Name() string                                 { return m.name }
func (m *stopOnlyModule) DependsOn() []string                          { return nil }
func (m *stopOnlyModule) Init(context.Context, modulex.Registry) error { return nil }
func (m *stopOnlyModule) Stop(context.Context) error                   { m.stopped = true; return nil }

// InMemoryEventBus is a fake event bus used for integration-style pub/sub
// assertions. It is kept only where the test genuinely needs messages to be
// delivered between publishers and subscribers.
type InMemoryEventBus struct {
	mu          sync.Mutex
	subscribers map[string][]modulex.EventHandler
	published   [][]byte
}

func NewInMemoryEventBus() *InMemoryEventBus {
	return &InMemoryEventBus{
		subscribers: make(map[string][]modulex.EventHandler),
	}
}

func (eb *InMemoryEventBus) Publish(ctx context.Context, topic string, payload []byte) error {
	eb.mu.Lock()
	handlers := eb.subscribers[topic]
	eb.published = append(eb.published, payload)
	eb.mu.Unlock()

	for _, h := range handlers {
		_ = h(ctx, payload)
	}
	return nil
}

func (eb *InMemoryEventBus) Subscribe(ctx context.Context, topic string, handler modulex.EventHandler) error {
	eb.mu.Lock()
	defer eb.mu.Unlock()
	eb.subscribers[topic] = append(eb.subscribers[topic], handler)
	return nil
}

func (eb *InMemoryEventBus) Close(ctx context.Context) error {
	eb.mu.Lock()
	defer eb.mu.Unlock()
	eb.subscribers = make(map[string][]modulex.EventHandler)
	return nil
}

func newTestManager(eb modulex.EventBus) *modulex.Manager {
	logger := slog.New(slog.DiscardHandler)
	mgr, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger))
	if err != nil {
		panic(err)
	}
	return mgr
}

func TestNewManagerConstructorValidation(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "nil event bus defaults to a no-op implementation", run: func(t *testing.T) {
			manager, err := modulex.NewManager(modulex.WithLogger(logger))
			require.NoError(t, err)
			require.NotNil(t, manager)

			eb := manager.EventBus()
			require.NotNil(t, eb)
			assert.NoError(t, eb.Publish(context.Background(), "topic", []byte("payload")))
			assert.NoError(t, eb.Subscribe(context.Background(), "topic", func(context.Context, []byte) error { return nil }))
			assert.NoError(t, eb.Close(context.Background()))
		}},

		{name: "valid explicit event bus is retained", run: func(t *testing.T) {
			mockEB := mocks.NewMockEventBus(t)
			manager, err := modulex.NewManager(modulex.WithEventBus(mockEB), modulex.WithLogger(logger))
			require.NoError(t, err)
			assert.Same(t, mockEB, manager.EventBus())
		}},

		{name: "nil logger falls back to slog.Default", run: func(t *testing.T) {
			manager, err := modulex.NewManager()
			require.NoError(t, err)
			require.NotNil(t, manager.Logger())
		}},

		{name: "invalid panic policy is rejected", run: func(t *testing.T) {
			manager, err := modulex.NewManager(modulex.WithLogger(logger), modulex.WithPanicPolicy(modulex.PanicPolicy(99)))
			require.Nil(t, manager)
			require.ErrorIs(t, err, modulex.ErrInvalidPanicPolicy)
		}},

		{name: "valid panic policies are accepted", run: func(t *testing.T) {
			for _, policy := range []modulex.PanicPolicy{modulex.PanicPolicyLog, modulex.PanicPolicyPropagate} {
				manager, err := modulex.NewManager(modulex.WithLogger(logger), modulex.WithPanicPolicy(policy))
				require.NoError(t, err)
				require.NotNil(t, manager)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestManagerLifecycleAndWiring(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "manager lifecycle and wiring", run: func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)

			configLoader := func(target any) error {
				cfg, ok := target.(*MockConfig)
				if !ok {
					return errors.New("invalid config type")
				}
				cfg.Value = "test-value"
				return nil
			}

			mockEB := mocks.NewMockEventBus(t)
			mockEB.On("Close", mock.Anything).Return(nil).Maybe()

			manager, err := modulex.NewManager(modulex.WithEventBus(mockEB), modulex.WithLogger(logger), modulex.WithConfigLoader(configLoader))
			require.NoError(t, err)

			var initSeq, startSeq, stopSeq []string
			modA := newMockModule(t, mockModuleConfig{
				name: "module-a",
				onInit: func(reg modulex.Registry) {
					initSeq = append(initSeq, "module-a")
					_ = reg.RegisterService("module-a.Service", &MockServiceImpl{})
				},
				onStart: func() { startSeq = append(startSeq, "module-a") },
				onStop:  func() { stopSeq = append(stopSeq, "module-a") },
			})
			modB := newMockModule(t, mockModuleConfig{
				name: "module-b",
				deps: []string{"module-a"},
				onInit: func(reg modulex.Registry) {
					initSeq = append(initSeq, "module-b")
				},
				onStart: func() { startSeq = append(startSeq, "module-b") },
				onStop:  func() { stopSeq = append(stopSeq, "module-b") },
			})

			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.RegisterModule(modA))

			// 1. Initialize modules
			ctx := context.Background()
			err = manager.InitModules(ctx)
			require.NoError(t, err)

			assert.Equal(t, []string{"module-a", "module-b"}, initSeq)

			// Verify service registration and resolution
			svc, err := manager.ResolveService("module-a.Service")
			require.NoError(t, err)
			mockSvc, ok := svc.(MockDoer)
			require.True(t, ok)
			assert.Equal(t, "mocked", mockSvc.DoSomething())

			// Verify service not found error
			_, err = manager.ResolveService("non-existent")
			assert.ErrorIs(t, err, modulex.ErrServiceNotFound)

			// Verify registry locking after initialization
			err = manager.RegisterService("late.Service", &MockServiceImpl{})
			assert.ErrorIs(t, err, modulex.ErrRegistryLocked)

			// 2. Start modules
			err = manager.StartModules(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{"module-a", "module-b"}, startSeq)

			// 3. Stop modules
			err = manager.StopModules(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{"module-b", "module-a"}, stopSeq)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestManagerImplementsCapabilityInterfaces(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "manager implements capability interfaces", run: func(t *testing.T) {
			manager := newTestManager(nil)

			// Compile-time assertions that Manager implements the narrower capability
			// interfaces as well as the full Registry composite.
			var _ modulex.ServiceRegisterer = manager
			var _ modulex.ServiceResolver = manager
			var _ modulex.ServiceRegistry = manager
			var _ modulex.EventBusProvider = manager
			var _ modulex.ConfigProvider = manager
			var _ modulex.LoggerProvider = manager
			var _ modulex.TaskSpawner = manager
			var _ modulex.HealthCheckRegisterer = manager
			var _ modulex.HealthCheckProvider = manager
			var _ modulex.ReadinessRegisterer = manager
			var _ modulex.ReadinessProvider = manager
			var _ modulex.Registry = manager
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestManager_GetConfigConcurrentAccess(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "manager  get config concurrent access", run: func(t *testing.T) {
			configLoader := func(target any) error {
				cfg, ok := target.(*MockConfig)
				if !ok {
					return errors.New("invalid config type")
				}
				cfg.Value = "concurrent-value"
				return nil
			}

			manager, err := modulex.NewManager(modulex.WithConfigLoader(configLoader))
			require.NoError(t, err)

			const n = 100
			var wg sync.WaitGroup
			wg.Add(n)
			for i := 0; i < n; i++ {
				go func() {
					defer wg.Done()
					var cfg MockConfig
					require.NoError(t, manager.GetConfig(&cfg))
					assert.Equal(t, "concurrent-value", cfg.Value)
				}()
			}
			wg.Wait()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRegisterHealthCheckValidation(t *testing.T) {
	tests := []struct {
		name       string
		act        func(t *testing.T, manager *modulex.Manager) error
		wantErr    error
		wantErrSub string
	}{
		{
			name: "duplicate health check name",
			act: func(t *testing.T, manager *modulex.Manager) error {
				require.NoError(t, manager.RegisterHealthCheck("db", func(context.Context) error { return nil }))
				return manager.RegisterHealthCheck("db", func(context.Context) error { return nil })
			},
			wantErr:    modulex.ErrDuplicateHealthCheck,
			wantErrSub: `health check already registered: "db"`,
		},
		{
			name:       "empty health check name",
			act:        func(_ *testing.T, manager *modulex.Manager) error { return manager.RegisterHealthCheck(" ", nil) },
			wantErr:    modulex.ErrInvalidHealthCheckName,
			wantErrSub: "health check name must not be empty",
		},
		{
			name:       "nil health check function",
			act:        func(_ *testing.T, manager *modulex.Manager) error { return manager.RegisterHealthCheck("db", nil) },
			wantErr:    modulex.ErrHealthCheckNil,
			wantErrSub: "health check function must not be nil",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			err := tt.act(t, manager)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.ErrorContains(t, err, tt.wantErrSub)
		})
	}
}

// TestRegisterHealthCheckNilRejectedNeverStored is a regression test: a nil
// health check must not merely produce an error, it must never reach
// Manager.healthChecks at all, so that no caller iterating HealthChecks()
// can ever observe (and potentially call, causing a nil-func-call panic) a
// registered nil check. Previously RegisterHealthCheck accepted a nil check
// with no error at all -- httpx worked around this defensively, but any
// consumer that did not would panic when invoking a stored nil check.
func TestRegisterHealthCheckNilRejectedNeverStored(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "register health check nil rejected never stored", run: func(t *testing.T) {
			manager := newTestManager(nil)

			err := manager.RegisterHealthCheck("db", nil)
			require.ErrorIs(t, err, modulex.ErrHealthCheckNil)

			checks := manager.HealthChecks()
			_, exists := checks["db"]
			assert.False(t, exists, "a rejected nil health check must not appear in HealthChecks()")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestHealthChecksDefaultsToEmptyMap(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "health checks defaults to empty map", run: func(t *testing.T) {
			manager := newTestManager(nil)

			checks := manager.HealthChecks()
			assert.NotNil(t, checks)
			assert.Empty(t, checks)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestHealthChecksReturnsDefensiveCopy(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "health checks returns defensive copy", run: func(t *testing.T) {
			manager := newTestManager(nil)
			require.NoError(t, manager.RegisterHealthCheck("db", func(context.Context) error { return nil }))

			checks := manager.HealthChecks()
			checks["injected"] = func(context.Context) error { return nil }

			assert.Len(t, manager.HealthChecks(), 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestConcurrentHealthCheckRegistration(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "concurrent health check registration", run: func(t *testing.T) {
			manager := newTestManager(nil)

			const n = 100
			var wg sync.WaitGroup
			wg.Add(n)

			for i := 0; i < n; i++ {
				go func(i int) {
					defer wg.Done()
					name := fmt.Sprintf("check-%d", i)
					require.NoError(t, manager.RegisterHealthCheck(name, func(context.Context) error { return nil }))
				}(i)
			}

			wg.Wait()

			assert.Len(t, manager.HealthChecks(), n)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRegisterReadinessCheckValidation(t *testing.T) {
	tests := []struct {
		name       string
		act        func(t *testing.T, manager *modulex.Manager) error
		wantErr    error
		wantErrSub string
	}{
		{
			name: "duplicate readiness check name",
			act: func(t *testing.T, manager *modulex.Manager) error {
				require.NoError(t, manager.RegisterReadinessCheck("cache", func(context.Context) error { return nil }))
				return manager.RegisterReadinessCheck("cache", func(context.Context) error { return nil })
			},
			wantErr:    modulex.ErrDuplicateReadinessCheck,
			wantErrSub: `readiness check already registered: "cache"`,
		},
		{
			name:       "empty readiness check name",
			act:        func(_ *testing.T, manager *modulex.Manager) error { return manager.RegisterReadinessCheck(" ", nil) },
			wantErr:    modulex.ErrInvalidReadinessCheckName,
			wantErrSub: "readiness check name must not be empty",
		},
		{
			name: "nil readiness check function",
			act: func(_ *testing.T, manager *modulex.Manager) error {
				return manager.RegisterReadinessCheck("cache", nil)
			},
			wantErr:    modulex.ErrReadinessCheckNil,
			wantErrSub: "readiness check function must not be nil",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			err := tt.act(t, manager)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.ErrorContains(t, err, tt.wantErrSub)
		})
	}
}

// TestRegisterReadinessCheckNilRejectedNeverStored mirrors
// TestRegisterHealthCheckNilRejectedNeverStored for RegisterReadinessCheck.
func TestRegisterReadinessCheckNilRejectedNeverStored(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "register readiness check nil rejected never stored", run: func(t *testing.T) {
			manager := newTestManager(nil)

			err := manager.RegisterReadinessCheck("cache", nil)
			require.ErrorIs(t, err, modulex.ErrReadinessCheckNil)

			checks := manager.ReadinessChecks()
			_, exists := checks["cache"]
			assert.False(t, exists, "a rejected nil readiness check must not appear in ReadinessChecks()")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestReadinessChecksDefaultsToEmptyMap(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "readiness checks defaults to empty map", run: func(t *testing.T) {
			manager := newTestManager(nil)

			checks := manager.ReadinessChecks()
			assert.NotNil(t, checks)
			assert.Empty(t, checks)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestReadinessChecksReturnsDefensiveCopy(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "readiness checks returns defensive copy", run: func(t *testing.T) {
			manager := newTestManager(nil)
			require.NoError(t, manager.RegisterReadinessCheck("cache", func(context.Context) error { return nil }))

			checks := manager.ReadinessChecks()
			checks["injected"] = func(context.Context) error { return nil }

			assert.Len(t, manager.ReadinessChecks(), 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestConcurrentReadinessCheckRegistration(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "concurrent readiness check registration", run: func(t *testing.T) {
			manager := newTestManager(nil)

			const n = 100
			var wg sync.WaitGroup
			wg.Add(n)

			for i := 0; i < n; i++ {
				go func(i int) {
					defer wg.Done()
					name := fmt.Sprintf("check-%d", i)
					require.NoError(t, manager.RegisterReadinessCheck(name, func(context.Context) error { return nil }))
				}(i)
			}

			wg.Wait()

			assert.Len(t, manager.ReadinessChecks(), n)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestHealthAndReadinessChecksAreIndependent asserts that registering a check
// under the same name in both the health and readiness namespaces does not
// collide - they are tracked separately because they answer different
// questions (liveness vs readiness).
func TestHealthAndReadinessChecksAreIndependent(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "health and readiness checks are independent", run: func(t *testing.T) {
			manager := newTestManager(nil)

			require.NoError(t, manager.RegisterHealthCheck("db", func(context.Context) error { return nil }))
			require.NoError(t, manager.RegisterReadinessCheck("db", func(context.Context) error { return nil }))

			assert.Len(t, manager.HealthChecks(), 1)
			assert.Len(t, manager.ReadinessChecks(), 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestCircularDependencyDetection(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "circular dependency detection", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{name: "module-a", deps: []string{"module-b"}})
			modB := newMockModule(t, mockModuleConfig{name: "module-b", deps: []string{"module-a"}})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))

			err := manager.InitModules(context.Background())
			assert.ErrorIs(t, err, modulex.ErrCircularDependency)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestEventBusIntegration(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "event bus integration", run: func(t *testing.T) {
			manager := newTestManager(NewInMemoryEventBus())

			var received []byte
			err := manager.EventBus().Subscribe(context.Background(), "test.topic", func(ctx context.Context, payload []byte) error {
				received = payload
				return nil
			})
			require.NoError(t, err)

			err = manager.EventBus().Publish(context.Background(), "test.topic", []byte("hello"))
			require.NoError(t, err)

			assert.Equal(t, []byte("hello"), received)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestWatermillEventBusIntegration(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "watermill event bus integration", run: func(t *testing.T) {
			eb := watermilladapter.NewEventBus(10, false, false)
			defer func() { _ = eb.Close(context.Background()) }()

			manager := newTestManager(eb)

			var wg sync.WaitGroup
			wg.Add(1)

			var received []byte
			err := manager.EventBus().Subscribe(context.Background(), "watermill.topic", func(ctx context.Context, payload []byte) error {
				received = payload
				wg.Done()
				return nil
			})
			require.NoError(t, err)

			err = manager.EventBus().Publish(context.Background(), "watermill.topic", []byte("watermill-data"))
			require.NoError(t, err)

			wg.Wait()
			assert.Equal(t, []byte("watermill-data"), received)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRegisterModuleValidation(t *testing.T) {
	tests := []struct {
		name      string
		act       func(t *testing.T, manager *modulex.Manager) error
		wantErr   error
		wantState modulex.LifecycleState
	}{
		{
			name: "nil module",
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.RegisterModule(nil)
			},
			wantErr:   modulex.ErrModuleNil,
			wantState: modulex.StateConfiguring,
		},
		{
			name:      "empty module name",
			act:       registerNamedModuleAct(""),
			wantErr:   modulex.ErrInvalidModuleName,
			wantState: modulex.StateConfiguring,
		},
		{
			name:      "whitespace module name",
			act:       registerNamedModuleAct("   "),
			wantErr:   modulex.ErrInvalidModuleName,
			wantState: modulex.StateConfiguring,
		},
		{
			name: "duplicate module name",
			act: func(t *testing.T, manager *modulex.Manager) error {
				mod := newMockModule(t, mockModuleConfig{name: "module-a"})
				require.NoError(t, manager.RegisterModule(mod))

				return manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a"}))
			},
			wantErr:   modulex.ErrDuplicateModule,
			wantState: modulex.StateConfiguring,
		},
		{
			name: "module registration after init",
			act: func(t *testing.T, manager *modulex.Manager) error {
				mod := newMockModule(t, mockModuleConfig{name: "module-a"})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))

				return manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-b"}))
			},
			wantErr:   modulex.ErrRegistryLocked,
			wantState: modulex.StateInitialized,
		},
		{
			name: "module registration during init",
			act: func(t *testing.T, manager *modulex.Manager) error {
				blocking := make(chan struct{})
				resume := make(chan struct{})

				modA := newMockModule(t, mockModuleConfig{
					name: "module-a",
					onInit: func(reg modulex.Registry) {
						close(blocking)
						<-resume
					},
				})
				require.NoError(t, manager.RegisterModule(modA))

				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = manager.InitModules(context.Background())
				}()

				<-blocking // wait until InitModules is inside module A's Init
				err := manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-b"}))

				close(resume)
				wg.Wait()

				return err
			},
			wantErr:   modulex.ErrRegistryLocked,
			wantState: modulex.StateInitialized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			err := tt.act(t, manager)
			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantState, manager.State())
		})
	}
}

func TestRegisterServiceValidation(t *testing.T) {
	tests := []struct {
		name    string
		act     func(t *testing.T, manager *modulex.Manager) error
		wantErr error
	}{
		{
			name: "empty service name",
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.RegisterService("", &MockServiceImpl{})
			},
			wantErr: modulex.ErrInvalidServiceName,
		},
		{
			name: "duplicate service key",
			act: func(t *testing.T, manager *modulex.Manager) error {
				require.NoError(t, manager.RegisterService("svc", &MockServiceImpl{}))

				return manager.RegisterService("svc", &MockServiceImpl{})
			},
			wantErr: modulex.ErrDuplicateService,
		},
		{
			name: "whitespace service name",
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.RegisterService("   ", &MockServiceImpl{})
			},
			wantErr: modulex.ErrInvalidServiceName,
		},
		{
			name: "nil service instance",
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.RegisterService("nil-svc", nil)
			},
			wantErr: modulex.ErrServiceNil,
		},
		{
			name: "typed-nil pointer service instance",
			act: func(t *testing.T, manager *modulex.Manager) error {
				// A non-nil interface{} wrapping a nil concrete pointer must
				// still be rejected: a literal `svc == nil` check would miss
				// this (the interface value itself is not nil), letting a
				// later ResolveService caller dereference a nil pointer.
				var svc *MockServiceImpl
				return manager.RegisterService("typed-nil-svc", svc)
			},
			wantErr: modulex.ErrServiceNil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			err := tt.act(t, manager)
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestSelfDependencyDetection(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "self dependency detection", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{name: "module-a", deps: []string{"module-a"}})
			require.NoError(t, manager.RegisterModule(modA))

			err := manager.InitModules(context.Background())
			assert.ErrorIs(t, err, modulex.ErrSelfDependency)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestUnknownDependencyDetection(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "unknown dependency detection", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{name: "module-a", deps: []string{"missing-module"}})
			require.NoError(t, manager.RegisterModule(modA))

			err := manager.InitModules(context.Background())
			assert.ErrorIs(t, err, modulex.ErrDependencyNotFound)
			assert.ErrorContains(t, err, "missing-module")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestCircularDependencyReportsPath(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "circular dependency reports path", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{name: "module-a", deps: []string{"module-b"}})
			modB := newMockModule(t, mockModuleConfig{name: "module-b", deps: []string{"module-c"}})
			modC := newMockModule(t, mockModuleConfig{name: "module-c", deps: []string{"module-a"}})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.RegisterModule(modC))

			err := manager.InitModules(context.Background())
			require.ErrorIs(t, err, modulex.ErrCircularDependency)
			assert.ErrorContains(t, err, "module-a")
			assert.ErrorContains(t, err, "module-b")
			assert.ErrorContains(t, err, "module-c")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRegistrationOrderTieBreak(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "registration order tie break", run: func(t *testing.T) {
			manager := newTestManager(nil)

			var order []string
			modA := newOrderRecordingModule(t, &order, "module-a")
			modB := newOrderRecordingModule(t, &order, "module-b")
			modC := newOrderRecordingModule(t, &order, "module-c")

			// Register in a specific order; independent modules should initialize in that order.
			require.NoError(t, manager.RegisterModule(modC))
			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))

			require.NoError(t, manager.InitModules(context.Background()))
			assert.Equal(t, []string{"module-c", "module-a", "module-b"}, order)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestDependencyOrderOverridesRegistrationOrder(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "dependency order overrides registration order", run: func(t *testing.T) {
			manager := newTestManager(nil)

			var order []string
			modA := newOrderRecordingModule(t, &order, "module-a")
			modB := newOrderRecordingModule(t, &order, "module-b", "module-a")

			// Register dependent module first.
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.RegisterModule(modA))

			require.NoError(t, manager.InitModules(context.Background()))
			assert.Equal(t, []string{"module-a", "module-b"}, order)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestGraphValidationTable(t *testing.T) {
	tests := []struct {
		name    string
		modules []struct {
			name string
			deps []string
		}
		wantErr   error
		wantOrder []string
	}{
		{
			name: "simple chain",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: nil},
				{name: "b", deps: []string{"a"}},
				{name: "c", deps: []string{"b"}},
			},
			wantErr:   nil,
			wantOrder: []string{"a", "b", "c"},
		},
		{
			name: "self dependency",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{"a"}},
			},
			wantErr: modulex.ErrSelfDependency,
		},
		{
			name: "missing dependency",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{"missing"}},
			},
			wantErr: modulex.ErrDependencyNotFound,
		},
		{
			name: "empty dependency name",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{""}},
			},
			wantErr: modulex.ErrInvalidDependencyName,
		},
		{
			name: "whitespace dependency name",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{"   "}},
			},
			wantErr: modulex.ErrInvalidDependencyName,
		},
		{
			name: "two node cycle",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{"b"}},
				{name: "b", deps: []string{"a"}},
			},
			wantErr: modulex.ErrCircularDependency,
		},
		{
			name: "three node cycle",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: []string{"b"}},
				{name: "b", deps: []string{"c"}},
				{name: "c", deps: []string{"a"}},
			},
			wantErr: modulex.ErrCircularDependency,
		},
		{
			name: "diamond",
			modules: []struct {
				name string
				deps []string
			}{
				{name: "a", deps: nil},
				{name: "b", deps: []string{"a"}},
				{name: "c", deps: []string{"a"}},
				{name: "d", deps: []string{"b", "c"}},
			},
			wantErr:   nil,
			wantOrder: []string{"a", "b", "c", "d"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)

			var order []string
			for _, m := range tt.modules {
				name := m.name
				mod := newMockModule(t, mockModuleConfig{
					name:    name,
					deps:    m.deps,
					onInit:  func(reg modulex.Registry) { order = append(order, name) },
					onStart: func() { order = append(order, name) },
					onStop:  func() { order = append(order, name) },
				})
				require.NoError(t, manager.RegisterModule(mod))
			}

			err := manager.InitModules(context.Background())
			if tt.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, tt.wantOrder, order)
			} else {
				assert.ErrorIs(t, err, tt.wantErr)
			}
		})
	}
}

// FuzzGraphValidation feeds random dependency graphs to the manager and checks
// that InitModules either produces a valid topological order or returns one of
// the expected validation errors.
//
// The fuzzer encodes edges as pairs of bytes in a flat slice. For each pair
// (source, target), target is added as a dependency of module source. Target
// values are interpreted as:
//   - [0, numModules): dependency on that module
//   - 253: missing dependency
//   - 254: empty dependency name
//   - otherwise (including 255): self dependency
func FuzzGraphValidation(f *testing.F) {
	const (
		missingDep = byte(253)
		emptyDep   = byte(254)
		selfDep    = byte(255)
	)

	seedCases := []struct {
		numModules int
		deps       []byte
	}{
		{3, []byte{1, 0, 2, 1}},             // simple chain
		{2, []byte{0, 1, 1, 0}},             // two-node cycle
		{3, []byte{0, 1, 1, 2, 2, 0}},       // three-node cycle
		{4, []byte{1, 0, 2, 0, 3, 1, 3, 2}}, // diamond
		{1, []byte{0, selfDep}},             // self dependency
		{1, []byte{0, missingDep}},          // missing dependency
		{1, []byte{0, emptyDep}},            // empty dependency name
	}
	for _, sc := range seedCases {
		f.Add(sc.numModules, sc.deps)
	}

	f.Fuzz(func(t *testing.T, numModules int, deps []byte) {
		if numModules <= 0 || numModules > 15 {
			return
		}
		const maxDeps = 60 // 30 edges is plenty for ≤15 modules
		if len(deps) > maxDeps {
			deps = deps[:maxDeps]
		}

		names := make([]string, numModules)
		for i := 0; i < numModules; i++ {
			names[i] = fmt.Sprintf("m%d", i)
		}

		// Map fuzzed edge pairs to module dependency lists.
		moduleDeps := make([][]string, numModules)
		for i := 0; i+1 < len(deps); i += 2 {
			source := int(deps[i])
			target := deps[i+1]
			if source >= numModules {
				continue
			}
			switch {
			case int(target) >= 0 && int(target) < numModules:
				moduleDeps[source] = append(moduleDeps[source], names[target])
			case target == missingDep:
				moduleDeps[source] = append(moduleDeps[source], "missing")
			case target == emptyDep:
				moduleDeps[source] = append(moduleDeps[source], "")
			case target == selfDep || int(target) >= numModules:
				moduleDeps[source] = append(moduleDeps[source], names[source])
			}
		}

		manager := newTestManager(nil)
		var initOrder []string
		for i := 0; i < numModules; i++ {
			name := names[i]
			mod := newMockModule(t, mockModuleConfig{
				name: name,
				deps: moduleDeps[i],
				onInit: func(reg modulex.Registry) {
					initOrder = append(initOrder, name)
				},
			})
			require.NoError(t, manager.RegisterModule(mod))
		}

		err := manager.InitModules(context.Background())
		if err != nil {
			require.True(t,
				errors.Is(err, modulex.ErrCircularDependency) ||
					errors.Is(err, modulex.ErrDependencyNotFound) ||
					errors.Is(err, modulex.ErrSelfDependency) ||
					errors.Is(err, modulex.ErrInvalidDependencyName),
				"expected a known graph validation error, got %v", err)
			return
		}

		require.Len(t, initOrder, numModules, "expected all modules to be initialized")

		// On success, verify every dependency appears before its consumer.
		positions := make(map[string]int, numModules)
		for i, name := range initOrder {
			positions[name] = i
		}
		for i, name := range names {
			for _, dep := range moduleDeps[i] {
				depPos, ok := positions[dep]
				require.True(t, ok, "dependency %q of %q not found in init order", dep, name)
				require.Less(t, depPos, positions[name],
					"dependency %q of %q does not appear before it in topological order", dep, name)
			}
		}
	})
}

func TestConcurrentRegistration(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "concurrent registration", run: func(t *testing.T) {
			manager := newTestManager(nil)

			const n = 100
			var wg sync.WaitGroup
			wg.Add(n)

			for i := 0; i < n; i++ {
				go func(i int) {
					defer wg.Done()
					name := fmt.Sprintf("module-%d", i)
					mod := newMockModule(t, mockModuleConfig{name: name})
					require.NoError(t, manager.RegisterModule(mod))
				}(i)
			}

			wg.Wait()

			// Initializing with many independent modules should succeed and preserve registration order.
			err := manager.InitModules(context.Background())
			require.NoError(t, err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestLifecycleStateTransitions(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T, manager *modulex.Manager)
		act       func(t *testing.T, manager *modulex.Manager) error
		wantState modulex.LifecycleState
		wantErr   error
	}{
		{
			name: "configuring -> initialized",
			setup: func(t *testing.T, manager *modulex.Manager) {
				require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a"})))
			},
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.InitModules(context.Background())
			},
			wantState: modulex.StateInitialized,
		},
		{
			name: "initialized -> running",
			setup: func(t *testing.T, manager *modulex.Manager) {
				initializedManagerSetup(t, manager)
			},
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.StartModules(context.Background())
			},
			wantState: modulex.StateRunning,
		},
		{
			name: "running -> stopped",
			setup: func(t *testing.T, manager *modulex.Manager) {
				runningManagerSetup(t, manager)
			},
			act:       stopModulesAct,
			wantState: modulex.StateStopped,
		},
		{
			name: "stop is idempotent",
			setup: func(t *testing.T, manager *modulex.Manager) {
				runningManagerSetup(t, manager)
				require.NoError(t, manager.StopModules(context.Background()))
			},
			act:       stopModulesAct,
			wantState: modulex.StateStopped,
		},
		{
			name:      "stop from configured state",
			setup:     func(t *testing.T, manager *modulex.Manager) {},
			act:       stopModulesAct,
			wantState: modulex.StateStopped,
		},
		{
			name: "stop from initialized state",
			setup: func(t *testing.T, manager *modulex.Manager) {
				initializedManagerSetup(t, manager)
			},
			act:       stopModulesAct,
			wantState: modulex.StateStopped,
		},
		{
			name: "init cannot be called twice",
			setup: func(t *testing.T, manager *modulex.Manager) {
				initializedManagerSetup(t, manager)
			},
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.InitModules(context.Background())
			},
			wantState: modulex.StateInitialized,
			wantErr:   modulex.ErrInvalidLifecycleState,
		},
		{
			name: "start before init fails",
			setup: func(t *testing.T, manager *modulex.Manager) {
				require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a"})))
			},
			act: func(t *testing.T, manager *modulex.Manager) error {
				return manager.StartModules(context.Background())
			},
			wantState: modulex.StateConfiguring,
			wantErr:   modulex.ErrInvalidLifecycleState,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			tt.setup(t, manager)

			err := tt.act(t, manager)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantState, manager.State())
		})
	}
}

// TestStopModulesRejectedDuringConcurrentStartModules is a regression test
// for a race where StopModules, called while StartModules was still running
// on another goroutine (StateStarting), would tear down tasks and the event
// bus and set StateStopped, only to have the in-flight StartModules call
// overwrite that with StateRunning once it finished -- silently breaking the
// documented StopModules idempotency guarantee and closing the event bus
// while a module's Start was still executing. StopModules must instead
// reject the call with ErrInvalidLifecycleState while StartModules is in
// progress, and the manager's state must not be corrupted once StartModules
// completes.
func TestStopModulesRejectedDuringConcurrentStartModules(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules rejected during concurrent start modules", run: func(t *testing.T) {
			manager := newTestManager(nil)

			started := make(chan struct{})
			resume := make(chan struct{})

			mod := newMockModule(t, mockModuleConfig{
				name: "module-a",
				onStart: func() {
					close(started)
					<-resume
				},
			})
			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))

			startDone := make(chan error, 1)
			go func() {
				startDone <- manager.StartModules(context.Background())
			}()

			<-started // StartModules is now inside module-a's Start(); state == StateStarting

			stopErr := manager.StopModules(context.Background())
			assert.ErrorIs(t, stopErr, modulex.ErrInvalidLifecycleState)

			close(resume)
			require.NoError(t, <-startDone)

			assert.Equal(t, modulex.StateRunning, manager.State())
			require.NoError(t, manager.StopModules(context.Background()))
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesRejectedDuringConcurrentInitModules is the InitModules
// analogue of TestStopModulesRejectedDuringConcurrentStartModules: StopModules
// must reject a call that lands while InitModules is still running on another
// goroutine (StateInitializing) rather than racing its own shutdown against
// the in-flight init.
func TestStopModulesRejectedDuringConcurrentInitModules(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules rejected during concurrent init modules", run: func(t *testing.T) {
			manager := newTestManager(nil)

			initializing := make(chan struct{})
			resume := make(chan struct{})

			mod := newMockModule(t, mockModuleConfig{
				name: "module-a",
				onInit: func(reg modulex.Registry) {
					close(initializing)
					<-resume
				},
			})
			require.NoError(t, manager.RegisterModule(mod))

			initDone := make(chan error, 1)
			go func() {
				initDone <- manager.InitModules(context.Background())
			}()

			<-initializing // InitModules is now inside module-a's Init(); state == StateInitializing

			stopErr := manager.StopModules(context.Background())
			assert.ErrorIs(t, stopErr, modulex.ErrInvalidLifecycleState)

			close(resume)
			require.NoError(t, <-initDone)

			assert.Equal(t, modulex.StateInitialized, manager.State())
			require.NoError(t, manager.StopModules(context.Background()))
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestInitFailureRollback(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "init failure rollback", run: func(t *testing.T) {
			manager := newTestManager(nil)

			var initCalls, stopCalls []string
			modA := newMockModule(t, mockModuleConfig{
				name:   "module-a",
				onInit: func(reg modulex.Registry) { initCalls = append(initCalls, "module-a") },
				onStop: func() { stopCalls = append(stopCalls, "module-a") },
			})
			modB := newMockModule(t, mockModuleConfig{
				name:    "module-b",
				deps:    []string{"module-a"},
				initErr: errors.New("module-b init failed"),
				onInit:  func(reg modulex.Registry) { initCalls = append(initCalls, "module-b") },
			})
			modC := newMockModule(t, mockModuleConfig{
				name:   "module-c",
				deps:   []string{"module-b"},
				onInit: func(reg modulex.Registry) { initCalls = append(initCalls, "module-c") },
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.RegisterModule(modC))

			err := manager.InitModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-b init failed")

			// module-a initialized successfully and should be stopped during rollback.
			assert.Equal(t, []string{"module-a", "module-b"}, initCalls)
			assert.Equal(t, []string{"module-a"}, stopCalls)

			// Manager should be in stopped state.
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartFailureReverseStop(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start failure reverse stop", run: func(t *testing.T) {
			manager := newTestManager(nil)

			var startCalls, stopCalls []string
			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				onStart: func() { startCalls = append(startCalls, "module-a") },
				onStop:  func() { stopCalls = append(stopCalls, "module-a") },
			})
			modB := newMockModule(t, mockModuleConfig{
				name:     "module-b",
				deps:     []string{"module-a"},
				startErr: errors.New("module-b start failed"),
				onStart:  func() { startCalls = append(startCalls, "module-b") },
				onStop:   func() { stopCalls = append(stopCalls, "module-b") },
			})
			modC := newMockModule(t, mockModuleConfig{
				name:    "module-c",
				deps:    []string{"module-b"},
				onStart: func() { startCalls = append(startCalls, "module-c") },
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.RegisterModule(modC))
			require.NoError(t, manager.InitModules(context.Background()))

			err := manager.StartModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-b start failed")

			// module-a started successfully and should be stopped during rollback.
			assert.Equal(t, []string{"module-a", "module-b"}, startCalls)

			// module-b's own Start call is the one that failed, but it may have
			// partially acquired a resource (a goroutine, a listener) before
			// returning its error, so it must be stopped too -- in reverse order,
			// so module-b (the failing module) is stopped before module-a.
			assert.Equal(t, []string{"module-b", "module-a"}, stopCalls)

			// Manager should be in stopped state.
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStartFailureStopsEveryInitializedModule locks in that a failed
// StartModules rolls back every initialized module, including the one whose
// Start failed and the ones the phase never reached: those were initialized,
// Init may have acquired resources only Stop releases, and the manager ends
// in StateStopped, so nothing else would ever stop them.
func TestStartFailureStopsEveryInitializedModule(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start failure stops the failed and the unreached module", run: func(t *testing.T) {
			manager := newTestManager(nil)

			stopCalls := registerStopRecorderPair(t, manager, "module-a start failed")
			require.NoError(t, manager.InitModules(context.Background()))

			err := manager.StartModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-a start failed")

			// Reverse topological order: module-b (never started) first.
			assert.Equal(t, []string{"module-b", "module-a"}, *stopCalls)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
		{name: "start cancelled before any module stops every initialized module", run: func(t *testing.T) {
			manager := newTestManager(nil)

			stopCalls := registerStopRecorderPair(t, manager, "")
			require.NoError(t, manager.InitModules(context.Background()))

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := manager.StartModules(ctx)
			require.ErrorIs(t, err, context.Canceled)

			assert.Equal(t, []string{"module-b", "module-a"}, *stopCalls)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStopModulesAggregatesErrors(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules aggregates errors", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				stopErr: errors.New("module-a stop failed"),
			})
			modB := newMockModule(t, mockModuleConfig{
				name:    "module-b",
				deps:    []string{"module-a"},
				stopErr: errors.New("module-b stop failed"),
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))

			err := manager.StopModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-a stop failed")
			assert.ErrorContains(t, err, "module-b stop failed")
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// orderTrackingEventBus wraps InMemoryEventBus to record when Close is
// called, so shutdown-order tests can assert that the EventBus (a resource
// owned by the registry, not by any single module) is closed only after
// every module has finished stopping.
type orderTrackingEventBus struct {
	*InMemoryEventBus
	mu    *sync.Mutex
	order *[]string
}

type closeCountingEventBus struct {
	*InMemoryEventBus
	mu         sync.Mutex
	closeCount int
}

func (eb *closeCountingEventBus) Close(ctx context.Context) error {
	eb.mu.Lock()
	eb.closeCount++
	eb.mu.Unlock()
	return eb.InMemoryEventBus.Close(ctx)
}

func (eb *closeCountingEventBus) CloseCount() int {
	eb.mu.Lock()
	defer eb.mu.Unlock()
	return eb.closeCount
}

func TestEventBusClosedOnLifecycleFailure(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*modulex.Manager, *testing.T)
	}{
		{
			name: "dependency graph failure",
			setup: func(manager *modulex.Manager, t *testing.T) {
				require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a", deps: []string{"missing"}})))
			},
		},
		{
			name: "init failure",
			setup: func(manager *modulex.Manager, t *testing.T) {
				require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a", initErr: errors.New("init failed")})))
			},
		},
		{
			name: "start failure",
			setup: func(manager *modulex.Manager, t *testing.T) {
				require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a", startErr: errors.New("start failed")})))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eb := &closeCountingEventBus{InMemoryEventBus: NewInMemoryEventBus()}
			manager := newTestManager(eb)
			tt.setup(manager, t)
			err := manager.InitModules(context.Background())
			if tt.name == "start failure" {
				require.NoError(t, err)
				require.Error(t, manager.StartModules(context.Background()))
			} else {
				require.Error(t, err)
			}
			assert.Equal(t, 1, eb.CloseCount())
		})
	}
}

func (eb *orderTrackingEventBus) Close(ctx context.Context) error {
	eb.mu.Lock()
	*eb.order = append(*eb.order, "eventbus")
	eb.mu.Unlock()
	return eb.InMemoryEventBus.Close(ctx)
}

// TestEventBusClosedAfterAllModulesStop verifies that StopModules cleans up
// the shared EventBus only after every module in reverse topological order
// has stopped, so a module's Stop can still safely use the EventBus.
func TestEventBusClosedAfterAllModulesStop(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "event bus closed after all modules stop", run: func(t *testing.T) {
			var mu sync.Mutex
			var order []string

			eb := &orderTrackingEventBus{InMemoryEventBus: NewInMemoryEventBus(), mu: &mu, order: &order}
			manager := newTestManager(eb)

			modA := newMockModule(t, mockModuleConfig{
				name: "module-a",
				onStop: func() {
					mu.Lock()
					order = append(order, "module-a")
					mu.Unlock()
				},
			})
			modB := newMockModule(t, mockModuleConfig{
				name: "module-b",
				deps: []string{"module-a"},
				onStop: func() {
					mu.Lock()
					order = append(order, "module-b")
					mu.Unlock()
				},
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))
			require.NoError(t, manager.StopModules(context.Background()))

			mu.Lock()
			defer mu.Unlock()
			// module-b started after module-a (dependency order) so it stops first;
			// the event bus is a shared resource and must close last.
			assert.Equal(t, []string{"module-b", "module-a", "eventbus"}, order)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestInitContextCancellation(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "init context cancellation", run: func(t *testing.T) {
			manager := newTestManager(nil)

			registerDependentPair(t, manager)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := manager.InitModules(ctx)
			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartContextCancellation(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start context cancellation", run: func(t *testing.T) {
			manager := newTestManager(nil)

			registerDependentPair(t, manager)
			require.NoError(t, manager.InitModules(context.Background()))

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := manager.StartModules(ctx)
			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestRollbackStopErrorsAreJoined(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "rollback stop errors are joined", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				stopErr: errors.New("rollback stop failed"),
			})
			modB := newMockModule(t, mockModuleConfig{
				name:    "module-b",
				deps:    []string{"module-a"},
				initErr: errors.New("module-b init failed"),
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))

			err := manager.InitModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-b init failed")
			assert.ErrorContains(t, err, "rollback stop failed")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartRollbackStopErrorsAreJoined(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start rollback stop errors are joined", run: func(t *testing.T) {
			manager := newTestManager(nil)

			var stopCalls []string
			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				stopErr: errors.New("rollback stop failed"),
				onStop:  func() { stopCalls = append(stopCalls, "module-a") },
			})
			modB := newMockModule(t, mockModuleConfig{
				name:     "module-b",
				deps:     []string{"module-a"},
				startErr: errors.New("module-b start failed"),
			})

			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.InitModules(context.Background()))

			err := manager.StartModules(context.Background())
			require.Error(t, err)
			assert.ErrorContains(t, err, "module-b start failed")
			assert.ErrorContains(t, err, "rollback stop failed")
			assert.Equal(t, modulex.StateStopped, manager.State())
			assert.Equal(t, []string{"module-a"}, stopCalls)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestInitOnlyModuleSkipsStartAndStop(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "init only module skips start and stop", run: func(t *testing.T) {
			manager := newTestManager(nil)

			mod := &initOnlyModule{name: "init-only"}
			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))
			require.NoError(t, manager.StopModules(context.Background()))
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartOnlyModuleStartsButIsNotStopped(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start only module starts but is not stopped", run: func(t *testing.T) {
			manager := newTestManager(nil)

			mod := &startOnlyModule{name: "start-only"}
			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))
			require.NoError(t, manager.StopModules(context.Background()))
			assert.True(t, mod.started)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStopOnlyModuleStopsButDoesNotStart(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop only module stops but does not start", run: func(t *testing.T) {
			manager := newTestManager(nil)

			mod := &stopOnlyModule{name: "stop-only"}
			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))
			require.NoError(t, manager.StopModules(context.Background()))
			assert.True(t, mod.stopped)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestInitRollbackSkipsModulesWithoutStopper(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "init rollback skips modules without stopper", run: func(t *testing.T) {
			manager := newTestManager(nil)

			initOnly := &initOnlyModule{name: "init-only"}
			modB := newMockModule(t, mockModuleConfig{
				name:    "module-b",
				deps:    []string{"init-only"},
				initErr: errors.New("module-b init failed"),
			})

			require.NoError(t, manager.RegisterModule(initOnly))
			require.NoError(t, manager.RegisterModule(modB))

			err := manager.InitModules(context.Background())
			require.Error(t, err)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartRollbackSkipsModulesWithoutStopper(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start rollback skips modules without stopper", run: func(t *testing.T) {
			manager := newTestManager(nil)

			startOnly := &startOnlyModule{name: "start-only"}
			modB := newMockModule(t, mockModuleConfig{
				name:     "module-b",
				deps:     []string{"start-only"},
				startErr: errors.New("module-b start failed"),
			})

			require.NoError(t, manager.RegisterModule(startOnly))
			require.NoError(t, manager.RegisterModule(modB))
			require.NoError(t, manager.InitModules(context.Background()))

			err := manager.StartModules(context.Background())
			require.Error(t, err)
			assert.True(t, startOnly.started)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStopModulesContextCancellation(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules context cancellation", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{name: "module-a"})
			require.NoError(t, manager.RegisterModule(modA))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := manager.StopModules(ctx)
			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesFromInitializedStopsInitializedModules is a regression test
// for a bug where StopModules only called Stop on modules that had reached
// StateRunning. Shutting down directly from StateInitialized (StartModules
// was never called, e.g. because the application decided not to start after
// a successful Init) never stopped any module at all, leaking resources
// acquired during Init (DB pools, listeners, etc). StopModules must stop
// every module that reached at least StateInitialized, in reverse order,
// regardless of whether StartModules ever ran.
func TestStopModulesFromInitializedStopsInitializedModules(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules from initialized stops initialized modules", run: func(t *testing.T) {
			manager := newTestManager(nil)

			stopCalls := registerStopRecorderPair(t, manager, "")
			require.NoError(t, manager.InitModules(context.Background()))
			require.Equal(t, modulex.StateInitialized, manager.State())

			require.NoError(t, manager.StopModules(context.Background()))

			// Both initialized modules must be stopped, in reverse dependency order,
			// even though StartModules was never called.
			assert.Equal(t, []string{"module-b", "module-a"}, *stopCalls)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesContinuesStoppingAfterCancelledContext is a regression test
// for a bug where StopModules broke out of its reverse-order stop loop
// entirely as soon as ctx.Err() was non-nil, so an already-expired context
// (or a slow early module) meant every later module in the stop order never
// got a Stop call at all, skipping buffer flushes and connection closes it
// could otherwise have performed quickly. StopModules must keep calling Stop
// on every remaining module even once ctx is done, passing the expired ctx
// through so each Stop implementation can fast-path/no-op on it if it
// chooses.
func TestStopModulesContinuesStoppingAfterCancelledContext(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules continues stopping after cancelled context", run: func(t *testing.T) {
			manager := newTestManager(nil)

			stopCalls := registerStopRecorderPair(t, manager, "")
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := manager.StopModules(ctx)
			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)

			// Both modules must still be stopped, in reverse order, despite the
			// context already being cancelled before the stop loop started.
			assert.Equal(t, []string{"module-b", "module-a"}, *stopCalls)
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStartModulesAfterInitFailure(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "start modules after init failure", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				initErr: errors.New("init failed"),
			})
			require.NoError(t, manager.RegisterModule(modA))

			require.Error(t, manager.InitModules(context.Background()))

			err := manager.StartModules(context.Background())
			assert.ErrorIs(t, err, modulex.ErrInvalidLifecycleState)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestStopModulesAfterInitFailure(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules after init failure", run: func(t *testing.T) {
			manager := newTestManager(nil)

			modA := newMockModule(t, mockModuleConfig{
				name:    "module-a",
				initErr: errors.New("init failed"),
			})
			require.NoError(t, manager.RegisterModule(modA))

			require.Error(t, manager.InitModules(context.Background()))

			// StopModules should be idempotent even after a failed init.
			require.NoError(t, manager.StopModules(context.Background()))
			assert.Equal(t, modulex.StateStopped, manager.State())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestSupervisedTaskGo(t *testing.T) {
	sentinelErr := errors.New("task failed")

	tests := []struct {
		name   string
		policy modulex.PanicPolicy
		act    func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error)
		assert func(t *testing.T, handle *modulex.TaskHandle, err error)
	}{
		{
			name: "successful task returns nil and exposes its name",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				return manager.Go(context.Background(), "ok-task", func(ctx context.Context) error {
					return nil
				})
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.NoError(t, err)
				require.NotNil(t, handle)
				assert.Equal(t, "ok-task", handle.Name())
				assert.NoError(t, handle.Wait())
			},
		},
		{
			name: "task error is returned by Wait",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				return manager.Go(context.Background(), "err-task", func(ctx context.Context) error {
					return sentinelErr
				})
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.NoError(t, err)
				assert.ErrorIs(t, handle.Wait(), sentinelErr)
			},
		},
		{
			name: "duplicate task name is rejected",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				_, err := manager.Go(context.Background(), "dup-task", func(ctx context.Context) error {
					<-ctx.Done()
					return nil
				})
				require.NoError(t, err)
				return manager.Go(context.Background(), "dup-task", func(ctx context.Context) error {
					return nil
				})
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				assert.ErrorIs(t, err, modulex.ErrDuplicateTask)
			},
		},
		{
			name: "task rejected after manager is stopped",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				require.NoError(t, manager.StopModules(context.Background()))
				return manager.Go(context.Background(), "late-task", func(ctx context.Context) error {
					return nil
				})
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				assert.ErrorIs(t, err, modulex.ErrRegistryLocked)
			},
		},
		{
			name: "panic is recovered and reported by default",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				return manager.Go(context.Background(), "panic-task", func(ctx context.Context) error {
					panic("simulated panic")
				})
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.NoError(t, err)
				waitErr := handle.Wait()
				require.Error(t, waitErr)
				assert.ErrorContains(t, waitErr, "simulated panic")
			},
		},
		{
			name: "empty task name is rejected",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				return manager.Go(context.Background(), "   ", func(ctx context.Context) error { return nil })
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				assert.ErrorIs(t, err, modulex.ErrInvalidTaskName)
			},
		},
		{
			name: "nil task function is rejected",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				return manager.Go(context.Background(), "nil-fn", nil)
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.Error(t, err)
				assert.ErrorContains(t, err, "task function must not be nil")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManagerWithPanicPolicy(tt.policy)
			defer func() { _ = manager.StopModules(context.Background()) }()
			handle, err := tt.act(t, manager)
			tt.assert(t, handle, err)
		})
	}
}

func TestSupervisedTaskShutdown(t *testing.T) {
	sentinelErr := errors.New("background task failed")

	tests := []struct {
		name   string
		act    func(t *testing.T, manager *modulex.Manager) error
		assert func(t *testing.T, manager *modulex.Manager, err error)
	}{
		{
			name: "tasks are cancelled and awaited before modules stop",
			act: func(t *testing.T, manager *modulex.Manager) error {
				var handle *modulex.TaskHandle
				var taskStarted, taskFinished sync.WaitGroup
				taskStarted.Add(1)
				taskFinished.Add(1)

				mod := newMockModule(t, mockModuleConfig{
					name: "mod-a",
					onStart: func() {
						h, err := manager.Go(context.Background(), "blocking-task", func(ctx context.Context) error {
							taskStarted.Done()
							<-ctx.Done()
							taskFinished.Done()
							return nil
						})
						require.NoError(t, err)
						handle = h
					},
					onStop: func() {
						require.NotNil(t, handle)
						assert.NoError(t, handle.Wait())
					},
				})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))
				require.NoError(t, manager.StartModules(context.Background()))

				taskStarted.Wait()
				err := manager.StopModules(context.Background())
				taskFinished.Wait()
				return err
			},
			assert: func(t *testing.T, manager *modulex.Manager, err error) {
				assert.NoError(t, err)
				assert.Equal(t, modulex.StateStopped, manager.State())
			},
		},
		{
			name: "task errors are joined into StopModules error",
			act: func(t *testing.T, manager *modulex.Manager) error {
				mod := newMockModule(t, mockModuleConfig{
					name: "mod-a",
					onStart: func() {
						_, err := manager.Go(context.Background(), "failing-task", func(ctx context.Context) error {
							return sentinelErr
						})
						require.NoError(t, err)
					},
				})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))
				require.NoError(t, manager.StartModules(context.Background()))
				return manager.StopModules(context.Background())
			},
			assert: func(t *testing.T, manager *modulex.Manager, err error) {
				require.Error(t, err)
				assert.ErrorIs(t, err, sentinelErr)
				assert.ErrorContains(t, err, "failing-task")
			},
		},
		{
			name: "new tasks are rejected while StopModules is in progress",
			act: func(t *testing.T, manager *modulex.Manager) error {
				mod := newMockModule(t, mockModuleConfig{
					name: "mod-a",
					onStart: func() {
						_, err := manager.Go(context.Background(), "blocking-task", func(ctx context.Context) error {
							<-ctx.Done()
							return nil
						})
						require.NoError(t, err)
					},
				})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))
				require.NoError(t, manager.StartModules(context.Background()))

				stopDone := make(chan error, 1)
				go func() { stopDone <- manager.StopModules(context.Background()) }()

				var startErr error
				require.Eventually(t, func() bool {
					_, startErr = manager.Go(context.Background(), "late-task", func(ctx context.Context) error {
						return nil
					})
					return errors.Is(startErr, modulex.ErrRegistryLocked)
				}, 2*time.Second, 10*time.Millisecond)

				return <-stopDone
			},
			assert: func(t *testing.T, manager *modulex.Manager, err error) {
				assert.NoError(t, err)
			},
		},
		{
			name: "StopModules timeout is reported when tasks ignore cancellation",
			act: func(t *testing.T, manager *modulex.Manager) error {
				mod := newMockModule(t, mockModuleConfig{
					name: "mod-a",
					onStart: func() {
						_, err := manager.Go(context.Background(), "ignore-cancel-task", func(ctx context.Context) error {
							<-make(chan struct{}) // never returns
							return nil
						})
						require.NoError(t, err)
					},
				})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))
				require.NoError(t, manager.StartModules(context.Background()))

				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				defer cancel()
				return manager.StopModules(ctx)
			},
			assert: func(t *testing.T, manager *modulex.Manager, err error) {
				require.Error(t, err)
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.ErrorContains(t, err, "timed out waiting for tasks")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			err := tt.act(t, manager)
			tt.assert(t, manager, err)
		})
	}
}

// TestGoNeverSpawnsAfterStopModulesHasReturned races Go against StopModules
// on a manager with zero live tasks (the fast path in waitForTasks that
// recreates taskCtx via resetTaskCtx). It has caught two independent races
// this way:
//
//  1. A prior version of Go checked the manager's state and taskCtx
//     liveness in two separate, non-atomic critical sections, leaving a
//     window where StopModules could run to completion between them —
//     including installing a fresh, uncancelled taskCtx — and let Go
//     register and spawn a task the caller believed was rejected.
//  2. Independently of (1): the completion defer that runs when a
//     supervised task's function returns used to delete the task from
//     m.tasks, release taskMu, and only then call handle.finish. A
//     concurrent waitForTasks snapshot could observe the task already gone
//     from m.tasks (correctly, via taskMu) and take its zero-tasks fast
//     path — letting StopModules return — before that goroutine reached
//     handle.finish, so handle.Done() could still read false for a brief
//     window after StopModules had already returned. This one only showed
//     up empirically in CI (go test -race -coverprofile=...), not in a
//     plain local -race run: the coverage instrumentation widens the gap
//     between the map delete and handle.finish enough to be observable at
//     a reachable iteration count. See modulex.go's completion defer for
//     the fix (handle.finish moved before the taskMu unlock).
//
// If either regresses, this test either observes manager.State() !=
// StateStopped right after a successful StopModules (impossible by
// construction) or, more tellingly, observes a Go call that reports success
// yet whose task was never cancelled/awaited by the StopModules call racing
// it — so run with -race and enough iterations to make the window land.
func TestGoNeverSpawnsAfterStopModulesHasReturned(t *testing.T) {
	tests := []struct {
		name       string
		iterations int
	}{
		{name: "fresh manager, zero live tasks, Go racing StopModules", iterations: 20000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := 0; i < tt.iterations; i++ {
				manager := newTestManager(nil)
				require.NoError(t, manager.InitModules(context.Background()))
				require.NoError(t, manager.StartModules(context.Background()))

				var wg sync.WaitGroup
				wg.Add(2)
				stopErrCh := make(chan error, 1)
				go func() {
					defer wg.Done()
					stopErrCh <- manager.StopModules(context.Background())
				}()

				var handle *modulex.TaskHandle
				var goErr error
				go func() {
					defer wg.Done()
					handle, goErr = manager.Go(context.Background(), "racer", func(ctx context.Context) error {
						<-ctx.Done()
						return nil
					})
				}()
				wg.Wait()
				require.NoError(t, <-stopErrCh)

				// Whichever side won the race, the invariant must hold: the
				// manager reports fully stopped, and if Go did manage to
				// register a task, StopModules must already have cancelled
				// and awaited it before returning — handle.Done() must be
				// true immediately, with no further wait, since a StopModules
				// call that has already returned must never leave behind a
				// task it didn't know to cancel.
				require.Equal(t, modulex.StateStopped, manager.State())
				if goErr == nil {
					require.NotNil(t, handle)
					require.True(t, handle.Done(), "task registered by a racing Go call was not cancelled/awaited before StopModules returned")
				} else {
					require.ErrorIs(t, goErr, modulex.ErrRegistryLocked)
				}
			}
		})
	}
}

// spawnNeverReturningTask starts a supervised task that ignores cancellation,
// used by the StopModules timeout tests below to force StopModules' wait to
// run out the clock regardless of how quickly the other task under test
// finishes.
func spawnNeverReturningTask(t *testing.T, manager *modulex.Manager) {
	t.Helper()
	_, err := manager.Go(context.Background(), "ignore-cancel-task", func(ctx context.Context) error {
		<-make(chan struct{}) // never returns
		return nil
	})
	require.NoError(t, err)
}

// assertStopModulesTimedOutWithTaskError asserts the shape every StopModules
// timeout test below expects: a joined error that both reports the context
// deadline and preserves the named task's error.
func assertStopModulesTimedOutWithTaskError(t *testing.T, err error, taskErr error, taskName string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "timed out waiting for tasks")
	assert.ErrorIs(t, err, taskErr)
	assert.ErrorContains(t, err, taskName)
}

func TestStopModulesCollectsTaskErrorDespiteTimeout(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules collects task error despite timeout", run: func(t *testing.T) {
			manager := newTestManager(nil)
			taskErr := errors.New("task failed around deadline")

			mod := newMockModule(t, mockModuleConfig{
				name: "mod-a",
				onStart: func() {
					spawnNeverReturningTask(t, manager)

					// Finish with an error immediately so the error is collected before
					// the deadline is reached.
					_, err := manager.Go(context.Background(), "failing-task", func(ctx context.Context) error {
						return taskErr
					})
					require.NoError(t, err)
				},
			})

			err := stopWithTimeoutAfterStart(t, manager, mod)

			assertStopModulesTimedOutWithTaskError(t, err, taskErr, "failing-task")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesCollectsAlreadyFinishedTaskErrorDespiteTimeout is a
// deterministic variant of TestStopModulesCollectsTaskErrorDespiteTimeout: it
// waits for the failing task to fully finish (and be removed from the
// manager's live task set) before starting the task that never returns, so
// the failing task's error is only ever reachable via m.taskErrs, not via a
// TaskHandle still present in waitForTasks' snapshot. This reproduces a real
// bug where waitForTasks dropped m.taskErrs entirely on a timed-out wait,
// silently losing errors from tasks that had already finished before
// StopModules was even called.
func TestStopModulesCollectsAlreadyFinishedTaskErrorDespiteTimeout(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules collects already finished task error despite timeout", run: func(t *testing.T) {
			manager := newTestManager(nil)
			taskErr := errors.New("task failed before shutdown began")

			mod := newMockModule(t, mockModuleConfig{
				name: "mod-a",
				onStart: func() {
					handle, err := manager.Go(context.Background(), "already-finished-task", func(ctx context.Context) error {
						return taskErr
					})
					require.NoError(t, err)
					require.ErrorIs(t, handle.Wait(), taskErr)

					spawnNeverReturningTask(t, manager)
				},
			})

			err := stopWithTimeoutAfterStart(t, manager, mod)

			assertStopModulesTimedOutWithTaskError(t, err, taskErr, "already-finished-task")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesReportsMidWaitTaskErrorExactlyOnce reproduces a real bug
// where a task that finished while StopModules was still waiting on it had
// its error reported twice: once via the TaskHandle read in waitForTasks'
// post-wait loop, and again via the m.taskErrs the same task had already
// recorded before signalling completion.
func TestStopModulesReportsMidWaitTaskErrorExactlyOnce(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules reports mid wait task error exactly once", run: func(t *testing.T) {
			manager := newTestManager(nil)
			taskErr := errors.New("task failed mid-wait")

			mod := newMockModule(t, mockModuleConfig{
				name: "mod-a",
				onStart: func() {
					_, err := manager.Go(context.Background(), "mid-wait-task", func(ctx context.Context) error {
						time.Sleep(20 * time.Millisecond)
						return taskErr
					})
					require.NoError(t, err)
				},
			})

			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))

			err := manager.StopModules(context.Background())

			require.Error(t, err)
			assert.ErrorIs(t, err, taskErr)
			assert.Equal(t, 1, strings.Count(err.Error(), "mid-wait-task"),
				"task error must be reported exactly once, got: %v", err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestTaskHandleErrAndDoneAreConsistent(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "task handle err and done are consistent", run: func(t *testing.T) {
			manager := newTestManager(nil)
			sentinelErr := errors.New("task failed")

			handle, err := manager.Go(context.Background(), "consistent-task", func(ctx context.Context) error {
				return sentinelErr
			})
			require.NoError(t, err)

			require.Eventually(t, handle.Done, time.Second, 10*time.Millisecond)
			assert.ErrorIs(t, handle.Err(), sentinelErr)
			assert.ErrorIs(t, handle.Wait(), sentinelErr)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestTaskHandleZeroValueWaitDoesNotBlockForever is a regression test for a
// bug where a zero-value TaskHandle -- one constructed directly by a caller
// (e.g. &modulex.TaskHandle{}) rather than returned by Manager.Go -- had no
// underlying done channel, so calling Wait on it blocked forever on a nil
// channel receive instead of reporting there was never a backing task to
// wait for.
func TestTaskHandleZeroValueWaitDoesNotBlockForever(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "task handle zero value wait does not block forever", run: func(t *testing.T) {
			handle := &modulex.TaskHandle{}

			// Done and Err must report the obvious zero-value answers without
			// blocking.
			assert.False(t, handle.Done())
			assert.NoError(t, handle.Err())

			waitDone := make(chan error, 1)
			go func() { waitDone <- handle.Wait() }()

			select {
			case err := <-waitDone:
				assert.ErrorIs(t, err, modulex.ErrTaskHandleNotStarted)
			case <-time.After(time.Second):
				t.Fatal("Wait blocked forever on a zero-value TaskHandle")
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestStopModulesTimeoutRetainsUnfinishedTaskForDiagnostics is a regression
// test for a bug where waitForTasks replaced m.tasks with a brand-new empty
// map on a timed-out wait, even though the goroutines behind any still-
// running task handles were, in fact, still running. That silently made
// Diagnostics report zero tasks during exactly the incident where an
// operator most needs visibility into what is stuck. The fix keeps the
// unfinished task's handle in m.tasks (it is removed, as always, by the
// task's own completion goroutine once it actually finishes) and names it
// in the timeout error instead of discarding it.
func TestStopModulesTimeoutRetainsUnfinishedTaskForDiagnostics(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "stop modules timeout retains unfinished task for diagnostics", run: func(t *testing.T) {
			manager := newTestManager(nil)
			taskUnblocked := make(chan struct{})
			var handle *modulex.TaskHandle

			mod := newMockModule(t, mockModuleConfig{
				name: "mod-a",
				onStart: func() {
					h, err := manager.Go(context.Background(), "blocking-task", func(ctx context.Context) error {
						// Deliberately ignore ctx.Done() to force StopModules to time out.
						<-taskUnblocked
						return nil
					})
					require.NoError(t, err)
					handle = h
				},
			})

			require.NoError(t, manager.RegisterModule(mod))
			require.NoError(t, manager.InitModules(context.Background()))
			require.NoError(t, manager.StartModules(context.Background()))

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := manager.StopModules(ctx)
			require.Error(t, err)
			assert.ErrorContains(t, err, "timed out")
			assert.ErrorContains(t, err, "blocking-task", "the timeout error should name the still-running task")

			// The internal task map must still contain the still-running task's
			// handle after the timeout, not an empty map, so Diagnostics keeps
			// reporting it.
			tasks := reflect.ValueOf(manager).Elem().FieldByName("tasks")
			require.True(t, tasks.IsValid())
			require.Equal(t, 1, tasks.Len(), "task map should retain the still-running task's handle after a timeout")

			close(taskUnblocked)
			require.NoError(t, handle.Wait())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestSupervisedTasksConcurrentGo(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "supervised tasks concurrent go", run: func(t *testing.T) {
			manager := newTestManager(nil)

			const n = 100
			var started sync.WaitGroup
			started.Add(n)

			for i := 0; i < n; i++ {
				name := fmt.Sprintf("concurrent-task-%d", i)
				_, err := manager.Go(context.Background(), name, func(ctx context.Context) error {
					started.Done()
					<-ctx.Done()
					return nil
				})
				require.NoError(t, err)
			}

			started.Wait()
			require.NoError(t, manager.StopModules(context.Background()))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func newTestManagerWithPanicPolicy(policy modulex.PanicPolicy) *modulex.Manager {
	logger := slog.New(slog.DiscardHandler)
	mgr, err := modulex.NewManager(modulex.WithLogger(logger), modulex.WithPanicPolicy(policy))
	if err != nil {
		panic(err)
	}
	return mgr
}

func TestSupervisedTaskLifecycleFailures(t *testing.T) {
	tests := []struct {
		name   string
		act    func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error)
		assert func(t *testing.T, handle *modulex.TaskHandle, err error)
	}{
		{
			name: "tasks started during Init are cancelled when Init fails",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				var handle *modulex.TaskHandle
				mod := newMockModule(t, mockModuleConfig{
					name: "failing-init",
					onInit: func(reg modulex.Registry) {
						h, err := manager.Go(context.Background(), "init-task", func(ctx context.Context) error {
							<-ctx.Done()
							return nil
						})
						require.NoError(t, err)
						handle = h
					},
					initErr: errors.New("init failed"),
				})
				require.NoError(t, manager.RegisterModule(mod))
				err := manager.InitModules(context.Background())
				return handle, err
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.Error(t, err)
				require.NotNil(t, handle)
				assert.NoError(t, handle.Wait())
			},
		},
		{
			name: "tasks started during Start are cancelled when Start fails",
			act: func(t *testing.T, manager *modulex.Manager) (*modulex.TaskHandle, error) {
				var handle *modulex.TaskHandle
				mod := newMockModule(t, mockModuleConfig{
					name: "failing-start",
					onStart: func() {
						h, err := manager.Go(context.Background(), "start-task", func(ctx context.Context) error {
							<-ctx.Done()
							return nil
						})
						require.NoError(t, err)
						handle = h
					},
					startErr: errors.New("start failed"),
				})
				require.NoError(t, manager.RegisterModule(mod))
				require.NoError(t, manager.InitModules(context.Background()))
				err := manager.StartModules(context.Background())
				return handle, err
			},
			assert: func(t *testing.T, handle *modulex.TaskHandle, err error) {
				require.Error(t, err)
				require.NotNil(t, handle)
				assert.NoError(t, handle.Wait())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager(nil)
			handle, err := tt.act(t, manager)
			tt.assert(t, handle, err)
			assert.Equal(t, modulex.StateStopped, manager.State())
		})
	}
}

func TestPanicPolicyPropagate(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "panic policy propagate", run: func(t *testing.T) {
			if os.Getenv("MODULEX_PANIC_PROPAGATE_HELPER") == "1" {
				manager := newTestManagerWithPanicPolicy(modulex.PanicPolicyPropagate)
				handle, err := manager.Go(context.Background(), "panic-propagate-task", func(ctx context.Context) error {
					panic("propagated panic")
				})
				require.NoError(t, err)
				// Wait until the panic has been recorded; the task goroutine will then
				// re-panic and crash the helper process.
				_ = handle.Wait()
				<-time.After(2 * time.Second)
				t.Fatal("expected panic did not occur")
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestPanicPolicyPropagate$", "-test.v")
			cmd.Env = append(os.Environ(), "MODULEX_PANIC_PROPAGATE_HELPER=1")
			cmd.Dir = "."

			out, err := cmd.CombinedOutput()
			t.Logf("subprocess output:\n%s", out)
			require.Error(t, err, "expected subprocess to exit because of an unrecovered panic")
			assert.Contains(t, string(out), "propagated panic")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestSupervisedTaskErrorCollectedAfterEarlyFinish(t *testing.T) {
	t.Parallel()

	sentinelErr := errors.New("early failure")

	tests := []struct {
		name             string
		finishBeforeStop bool
		wantErr          error
	}{
		{
			name:             "error collected when task finishes before StopModules",
			finishBeforeStop: true,
			wantErr:          sentinelErr,
		},
		{
			name:             "error collected when task finishes during StopModules",
			finishBeforeStop: false,
			wantErr:          sentinelErr,
		},
		{
			name:             "success when task finishes before StopModules",
			finishBeforeStop: true,
			wantErr:          nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(NewInMemoryEventBus())

			handle, err := manager.Go(context.Background(), "early-task", func(ctx context.Context) error {
				return tt.wantErr
			})
			require.NoError(t, err)

			if tt.finishBeforeStop {
				if tt.wantErr != nil {
					require.ErrorIs(t, handle.Wait(), tt.wantErr)
				} else {
					require.NoError(t, handle.Wait())
				}
			}

			if tt.wantErr != nil {
				require.ErrorIs(t, manager.StopModules(context.Background()), tt.wantErr)
			} else {
				require.NoError(t, manager.StopModules(context.Background()))
			}
		})
	}
}

// TestExportDAGDeterministic asserts ExportDAG produces the same output
// across repeated calls, since Manager.modules and Module.DependsOn() are
// unordered inputs (a Go map, and a caller-supplied slice) that must be
// sorted before rendering — otherwise the generated Mermaid doc a consumer
// commits to source control (see rufkis-platform's `make module-dag`) would
// churn on every regeneration even with no real topology change.
func TestExportDAGDeterministic(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "export dag deterministic", run: func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(NewInMemoryEventBus())

			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "zeta"})))
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "alpha", deps: []string{"zeta", "mu"}})))
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "mu"})))

			want := manager.ExportDAG()
			for i := 0; i < 10; i++ {
				require.Equal(t, want, manager.ExportDAG())
			}

			require.Equal(t, "graph TD\n"+
				"    alpha[alpha]\n"+
				"    alpha --> mu\n"+
				"    alpha --> zeta\n"+
				"    mu[mu]\n"+
				"    zeta[zeta]\n", want)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestExportDAGEscapesMermaidSignificantModuleNames is a regression test:
// RegisterModule only requires a module's name to be non-empty, so a name
// containing Mermaid-significant characters (quotes, angle brackets, "-->",
// a literal "]") must never be interpolated into ExportDAG's output
// verbatim — doing so could produce a malformed diagram, or, in a
// permissive Mermaid rendering configuration, inject Mermaid directives
// (e.g. a "click" callback) or HTML/script via a quoted label. This
// asserts such a name is rendered via a synthetic node ID with its content
// safely quoted and escaped, never as a raw, unescaped node ID or label.
func TestExportDAGEscapesMermaidSignificantModuleNames(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "export dag escapes mermaid significant module names", run: func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(NewInMemoryEventBus())

			evilName := `evil"] --> click evil "javascript:alert(1)`
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: evilName})))
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "normal", deps: []string{evilName}})))

			dag := manager.ExportDAG()

			require.NotContains(t, dag, evilName, "the raw, unescaped module name must never appear verbatim in the output")

			quotedNode := regexp.MustCompile(`(?m)^    n\d+\["[^"]*"\]$`)
			require.True(t, quotedNode.MatchString(dag), "expected a synthetic-ID node with a well-formed, fully-quoted label, got:\n%s", dag)

			require.Contains(t, dag, "normal --> n0", "the edge to the Mermaid-significant dependency name must reference its synthetic ID")
			require.NotContains(t, dag, `"`+evilName, "no raw double-quote from the module name should survive escaping")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestExportDAGSyntheticIDsNeverCollideWithALiteralSafeName is a regression
// test for mermaidNodeIDs: a module literally named "n0" (itself a safe,
// usable-verbatim ID) coexists with an unsafe dangling dependency name that
// would otherwise be assigned synthetic ID "n0" too, since that's the
// first counter value. Without skipping reserved literal IDs, both would
// render as the same Mermaid node, silently merging two distinct entities
// in the diagram.
func TestExportDAGSyntheticIDsNeverCollideWithALiteralSafeName(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "export dag synthetic ids never collide with a literal safe name", run: func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(NewInMemoryEventBus())

			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "n0"})))
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "normal", deps: []string{"bad name"}})))

			dag := manager.ExportDAG()

			require.Contains(t, dag, "    n0[n0]\n", "the module literally named \"n0\" must keep its own name as its node ID/label")
			require.NotContains(t, dag, "normal --> n0", "the dangling unsafe dependency must not collide with the \"n0\"-named module's ID")

			edgePattern := regexp.MustCompile(`(?m)^    normal --> (n\d+)$`)
			m := edgePattern.FindStringSubmatch(dag)
			require.NotNil(t, m, "expected an edge from normal to a synthetic ID, got:\n%s", dag)
			require.NotEqual(t, "n0", m[1], "the synthetic ID assigned to the unsafe dependency must not be \"n0\"")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestExportDAGReservedMermaidKeywordEndUsesSyntheticID(t *testing.T) {
	tests := []struct {
		name       string
		moduleName string
	}{
		{name: "lowercase end", moduleName: "end"},
		{name: "uppercase END", moduleName: "END"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(NewInMemoryEventBus())
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: tt.moduleName})))
			require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "caller", deps: []string{tt.moduleName}})))

			dag := manager.ExportDAG()

			require.Contains(t, dag, fmt.Sprintf("    n0[%q]\n", tt.moduleName))
			require.Contains(t, dag, "    caller --> n0\n")
			require.NotContains(t, dag, fmt.Sprintf("    %s[%s]\n", tt.moduleName, tt.moduleName))
		})
	}
}

// registerStopRecorderPair registers module-a and module-b (depends on a) whose
// Stop calls are appended to the returned slice. A non-empty startErrMsg makes
// module-a's Start fail with that message.
func registerStopRecorderPair(t *testing.T, manager *modulex.Manager, startErrMsg string) *[]string {
	t.Helper()

	stopCalls := &[]string{}
	cfgA := mockModuleConfig{
		name:   "module-a",
		onStop: func() { *stopCalls = append(*stopCalls, "module-a") },
	}
	if startErrMsg != "" {
		cfgA.startErr = errors.New(startErrMsg)
	}
	cfgB := mockModuleConfig{
		name:   "module-b",
		deps:   []string{"module-a"},
		onStop: func() { *stopCalls = append(*stopCalls, "module-b") },
	}
	require.NoError(t, manager.RegisterModule(newMockModule(t, cfgA)))
	require.NoError(t, manager.RegisterModule(newMockModule(t, cfgB)))

	return stopCalls
}

// registerDependentPair registers module-a and module-b (depends on a).
func registerDependentPair(t *testing.T, manager *modulex.Manager) {
	t.Helper()

	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a"})))
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-b", deps: []string{"module-a"}})))
}

func initializedManagerSetup(t *testing.T, manager *modulex.Manager) {
	t.Helper()

	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "module-a"})))
	require.NoError(t, manager.InitModules(context.Background()))
}

func runningManagerSetup(t *testing.T, manager *modulex.Manager) {
	t.Helper()

	initializedManagerSetup(t, manager)
	require.NoError(t, manager.StartModules(context.Background()))
}

func stopModulesAct(_ *testing.T, manager *modulex.Manager) error {
	return manager.StopModules(context.Background())
}

func registerNamedModuleAct(name string) func(t *testing.T, manager *modulex.Manager) error {
	return func(t *testing.T, manager *modulex.Manager) error {
		return manager.RegisterModule(newMockModule(t, mockModuleConfig{name: name}))
	}
}

// newOrderRecordingModule returns a module that appends its name to order on
// every lifecycle callback.
func newOrderRecordingModule(t *testing.T, order *[]string, name string, deps ...string) *testModule {
	t.Helper()

	record := func() { *order = append(*order, name) }

	return newMockModule(t, mockModuleConfig{
		name:    name,
		deps:    deps,
		onInit:  func(modulex.Registry) { record() },
		onStart: record,
		onStop:  record,
	})
}

// stopWithTimeoutAfterStart registers mod, starts the manager, and stops it
// with a short deadline, returning StopModules' error.
func stopWithTimeoutAfterStart(t *testing.T, manager *modulex.Manager, mod *testModule) error {
	t.Helper()

	require.NoError(t, manager.RegisterModule(mod))
	require.NoError(t, manager.InitModules(context.Background()))
	require.NoError(t, manager.StartModules(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	return manager.StopModules(ctx)
}
