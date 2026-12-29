# Modulex Diagnostics Guide

This guide covers `Manager.ModuleContract` and `Manager.Diagnostics`: two
machine-readable, JSON-marshalable exports of a manager's state, intended for
logging, support tickets, and diffing module topology across deployments.

Both are read-only snapshots. Calling them does not mutate manager state and
is safe to call from any lifecycle state, including before `InitModules` has
run.

## ModuleContract

`ModuleContract` describes the registered modules and their declared
dependency edges:

```go
type ModuleContract struct {
    Modules []ModuleContractEntry `json:"modules"`
}

type ModuleContractEntry struct {
    Name      string   `json:"name"`
    DependsOn []string `json:"depends_on"`
    Provides  []string `json:"provides,omitempty"`
    Resolves  []string `json:"resolves,omitempty"`
}

func (m *Manager) ModuleContract() ModuleContract
```

Modules are sorted alphabetically by name, and each module's `DependsOn` list
is sorted alphabetically as well. This makes `ModuleContract()` produce
byte-identical JSON across repeated calls against the same manager state, so
it can be committed to source control or compared between two versions of an
application to detect real topology changes rather than incidental map or
slice ordering noise.

This is a different, purpose-built export from the existing
`Manager.ExportDAG`, which renders a Mermaid graph for human-readable
documentation. Use `ExportDAG` for diagrams; use `ModuleContract` for
anything that needs to be parsed or diffed programmatically.

```go
contract := manager.ModuleContract()
b, err := json.Marshal(contract)
if err != nil {
    return err
}
fmt.Println(string(b))
// {"modules":[{"name":"billing","depends_on":["accounts"]},{"name":"accounts","depends_on":[]}]}
```

### Provided and resolved services

`Provides` and `Resolves` answer "which module owns this service, and who
depends on it through the registry?" They are **observed, not declared**:
the manager records every service name passed to `RegisterService` and
every name successfully looked up with `ResolveService` while a module's
`Init` or `Start` is running, and attributes it to that module. The typed
`Provide` and `Resolve` helpers go through the same two methods, so they are
covered too.

What this does and does not see:

- Both lists are empty until `InitModules` has run, and both are omitted
  from JSON when empty, so a contract captured before `InitModules` (or for
  a module that never touches the registry) is byte-identical to the output
  of earlier versions.
- A service registered by the composition root before `InitModules` has no
  providing module and appears in no `Provides` list (it still appears in
  `Diagnostics.Services`).
- A failed lookup (`ErrServiceNotFound`) is not a resolution.
- Lookups made outside `Init`/`Start` (from a supervised task, an HTTP
  handler, or the composition root) are not attributed.
- Dependencies passed by constructor injection never touch the registry and
  are invisible here; `DependsOn` remains the declared ordering edge.
- Modules run one at a time, so attribution is by "which module is
  running", not by goroutine: a registry call from another goroutine while a
  module's `Init` or `Start` is running is attributed to that module.

```json
{"modules":[
  {"name":"billing","depends_on":["storage"],"resolves":["config","store"]},
  {"name":"storage","depends_on":[],"provides":["clock","store"],"resolves":["config"]}
]}
```

## Diagnostics

`Diagnostics` is a broader snapshot of the manager's runtime state:

```go
type Diagnostics struct {
    State           string           `json:"state"`
    Modules         ModuleContract   `json:"modules"`
    Services        []string         `json:"services"`
    Tasks           []TaskDiagnostic `json:"tasks"`
    HealthChecks    []string         `json:"health_checks"`
    ReadinessChecks []string         `json:"readiness_checks"`
    Timings         LifecycleTimings `json:"timings,omitempty"`
}

type TaskDiagnostic struct {
    Name string `json:"name"`
    Done bool   `json:"done"`
    Err  string `json:"error,omitempty"`
}

type LifecycleTimings struct {
    InitModules  time.Duration  `json:"init_modules_ns,omitempty"`
    StartModules time.Duration  `json:"start_modules_ns,omitempty"`
    ModuleInit   []ModuleTiming `json:"module_init,omitempty"`
    ModuleStart  []ModuleTiming `json:"module_start,omitempty"`
}

type ModuleTiming struct {
    Name       string        `json:"name"`
    DurationNs time.Duration `json:"duration_ns"`
}

func (m *Manager) Diagnostics() Diagnostics
```

### Safe to log or attach to a support ticket

`Diagnostics` is designed to be safe to export, log, or paste into a support
ticket without a secrets review:

- `Services` contains only the sorted **names** under which services were
  registered via `RegisterService`. The registered values themselves — which
  may be database clients, API keys, or other arbitrary application state —
  are never included.
- `HealthChecks` and `ReadinessChecks` contain only the sorted names of
  registered checks, never the check function bodies or anything they might
  close over.
- `Tasks` contains only each supervised task's name, whether it has finished,
  and its final error as a string (`TaskDiagnostic.Err`) — the same
  information already available today via `TaskHandle.Wait`. No task
  closures, contexts, or internal manager synchronization state is exposed.
- `Timings` contains only durations, never module internals.

If you need finer-grained provenance or a versioned export schema, see
MOD-66 (out of scope for this guide).

### Lifecycle timings

`Timings` reports how long the `InitModules` and `StartModules` phases took,
both in total and per module, once those phases have run:

- `InitModules` / `StartModules` are the total wall-clock duration of the
  respective phase, as a `time.Duration` (JSON-encoded as nanoseconds).
- `ModuleInit` / `ModuleStart` list each module's individual duration for that
  phase, sorted alphabetically by module name.

Timings are zero-valued (and, for the per-module slices, `nil`/omitted from
JSON) until the corresponding phase has actually run — they are never
fabricated. A phase that fails partway through still records durations for
every module that was attempted before the failure.

### Task visibility

`Tasks` reflects the manager's currently tracked supervised tasks (started via
`Registry.Go`). A task that has already finished is removed from the
manager's internal tracking before its `TaskHandle` reports completion, so a
finished task will not appear in `Tasks` at all — this mirrors the manager's
existing behavior for `StopModules`, which is the single source of truth for
already-collected task errors. A task that is still running appears with
`Done: false` and an empty `Err`.

### Health and readiness status: `DiagnosticsWithChecks`

`Diagnostics` lists check **names** only, because it never runs application
code. To include each check's current outcome, call
`DiagnosticsWithChecks`, which returns the same snapshot with two extra
fields filled in:

```go
type CheckResult struct {
    Name       string        `json:"name"`
    Status     string        `json:"status"` // pass, fail, timeout, panic, nil
    DurationNs time.Duration `json:"duration_ns"`
    Error      string        `json:"error,omitempty"`
}

type CheckDiagnosticsOptions struct {
    Timeout       time.Duration // per check; zero means DefaultCheckTimeout (5s)
    IncludeErrors bool
}

func (m *Manager) DiagnosticsWithChecks(ctx context.Context, opts CheckDiagnosticsOptions) Diagnostics
```

- `HealthStatus` and `ReadinessStatus` (JSON `health_status`,
  `readiness_status`) hold one `CheckResult` per registered check, sorted
  by name. Plain `Diagnostics` leaves them `nil`, so they are omitted from
  its JSON.
- Checks run concurrently, each bounded by `opts.Timeout` and `ctx`. A
  check that returns a context error, or does not return in time, reports
  `timeout`; a panicking check is recovered and reports `panic`; a `nil`
  check function reports `nil`.
- **Error text is redacted by default.** Check errors commonly wrap driver
  errors with DSNs, hostnames, or SQL, so `Error` is empty unless
  `IncludeErrors` is true. With the default, the snapshot keeps the
  "safe to attach to a support ticket" guarantee above.
- A check that ignores its context keeps running after its `timeout` result
  is reported; an overlapping later call waits on that same run rather than
  starting a second copy (the same behavior as `httpx`'s health handlers).

To serve this over HTTP, `httpx.DiagnosticsHandler(manager, opts...)`
writes `DiagnosticsWithChecks` as JSON, optionally with a
`workerpool.Monitor`'s pool stats as `worker_pools` (see the
[httpx README](../../httpx/README.md)).

### Example

```go
diag := manager.Diagnostics()
b, err := json.Marshal(diag)
if err != nil {
    return err
}
logger.Info("modulex diagnostics", slog.String("diagnostics", string(b)))
```

Example output (formatted for readability):

```json
{
  "state": "running",
  "modules": {
    "modules": [
      {"name": "accounts", "depends_on": []},
      {"name": "billing", "depends_on": ["accounts"]}
    ]
  },
  "services": ["accounts.Repository", "billing.Service"],
  "tasks": [
    {"name": "billing.reconciler", "done": false}
  ],
  "health_checks": ["accounts.db"],
  "readiness_checks": ["billing.upstream"],
  "timings": {
    "init_modules_ns": 1234567,
    "start_modules_ns": 456789,
    "module_init": [
      {"name": "accounts", "duration_ns": 600000},
      {"name": "billing", "duration_ns": 634567}
    ],
    "module_start": [
      {"name": "accounts", "duration_ns": 200000},
      {"name": "billing", "duration_ns": 256789}
    ]
  }
}
```
