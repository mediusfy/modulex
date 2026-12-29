package modulex

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/checkrun"
)

const (
	// unknownName is what the String methods return for a value outside
	// their enum.
	unknownName = "unknown"
	// stopModuleSpanPrefix names each per-module span StopModules opens,
	// matching the "InitModule"/"StartModule" prefixes runPhase is given.
	stopModuleSpanPrefix = "StopModule"
)

const (
	// ErrCircularDependency is returned when registered modules contain a circular dependency.
	ErrCircularDependency apperrors.Error = "circular dependency detected"

	// ErrServiceNotFound is returned when a requested service is not registered in the locator.
	ErrServiceNotFound apperrors.Error = "service not found"

	// ErrRegistryLocked is returned when a module attempts to register a service after registry initialization has completed.
	ErrRegistryLocked apperrors.Error = "registry is locked: cannot register services after initialization"

	// ErrModuleNil is returned when a nil module is passed to RegisterModule.
	ErrModuleNil apperrors.Error = "module must not be nil"

	// ErrInvalidModuleName is returned when a module name is empty or whitespace-only.
	ErrInvalidModuleName apperrors.Error = "module name must not be empty"

	// ErrDuplicateModule is returned when RegisterModule is called with a module name that is already registered.
	ErrDuplicateModule apperrors.Error = "module already registered"

	// ErrDuplicateService is returned when RegisterService is called with a service key that is already registered.
	ErrDuplicateService apperrors.Error = "service already registered"

	// ErrDuplicateTask is returned when Go is called with a task name that is already in use.
	ErrDuplicateTask apperrors.Error = "task already exists"

	// ErrInvalidTaskName is returned when Go is called with an empty or whitespace-only task name.
	ErrInvalidTaskName apperrors.Error = "task name must not be empty"

	// ErrDependencyNotFound is returned when a module depends on a module that has not been registered.
	ErrDependencyNotFound apperrors.Error = "module dependency not found"

	// ErrSelfDependency is returned when a module declares itself as a dependency.
	ErrSelfDependency apperrors.Error = "module cannot depend on itself"

	// ErrInvalidDependencyName is returned when a module declares a dependency with an empty or whitespace-only name.
	ErrInvalidDependencyName apperrors.Error = "module dependency name must not be empty"

	// ErrInvalidServiceName is returned when a service is registered with an empty or whitespace-only key.
	ErrInvalidServiceName apperrors.Error = "service name must not be empty"

	// ErrServiceTypeMismatch is returned when a resolved service cannot be type-asserted to the requested type.
	ErrServiceTypeMismatch apperrors.Error = "service type mismatch"

	// ErrServiceNil is returned when RegisterService is given a nil service
	// instance. A nil service would panic if ResolveService returned it and a
	// caller dereferenced it; rejecting it at registration prevents that. This
	// also catches a typed-nil pointer/interface/map/slice/chan/func wrapped
	// in the interface{} parameter (e.g. RegisterService("x", (*T)(nil))),
	// which a literal `svc == nil` comparison would miss because a non-nil
	// interface value can wrap a nil concrete value — see isNilServiceValue.
	ErrServiceNil apperrors.Error = "service must not be nil"

	// ErrInvalidLifecycleState is returned when a lifecycle operation is requested while the manager is in an incompatible state.
	ErrInvalidLifecycleState apperrors.Error = "invalid lifecycle state"

	// ErrNoConfigLoader is returned by GetConfig when no config loader was
	// configured at construction time or via WithConfigLoader.
	ErrNoConfigLoader apperrors.Error = "no config loader configured"

	// ErrInvalidPanicPolicy is returned by NewManager when WithPanicPolicy is
	// given a value outside the defined PanicPolicy enum.
	ErrInvalidPanicPolicy apperrors.Error = "invalid panic policy"

	// ErrInvalidHealthCheckName is returned when a health check name is empty.
	ErrInvalidHealthCheckName apperrors.Error = "health check name must not be empty"

	// ErrInvalidReadinessCheckName is returned when a readiness check name is empty.
	ErrInvalidReadinessCheckName apperrors.Error = "readiness check name must not be empty"

	// ErrHealthCheckNil is returned when RegisterHealthCheck is given a nil
	// check function. A registered nil check would panic if any caller
	// invoked it directly rather than defensively nil-checking first (as
	// the httpx package does); rejecting it at registration means a nil
	// check function can never reach that map in the first place.
	ErrHealthCheckNil apperrors.Error = "health check function must not be nil"

	// ErrReadinessCheckNil is returned when RegisterReadinessCheck is given
	// a nil check function. See ErrHealthCheckNil for why this is rejected
	// at registration rather than left to each caller to guard against.
	ErrReadinessCheckNil apperrors.Error = "readiness check function must not be nil"

	// ErrDuplicateHealthCheck is returned when a health check name is
	// registered twice.
	ErrDuplicateHealthCheck apperrors.Error = "health check already registered"

	// ErrDuplicateReadinessCheck is returned when a readiness check name is
	// registered twice.
	ErrDuplicateReadinessCheck apperrors.Error = "readiness check already registered"

	// ErrEventBusClosed is returned by an EventBus adapter for a publish or
	// subscribe after the bus was closed.
	ErrEventBusClosed apperrors.Error = "event bus is closed"

	// ErrHandlerNil is returned by an EventBus adapter for a subscribe with a
	// nil handler.
	ErrHandlerNil apperrors.Error = "handler must not be nil"

	// ErrTaskFuncNil is returned when a task is started with a nil function.
	ErrTaskFuncNil apperrors.Error = "task function must not be nil"

	// ErrTaskPanic wraps a panic recovered from a background task.
	ErrTaskPanic apperrors.Error = "panic in background task"

	// ErrTaskErrorsDropped marks the summary error for task errors that were
	// not kept because the stored-error limit was reached.
	ErrTaskErrorsDropped apperrors.Error = "task errors were not kept"
)

// LifecycleState represents the current phase of the Manager's lifecycle.
type LifecycleState int

const (
	StateConfiguring LifecycleState = iota
	StateInitializing
	StateInitialized
	StateStarting
	StateRunning
	StateStopping
	StateStopped
)

func (s LifecycleState) String() string {
	switch s {
	case StateConfiguring:
		return "configuring"
	case StateInitializing:
		return "initializing"
	case StateInitialized:
		return "initialized"
	case StateStarting:
		return "starting"
	case StateRunning:
		return "running"
	case StateStopping:
		return "stopping"
	case StateStopped:
		return "stopped"
	default:
		return unknownName
	}
}

// PanicPolicy controls how the manager reacts to a panic in a supervised task.
type PanicPolicy int

const (
	// PanicPolicyLog recovers from the panic, records it as a task error, and logs it.
	PanicPolicyLog PanicPolicy = iota

	// PanicPolicyPropagate allows the panic to crash the application.
	PanicPolicyPropagate
)

func (p PanicPolicy) valid() bool {
	switch p {
	case PanicPolicyLog, PanicPolicyPropagate:
		return true
	default:
		return false
	}
}

// Manager implements the Registry interface and orchestrates the module lifecycles.
type Manager struct {
	mu          sync.RWMutex
	stateMu     sync.Mutex
	taskMu      sync.Mutex
	services    map[string]any
	modules     map[string]Module
	moduleOrder []string
	orderedMods []Module
	eventBus    EventBus
	loggerCtx   *slog.Logger
	// configLoader is only ever assigned by a ManagerOption (WithConfigLoader)
	// applied inside NewManager's option loop, before the constructed Manager
	// is returned to any caller. There is no exported way to reassign it
	// afterward, so NewManager's return already provides the happens-before
	// edge GetConfig needs; no mutex is required here.
	configLoader func(target any) error
	state        LifecycleState
	tracer       Tracer
	panicPolicy  PanicPolicy
	tasks        map[string]*TaskHandle
	taskErrs     []error
	// taskErrsDropped counts task errors not kept in taskErrs because it
	// already held maxStoredTaskErrors; reported as one summary error.
	taskErrsDropped int
	// taskErrorHandler, if set via WithTaskErrorHandler, is called for
	// every task failure as it happens.
	taskErrorHandler func(ctx context.Context, taskName string, err error)
	// taskCtx/taskCancel are not request-scoped data threaded through a call
	// chain; together they are the current cancellation "generation" shared by
	// every supervised task started via Go, protected by taskMu, and swapped
	// out wholesale by resetTaskCtx after a shutdown. That mutable, lockable
	// pair is intentionally kept as Manager state rather than passed as
	// parameters, which is why it remains a struct field.
	taskCtx         context.Context
	taskCancel      context.CancelFunc
	healthMu        sync.RWMutex
	healthChecks    map[string]func(context.Context) error
	readinessMu     sync.RWMutex
	readinessChecks map[string]func(context.Context) error
	// timingsMu protects the lifecycle timing fields below, following the
	// existing field-per-concern locking pattern (healthMu, readinessMu).
	timingsMu    sync.RWMutex
	initTotal    time.Duration
	startTotal   time.Duration
	initTimings  map[string]time.Duration
	startTimings map[string]time.Duration
	// attribMu protects the service attribution fields below, which
	// Diagnostics reports per module. activeModule is the module whose
	// Init or Start runPhase is currently running ("" outside a phase).
	// Lock order: mu before attribMu (RegisterService and ModuleContract
	// take attribMu while holding mu); never take mu while holding attribMu.
	attribMu         sync.Mutex
	activeModule     string
	serviceProviders map[string]string
	moduleResolves   map[string]map[string]struct{}
	// healthRunner and readinessRunner run checks for DiagnosticsWithChecks,
	// joining a probe that overlaps a still-running call of the same check.
	// They are separate because the runner keys in-flight calls by name, and
	// a health check and a readiness check may share one.
	healthRunner    checkrun.Runner
	readinessRunner checkrun.Runner
}

var _ Registry = (*Manager)(nil)

// NewManager creates a new instance of Manager.
//
// eb may be nil, in which case a no-op EventBus is used. logger may be nil,
// in which case slog.Default() is used. NewManager returns
// ErrInvalidPanicPolicy if WithPanicPolicy is given a value outside the
// defined PanicPolicy enum.
func NewManager(opts ...ManagerOption) (*Manager, error) {
	taskCtx, taskCancel := context.WithCancel(context.Background())
	m := &Manager{
		services:         make(map[string]any),
		modules:          make(map[string]Module),
		moduleOrder:      make([]string, 0),
		eventBus:         noopEventBus{},
		loggerCtx:        slog.Default(),
		state:            StateConfiguring,
		tracer:           noopTracer{},
		panicPolicy:      PanicPolicyLog,
		tasks:            make(map[string]*TaskHandle),
		taskErrs:         make([]error, 0),
		taskCtx:          taskCtx,
		taskCancel:       taskCancel,
		healthChecks:     make(map[string]func(context.Context) error),
		readinessChecks:  make(map[string]func(context.Context) error),
		serviceProviders: make(map[string]string),
		moduleResolves:   make(map[string]map[string]struct{}),
	}
	for _, opt := range opts {
		opt(m)
	}
	if m.eventBus == nil {
		m.eventBus = noopEventBus{}
	}
	if m.loggerCtx == nil {
		m.loggerCtx = slog.Default()
	}
	if m.tracer == nil {
		m.tracer = noopTracer{}
	}
	if !m.panicPolicy.valid() {
		taskCancel()
		return nil, fmt.Errorf("%w: %d", ErrInvalidPanicPolicy, m.panicPolicy)
	}
	if m.configLoader == nil {
		m.loggerCtx.Warn("no config loader configured; GetConfig will return an error until WithConfigLoader is used")
	}
	return m, nil
}

// EventBus implements Registry.
func (m *Manager) EventBus() EventBus {
	return m.eventBus
}

// GetConfig implements Registry.
func (m *Manager) GetConfig(target any) error {
	if m.configLoader == nil {
		return ErrNoConfigLoader
	}
	return m.configLoader(target)
}

// Logger implements Registry.
func (m *Manager) Logger() *slog.Logger {
	return m.loggerCtx
}

func (m *Manager) startSpan(ctx context.Context, spanName string, attrs map[string]any) (context.Context, Span) {
	parentSC := m.tracer.SpanContextFromContext(ctx)
	childCtx, span := m.tracer.Start(ctx, spanName, attrs)
	childSC := m.tracer.SpanContextFromContext(childCtx)

	if childSC.IsValid() {
		if m.loggerCtx.Enabled(childCtx, slog.LevelDebug) {
			m.loggerCtx.DebugContext(childCtx, "span started",
				slog.String(logKeySpanName, spanName),
				slog.String(logKeyTraceID, childSC.TraceID()),
				slog.String(logKeySpanID, childSC.SpanID()),
				slog.String(logKeyParentSpanID, parentSC.SpanID()),
			)
		}
	}
	return childCtx, span
}

// State returns the current lifecycle state of the manager.
func (m *Manager) State() LifecycleState {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.state
}

func (m *Manager) setState(s LifecycleState) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.state = s
}

func (m *Manager) closeEventBus(ctx context.Context) error {
	m.mu.Lock()
	eb := m.eventBus
	m.mu.Unlock()

	if eb == nil {
		return nil
	}
	m.loggerCtx.InfoContext(ctx, "closing event bus")
	if err := eb.Close(ctx); err != nil {
		return fmt.Errorf("failed to close event bus: %w", err)
	}
	return nil
}
