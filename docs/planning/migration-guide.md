# Modulex v0 Migration Guide

This guide covers breaking changes introduced during the v0 development series
and how to update existing code. v0 releases do not guarantee API stability;
this document is updated with each breaking change to ease upgrades.

## Migrating to v0.19.0: adapters in their own modules

From v0.19.0 the `nats`, `rabbitmq`, `watermill` and `grpc` adapters are
separate Go modules, like `connect` and `kafka` already were. Import paths do
not change, but the root `github.com/mediusfy/modulex` module no longer
contains these packages, so a build that imports one of them fails with
`no required module provides package github.com/mediusfy/modulex/nats` until
you add the adapter's module.

### Before

```bash
go get github.com/mediusfy/modulex@v0.18.0   # brings nats, rabbitmq, watermill, grpc
```

### After

```bash
go get github.com/mediusfy/modulex@v0.19.0
go get github.com/mediusfy/modulex/nats@latest   # once per adapter you import
go mod tidy
```

### What changed and why

- Each adapter is tagged on its own as `<adapter>/vX.Y.Z` (for example
  `nats/v0.19.0`) and requires modulex v0.19.0 or later.
- The root module no longer pulls in `nats-server/v2`, `nats.go`,
  `amqp091-go`, `watermill` or `google.golang.org/grpc`, so consumers that use
  none of these adapters build with fewer dependencies.
- Keep the adapter and the root module at versions released together: an
  older adapter tag may not build against a newer root, and the other way
  round.

## Migrating `Registry.Go` to the error-returning signature

The supervised task API now requires task functions to return an error and
returns a `*TaskHandle` plus an error from `Go`.

### Before

```go
err := manager.Go(ctx, "worker", func(ctx context.Context) {
    // do work until ctx is cancelled
})
```

### After

```go
handle, err := manager.Go(ctx, "worker", func(ctx context.Context) error {
    // do work until ctx is cancelled
    return nil
})
if err != nil {
    return err
}

// Later, await the task explicitly if needed.
if taskErr := handle.Wait(); taskErr != nil {
    // handle task error
}
```

### What changed and why

- Task functions now return `error` so that supervised task failures can be
  observed and propagated during shutdown.
- `Go` returns `(*TaskHandle, error)` to support explicit waiting and to surface
  registration errors such as duplicate task names or lifecycle state mismatches.

## Migrating event-bus adapters to subpackages

The NATS, RabbitMQ, and Watermill `EventBus` adapters moved from the root
package to dedicated subpackages. Import paths and constructor names changed.

### Before

```go
import "github.com/mediusfy/modulex"

natsBus := modulex.NewNATSEventBus(conn)
rabbitBus := modulex.NewRabbitMQEventBus(ch)
watermillBus := modulex.NewWatermillEventBus(pubSub)
```

### After

```go
import (
    natsadapter "github.com/mediusfy/modulex/nats"
    rabbitadapter "github.com/mediusfy/modulex/rabbitmq"
    watermilladapter "github.com/mediusfy/modulex/watermill"
)

natsBus := natsadapter.NewEventBus(conn)
rabbitBus := rabbitadapter.NewEventBus(ch)
watermillBus := watermilladapter.NewEventBus(0, false, false)
```

### What changed and why

- Adapter types are now named `EventBus` in each subpackage.
- Constructors are now `NewEventBus` in each subpackage.
- This keeps the core package focused on lifecycle orchestration and avoids
  forcing optional framework dependencies on consumers that do not use them.

## Migrating Chi router usage

`NewManager` no longer accepts a Chi router, and `Registry.Router()` is removed.
Applications that use Chi register the router as a typed service and modules
resolve it in `Init`.

### Before

```go
import (
    gochi "github.com/go-chi/chi/v5"
    "github.com/mediusfy/modulex"
)

router := gochi.NewRouter()
mgr := modulex.NewManager(modulex.WithEventBus(router), modulex.WithLogger(eb), modulex.WithConfigLoader(logger), configLoader)

func (m *Module) Init(ctx context.Context, reg modulex.Registry) error {
    reg.Router().Get("/api/incidents", m.listIncidents)
    return nil
}
```

### After

```go
import (
    gochi "github.com/go-chi/chi/v5"
    "github.com/mediusfy/modulex"
    modulexchi "github.com/mediusfy/modulex/chi"
)

router := gochi.NewRouter()
mgr, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger), modulex.WithConfigLoader(configLoader))
if err != nil {
    // handle error
}
if err := modulexchi.RegisterRouter(mgr, router); err != nil {
    // handle error
}

func (m *Module) Init(ctx context.Context, reg modulex.Registry) error {
    r, err := modulexchi.ResolveRouter(reg)
    if err != nil {
        return err
    }
    r.Get("/api/incidents", m.listIncidents)
    return nil
}
```

### What changed and why

- The core package no longer depends on Chi, so consumers that do not serve
  HTTP do not pull in `github.com/go-chi/chi/v5`.
- Chi integration lives in `modulex/chi` and uses the existing typed service
  registry for clean, type-safe wiring.

## Migrating OpenTelemetry tracing

The core package no longer exposes `Registry.Tracer()` or uses the global
OpenTelemetry tracer. Tracing is opt-in via `modulex.WithTracer`.

### Before

```go
import "github.com/mediusfy/modulex"

mgr := modulex.NewManager(modulex.WithEventBus(router), modulex.WithLogger(eb), modulex.WithConfigLoader(logger), configLoader)
// Spans were created using the global OTel tracer from Registry.Tracer().
```

### After

```go
import (
    "github.com/mediusfy/modulex"
    modulexotel "github.com/mediusfy/modulex/otel"
)

mgr, err := modulex.NewManager(
    modulex.WithEventBus(eb),
    modulex.WithLogger(logger),
    modulex.WithConfigLoader(configLoader),
    modulex.WithTracer(modulexotel.NewTracer(tp)),
)
if err != nil {
    // handle error
}
```

### What changed and why

- Tracing is now optional. Consumers that do not need it use the built-in
  no-op tracer with zero extra dependencies.
- The OpenTelemetry adapter lives in `modulex/otel` and accepts a
  `TracerProvider`, avoiding reliance on the global tracer provider.

## Migrating to optional `Start` and `Stop` lifecycle capabilities

The `Module` interface no longer requires `Start` and `Stop`. These are now
optional capabilities defined by `modulex.Starter` and `modulex.Stopper`.

### Before

```go
func (m *MyModule) Name() string        { return "my-module" }
func (m *MyModule) DependsOn() []string { return nil }
func (m *MyModule) Init(ctx context.Context, reg modulex.Registry) error {
    return nil
}
func (m *MyModule) Start(ctx context.Context) error { return nil }
func (m *MyModule) Stop(ctx context.Context) error  { return nil }
```

### After

```go
func (m *MyModule) Name() string        { return "my-module" }
func (m *MyModule) DependsOn() []string { return nil }
func (m *MyModule) Init(ctx context.Context, reg modulex.Registry) error {
    return nil
}
```

If the module needs to start background work, add `Start`:

```go
func (m *MyModule) Start(ctx context.Context) error {
    // start listeners, background tasks, etc.
    return nil
}
```

If the module needs to release resources, add `Stop`:

```go
func (m *MyModule) Stop(ctx context.Context) error {
    // close connections, flush state, etc.
    return nil
}
```

### What changed and why

- Simple modules no longer need no-op `Start` and `Stop` methods.
- Lifecycle capabilities are explicit: `modulex.Starter` for startup work and
  `modulex.Stopper` for shutdown cleanup.
- The manager skips modules that do not implement these interfaces.

## Migrating to the error-returning `NewManager` constructor

`NewManager` now returns `(*Manager, error)` instead of `*Manager`.
Construction fails if `WithPanicPolicy` is given a value outside the defined
`PanicPolicy` enum. A `nil` event bus is still accepted and defaults to a
no-op implementation, so passing `nil` for local development remains valid.

### Before

```go
mgr := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger), modulex.WithConfigLoader(configLoader))
```

### After

```go
mgr, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger), modulex.WithConfigLoader(configLoader))
if err != nil {
    // handle error
}
```

### What changed and why

- Construction can now fail fast on invalid configuration instead of storing
  it silently and surfacing confusing behavior later.
- This is a breaking signature change; all call sites must be updated to
  handle the returned error.

## Renaming single-method capability interfaces to Go's `-er` convention

Several single-method capability interfaces have been renamed so their names
follow the standard Go convention of suffixing single-method interfaces with
`-er` (e.g. `io.Reader`, `io.Closer`). No method signatures changed — only the
interface names.

| Before | After |
| --- | --- |
| `modulex.Startable` | `modulex.Starter` |
| `modulex.Stoppable` | `modulex.Stopper` |
| `modulex.ServiceRegistrar` | `modulex.ServiceRegisterer` |
| `modulex.HealthCheckRegistrar` | `modulex.HealthCheckRegisterer` |
| `modulex.ReadinessRegistrar` | `modulex.ReadinessRegisterer` |

### Before

```go
func (m *Module) Start(ctx context.Context) error { /* ... */ }

var _ modulex.Startable = (*Module)(nil)

func NewService(reg modulex.ServiceRegistrar) *Service { /* ... */ }
```

### After

```go
func (m *Module) Start(ctx context.Context) error { /* ... */ }

var _ modulex.Starter = (*Module)(nil)

func NewService(reg modulex.ServiceRegisterer) *Service { /* ... */ }
```

### What changed and why

- Renamed for consistency with the rest of the capability interfaces
  (`ServiceResolver`, `EventBusProvider`, ...), which already end in `-er`.
- Purely a type-name change: method sets and behavior are unchanged, so a
  simple find-and-replace of the type name is sufficient to migrate.
- The corresponding `mocks/*.go` files generated by `mockery` were renamed to
  match (e.g. `mocks/Startable.go` -> `mocks/Starter.go`).

## Migrating to v0.13.0 typed-constant sentinel errors

Exported sentinel errors (for example `modulex.ErrCircularDependency`,
`grpc.ErrNotFound`, `patchapply.Err…`, `approval.ErrCommandNotFound` and
`webhook.ErrBadSignature`) changed from
`var X = errors.New(...)` to typed constants of `apperrors.Error`.

### What keeps working

```go
if errors.Is(err, modulex.ErrCircularDependency) { /* unchanged */ }
```

`errors.Is`, `errors.As`, `%w` wrapping and comparison with `==` behave as
before.

### What breaks

```go
modulex.ErrCircularDependency = errors.New("custom") // no longer compiles
p := &modulex.ErrCircularDependency                  // cannot take the address
```

Replace reassignment in tests with a wrapped error, and any code that took a
sentinel's address with the value itself. Run `make check-api-compat` against
`v0.12.0` for the complete list of the 45 affected identifiers.

## Migrating `contract.Load` (`(*Contract, error)`)

`contract.Load(root string)` now returns `(*Contract, error)` instead of
`(c *Contract, present bool, err error)`:

- `(nil, nil)` means `modulex.agent.yaml` is absent.
- `(nil, *contract.ParseError)` means the file is present but failed YAML parsing
  (inspect with `var pe *contract.ParseError; errors.As(err, &pe)`).
- `(nil, err)` means an I/O, non-regular-file, or size-limit error.
- `(c, nil)` means the contract was read and parsed.

## Migrating to v0.17.0

### Package-level defaults are now functions

`discovery.ClassificationRules`, `review.Checks`, `verify.FullGates` and
`semindex.DefaultMarkerReader` were exported variables. They are now
functions that return a fresh copy on every call, so editing the result no
longer changes what `ClassifyCommand` treats as safe, what `Review` runs or
what `PlanFor` recommends.

#### Before

```go
rules := discovery.ClassificationRules
for _, c := range review.Checks { /* ... */ }
gates := verify.FullGates
reader := semindex.DefaultMarkerReader
```

#### After

```go
rules := discovery.ClassificationRules()
for _, c := range review.Checks() { /* ... */ }
gates := verify.FullGates()
reader := semindex.DefaultMarkerReader()
```

Code that assigned to or edited `ClassificationRules`, `Checks` or
`FullGates` to change library behaviour no longer has that effect, by design.
For semantic indexing, pass your own `semindex.RootReader` where one is
accepted instead of replacing `DefaultMarkerReader`.

### Errors match with `errors.Is`

Errors callers inspect now wrap exported sentinels (for example
`modulex.ErrDuplicateHealthCheck`, `modulex.ErrTaskPanic`,
`grpc.ErrAlreadyStarted`, `workerpool.ErrNilTask`). Replace string matching
with `errors.Is`. The duplicate health and readiness check message now reads
`health check already registered: "name"`, so tests that compared the old
text need updating.

### PR review service: invalid environment values fail start-up

`services/prreview` no longer falls back to the default when one of these
variables is set to a value it cannot use. The receiver or worker exits at
start-up with an error naming the variable instead:

| Variable | Service | Accepted values | Default when unset |
|---|---|---|---|
| `LEASE_TTL` | worker | positive Go duration, e.g. `20m` | `20m` |
| `NATS_WORKER_CONCURRENCY` | worker | integer >= 1 | `5` |
| `RATE_LIMIT_PER_HOUR` | receiver | integer >= 0 | `60` |

Each variable is checked when it is read, so the process stops at the first
invalid one. `NATS_WORKER_CONCURRENCY` is read after the worker has opened its
store and NATS connections; those are closed again before it exits, and no
task is consumed. Before upgrading a deployment, check all three variables
are unset or valid.

## General upgrade checklist

1. Update imports for any moved adapters.
2. Replace `Registry.Go` call sites with the new signature.
3. Replace `Registry.Router()` usage with `modulex/chi.ResolveRouter` after
   registering the router via `modulex/chi.RegisterRouter`.
4. Replace `Registry.Tracer()` usage with a tracer injected via
   `modulex.WithTracer`.
5. Review task functions to return meaningful errors instead of ignoring them.
6. Remove no-op `Start` and `Stop` methods from modules that do not need them;
   add `Start` only for modules that implement `modulex.Starter` and `Stop`
   only for modules that implement `modulex.Stopper`.
7. Run `make test-arch` to verify race and lifecycle behavior.
