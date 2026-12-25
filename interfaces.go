package modulex

import (
	"context"
	"log/slog"
)

// Module represents a self-contained feature module that complies with Hexagonal Architecture.
// It acts as the composition root of the feature, instantiating services and adapters,
// and wiring them through the central registry.
//
// Start and Stop are optional lifecycle capabilities. A module that needs to run
// background work during startup implements Starter; a module that owns resources
// that must be released implements Stopper. The manager skips modules that do not
// implement these interfaces, so simple modules do not require no-op methods.
type Module interface {
	// Name returns the unique, kebab-case name of the feature module.
	Name() (name string)

	// DependsOn returns the names of other modules that this module depends on.
	// The Manager uses this list to sort the modules topologically before initialization.
	DependsOn() (deps []string)

	// Init initializes the module with the registry.
	// This is where modules register their services, register routes, and resolve dependencies.
	Init(ctx context.Context, reg Registry) (err error)
}

// Starter is an optional lifecycle capability for modules that begin background
// work or listeners during startup. The manager calls Start after all modules have
// been initialized successfully.
type Starter interface {
	Start(ctx context.Context) (err error)
}

// Stopper is an optional lifecycle capability for modules that release resources
// during shutdown. The manager calls Stop in reverse topological order when
// stopping the application or rolling back a failed init/start.
//
// Stop must tolerate being called on a module that never reached
// StateRunning: a module whose Init succeeded but whose Start was never
// called (e.g. the application shut down, or Init failed for a later
// dependent module, while this module was only initialized), and a module
// whose own Start call returned an error (Start may have partially acquired
// a resource, such as a listener or a background goroutine, before
// returning that error). In both cases the manager still calls Stop on the
// module so Init- or Start-acquired resources are released; Stop should be
// safe to call even if the corresponding Start never ran or did not
// complete successfully.
type Stopper interface {
	Stop(ctx context.Context) (err error)
}

// ServiceRegisterer is the capability to register a service instance under a
// unique name. Registrations are only permitted before the registry has finished
// initialization.
type ServiceRegisterer interface {
	// RegisterService registers a service implementation under a unique key (e.g. "incidents.Service").
	// Returns ErrRegistryLocked if the registry has already finished initialization.
	RegisterService(name string, svc any) (err error)
}

// ServiceResolver is the capability to resolve a previously registered service
// by name.
type ServiceResolver interface {
	// ResolveService resolves a registered service implementation by name.
	// If the service is not found, it returns ErrServiceNotFound.
	ResolveService(name string) (svc any, err error)
}

// ServiceRegistry combines service registration and resolution.
type ServiceRegistry interface {
	ServiceRegisterer
	ServiceResolver
}

// EventBusProvider is the capability to access the pluggable event bus.
type EventBusProvider interface {
	EventBus() (eb EventBus)
}

// ConfigProvider is the capability to unmarshal configuration values into a
// target structure.
type ConfigProvider interface {
	// GetConfig unmarshals configuration values into the target structure.
	// This abstract config retrieval prevents features from directly reading global configurations.
	GetConfig(target any) (err error)
}

// LoggerProvider is the capability to access the system logger.
type LoggerProvider interface {
	Logger() (logger *slog.Logger)
}

// HealthCheckRegisterer is the capability to register a module health (liveness)
// check.
//
// A health check answers "is this process functioning correctly?" A failing
// health check means the process is broken and should be restarted (e.g. by
// an orchestrator's liveness probe). Contrast this with ReadinessRegisterer,
// which answers "should this process currently receive traffic?" — a failing
// readiness check means the instance should be pulled from load balancing,
// not restarted.
type HealthCheckRegisterer interface {
	// RegisterHealthCheck registers a health (liveness) check function under a
	// unique name.
	RegisterHealthCheck(name string, check func(context.Context) error) (err error)
}

// HealthCheckProvider exposes the registered health (liveness) checks.
type HealthCheckProvider interface {
	HealthChecks() (checks map[string]func(context.Context) error)
}

// ReadinessRegisterer is the capability to register a module readiness check.
//
// A readiness check answers "should this process currently receive traffic?"
// A failing readiness check means the instance is temporarily unable to serve
// requests (e.g. its database pool isn't warm yet, a dependency is
// unreachable, a cache hasn't primed) and should be pulled from the load
// balancer — the process itself is otherwise healthy and should not be
// restarted. Contrast this with HealthCheckRegisterer, whose checks answer "is
// this process functioning correctly?" and whose failures indicate the
// process should be restarted.
//
// The consumer defines what "ready" means for their service by registering
// named check functions; Modulex only abstracts registration, aggregation,
// and HTTP exposure (see modulex/httpx).
type ReadinessRegisterer interface {
	// RegisterReadinessCheck registers a readiness check function under a
	// unique name.
	RegisterReadinessCheck(name string, check func(context.Context) error) (err error)
}

// ReadinessProvider exposes the registered readiness checks.
type ReadinessProvider interface {
	ReadinessChecks() (checks map[string]func(context.Context) error)
}

// TaskSpawner is the capability to start a supervised background task. Tasks
// receive a lifecycle-owned context and are cancelled during shutdown.
type TaskSpawner interface {
	// Go spawns a supervised goroutine to execute background work. It creates a
	// child span when a Tracer is configured, recovers from panics according to
	// the manager's panic policy, and returns a handle that can be used to wait
	// for the task to finish. Tasks are cancelled and awaited during manager
	// shutdown. Returns ErrRegistryLocked if the manager is stopping or stopped,
	// or ErrDuplicateTask if a task with the same name already exists.
	Go(ctx context.Context, taskName string, fn func(ctx context.Context) error) (handle *TaskHandle, err error)
}

// Registry manages the collection of features and cross-cutting platform components.
// It acts as a service locator and event bus hub, preventing features from importing each other directly
// or coupling to specific messaging architectures.
//
// Registry is a composite of smaller capability interfaces. Modules that only
// need a subset of these capabilities can depend on the narrower interfaces
// (ServiceRegistry, EventBusProvider, ConfigProvider, LoggerProvider, or
// TaskSpawner) instead of the full Registry.
type Registry interface {
	ServiceRegistry
	EventBusProvider
	ConfigProvider
	LoggerProvider
	TaskSpawner
	HealthCheckRegisterer
	HealthCheckProvider
	ReadinessRegisterer
	ReadinessProvider
}
