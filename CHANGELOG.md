# Changelog

All notable changes to Modulex are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `make check-scaffold`: generates feature modules with `tools/scaffold` and
  requires them to pass the `modtest` harness and the `modboundary` analyzer
  (which must also reject a planted cross-module import). Part of
  `verify.FullGates`, `review.Checks`, the agent contract's full gates and
  `make ci`.

- `ModuleContractEntry.Provides` and `Resolves`: the services each module
  registered and resolved during its `Init` or `Start`, omitted from JSON
  when empty.

- `Manager.DiagnosticsWithChecks` with `CheckDiagnosticsOptions`,
  `CheckResult`, `DefaultCheckTimeout` and the `CheckStatus*` constants:
  runs every health and readiness check and fills
  `Diagnostics.HealthStatus` and `ReadinessStatus`; check error text is
  redacted unless `IncludeErrors` is set.

- `workerpool.Monitor` (`NewMonitor`, `Snapshot`, `Total`,
  `ProcessorStats`) and `workerpool.Options.Name`/`Monitor`, so every
  adapter's `SubscribeWithOptions`/`SubscribeDurableWithOptions` pool can
  report its stats to one place. `workerpool.Stats` gains `QueueCapacity`
  and JSON tags.

- `modulex agent discover`, `modulex agent inspect` and `modulex agent plan`
  (`agentcli.Discover`, `Inspect`, `Plan`), plus
  `review.FirstProtectedMatch`.

- `tools/mcpserver` `inspect_repository` and `plan_change` tools, backed by
  the new root `agentplan` package that `modulex agent inspect`/`plan` also
  use.

- `httpx.DiagnosticsHandler` (`WithDiagnosticsCheckErrors`,
  `WithDiagnosticsCheckTimeout`, `WithWorkerPools`, `WithDiagnosticsLogger`)
  serves `DiagnosticsWithChecks` and worker pool stats as JSON.

### Changed

- `scripts/check-consumer-boundary.sh` allows the standard-library-only
  `internal/checkrun` package that `DiagnosticsWithChecks` uses.

- Resolved Wave 6 SonarCloud findings across `.github/scripts/ai_context.py`,
  `editors/vscode/src/*`, `services/prreview/Dockerfile`, and Go test/fixture
  files (`approval`, `semindex`, `nats`, `modulex_test.go`, `tools/modboundary`),
  and updated `TECH_DEBT.md`.

## [0.19.0] - 2026-12-29

This release moves the `nats`, `rabbitmq`, `watermill` and `grpc` adapters
into their own Go modules, joining `connect` and `kafka`. Each adapter is now
tagged separately (`<adapter>/vX.Y.Z`) and requires this release or later.

### Added

- `make check-nested-release` (`scripts/check-nested-release.sh`) builds each
  separately tagged adapter module (`connect`, `grpc`, `kafka`, `nats`,
  `rabbitmq`, `watermill`) without its `replace` directive, against the root
  version its `go.mod` requires, the way a consumer of a tag such as
  `connect/v0.1.0` would. Run it before tagging a nested module.
  `COMPATIBILITY.md` now documents the nested-module release order. The
  adapters need v0.19.0 or later, because they use `internal/rpc` or
  `internal/poolsub`, which v0.18.0 does not contain (#308).

- Added `rabbitmq.EventBus.SubscribeDurableWithOptions`, the concurrent mode
  of `SubscribeDurable` (as on JetStream): a bounded `workerpool` runs up to
  `Workers` durable handlers at once with prefetch `Workers + QueueCapacity`,
  keeping ack decisions, retry backoff, the delivery limit and
  dead-lettering but not message order. When the subscription ends,
  deliveries waiting in the pool are returned to the queue at once (#309).

- Wired optional `modulex.Tracer` spans through `services/prreview/receiver`
  (`receiver.handle`) and `services/prreview/worker` (`worker.Handle`,
  `worker.reviewOnce`, `worker.runEngineAndAI`) using nil-safe
  `services/prreview/internal/traceutil` helpers, attaching safe request
  metadata and recording errors on failure (#306).

- Added `apperrors.Flatten` to share `errors.Join` error-tree flattening
  between `agentreview` and `tools/mcpserver` (#305).

- Added `contract.Diagnostic` and `contract.Inspect` to share contract
  load/parse/validation diagnostic handling between `tools/agentcli` and
  `tools/mcpserver` (#304).

### Changed

- Resolved Wave 5 production Go SonarCloud findings by extracting helpers to
  reduce cognitive complexity (`nats`, `services/prreview/{ai,worker}`,
  `tools/modboundary`, `contract`, `review`, `discovery`), replacing
  8-parameter functions with parameter structs (`services/prreview/githubauth`,
  `rabbitmq`), grouping consecutive same-type parameters (`nats/jetstream`,
  `watermill`, `services/prreview/store`), deduplicating flag/prefix/error
  literals (`tools/agentcli/cmd/modulex`, `modtest`, `verify`), and updating
  `TECH_DEBT.md`.

- Extracted `internal/rpc` (`HealthRouter`, `HealthChecker`, `ReadinessService`,
  `ServerErrorConfig`, `DefaultCode`, `LogHiddenError`) to share health-check
  routing and server error mapping between `connect` and `grpc` without
  changing public APIs.

- Extracted `internal/textutil.TruncateUTF8` to share rune-safe string
  truncation between `patchapply` and `services/prreview/ai`.

- Simplified `services/prreview/store` (`nowOrDefault`),
  `services/prreview/worker` (`prepareReview`, `runEngineAndAI`), and
  `services/prreview/engine` (`newGitRunner`, `fetchAndWarm`), split oversized
  test functions in `review/protectedpaths_test.go`, `wire_test.go`, and
  `modulex_test.go`, and updated `TECH_DEBT.md` to archive resolved items.

- Consolidated `patchapply` secret redaction onto `provenance.RedactSecrets`,
  eliminating the duplicate `secretPatterns` list and `redact()` helper.

- Extracted `runDurableFetchLoop` in `nats` to share the pull/backoff loop
  between `durableConsumeLoop` and `concurrentDurableConsumeLoop`.

- Aligned `services/prreview`, `agentdocs`, `tools/scaffold`, and adapter
  packages (`grpc`, `httpx`, `otel`, `nats`, `kafka`, `rabbitmq`) with
  `CODING_STANDARDS.md` by replacing mutable package-level variables with
  helper functions and wrapping `apperrors.Error` sentinels on `fmt.Errorf`
  returns.

- Split `nats/`, `rabbitmq/`, `watermill/`, and `grpc/` (along with
  `examples/hexagonal/`, `examples/deployment/`, and `integration/`) into
  nested Go modules (`github.com/mediusfy/modulex/{nats,rabbitmq,watermill,grpc}`),
  removing `nats-server/v2`, `nats.go`, `amqp091-go`, `watermill`, and direct
  `google.golang.org/grpc` dependencies from the root `go.mod`.

- Extracted shared `internal/poolsub` and `internal/verifygate` helpers,
  unified JetStream durable keep-alive loops, simplified `Worker.reviewOnce`
  and `TestHandle`, and aligned remaining `logKey*` constants.

- Documented repository-wide code review findings in `TECH_DEBT.md`,
  consolidated shared helpers across `health.go`, `diagnostics.go`, `dag.go`,
  `grpc`, `nats`, `review`, `tools/agentcli`, and `services/prreview`, and
  expanded `e2e_test.go` to >=90% core statement coverage.

### Docs

- Synced adapter READMEs (`connect/README.md`, `nats/README.md`,
  `rabbitmq/README.md`, and new `watermill/README.md`), planning guides
  (`docs/planning/agent-cli-guide.md`,
  `docs/planning/eventbus-capabilities-guide.md`,
  `docs/planning/durable-consumer-operations-guide.md`), and the agent
  contract (`modulex.agent.yaml`,
  `contract/testdata/modulex.agent.example.yaml`, `AGENTS.md`, `CLAUDE.md`)
  with current adapter APIs, `verify.PlanForModules`, and `kafka.EventBus`.

### Fixed

- RabbitMQ subscriptions of every kind (`Subscribe`, `SubscribeWithOptions`,
  `SubscribeDurable`) now requeue deliveries their consume loop never read
  when they stop, instead of leaving them unacknowledged until the channel
  closes.

- `editors/tool-surface.json`, the VS Code extension, and the IntelliJ plugin
  now pass `root` to `recommend_verification`, enabling module-aware focused
  checks (`verify.PlanForModules`) for nested modules such as `kafka/` and
  `connect/`.

- `services/prreview` now closes its Firestore or PostgreSQL store client on
  shutdown via `Store.Close()` (`cmd/receiver` and `cmd/worker`).

- `scripts/check-api-compat.sh` now includes `./apperrors` in the compatibility
  surface, and `make vuln` now runs `govulncheck` across all `NESTED_MODULES`
  in addition to the root module.

- `kafka.EventBus` now rejects `kgo.ConsumeTopics` in `WithClientOptions`
  (`ErrConsumeTopicsOption`), marks unresolved `ReplayNew` offsets before
  allowing rebalances, bounds durable handler contexts to the poll's
  rebalance budget, and drains completed async dead-letter writes without
  waiting for the retry sleep window.

### Added
>>>>>>> 6399b93 (refactor: resolve Wave 6 SonarCloud findings)

- `app.WithModuleFactory` registers a factory `func(*modulex.Manager) ([]modulex.Module, error)`
  that constructs modules from the initialized `*modulex.Manager` after
  `WithSetup` runs and before `InitModules` (#301).

- `httpx.NewServerModule` builds a lifecycle-managed HTTP server module
  directly from `*modulex.Manager` (with `WithDependsOn`,
  `WithReadHeaderTimeout`, and `WithServerConfig`), eliminating placeholder
  `&http.Server{}` pointers (#301).

- `httpx` REST/JSON helpers: `WriteJSON`, `DecodeJSON[T]` (bounded by
  `http.MaxBytesReader`, `DisallowUnknownFields`, and single-object check),
  `ErrorMapping`, `DefaultErrorMapping`, `WriteError`, and
  `WithExposeInternalErrors` (#301).

- `modulex.BaseModule` (embeddable no-op `Module`/`Starter`/`Stopper`) and
  `modulex.StartFunc` for lightweight lifecycle modules (#301).

- New `sqldb` package (`github.com/mediusfy/modulex/sqldb`, zero new
  dependencies) providing `NewModule` and `OpenModule` for `*sql.DB`
  readiness checks (`PingContext`) on `Init` and `Close()` on `Stop` (#301).

- `rabbitmq.EventBus` now implements `modulex.DurableConsumer` when built
  with the new `WithExchange` option, which routes `Publish` through a
  durable direct exchange (plain `Subscribe` keeps working: its queue is
  bound too). Each consumer name gets a quorum queue
  `<topic>.<consumer>`; a Nacked message is retried with backoff up to
  `WithDurableMaxDeliver` attempts, then moved to a dead-letter queue
  (`WithDurableRetryBackoff`, `WithDurableDeadLetterSuffix`). Without
  `WithExchange`, `SubscribeDurable` returns `ErrExchangeRequired` (#294).

- `services/prreview` now embeds a stable `<!-- modulex-prreview:comment -->`
  marker in rendered PR review comments and reconciles existing App-owned
  comments via `CommentFinder` / `RESTCommenter.FindComment` when `CommentID`
  is not yet persisted, preventing duplicate comments after a crash or lease
  takeover (#297).

- New Connect adapter, `github.com/mediusfy/modulex/connect`, in its own Go
  module so the root module gains no dependency. It is the Connect
  counterpart of `grpc/`: `ServerErrorInterceptor` maps handler errors
  through an `ErrorMapping` and hides the text of errors that map to
  internal codes (an error that already is a `*connect.Error` passes through
  as is, and `WithExposeInternalErrors` turns hiding off),
  `TranslateError`/`ClientErrorInterceptor` give clients sentinel errors that
  still unwrap to `*connect.Error`, `TraceInterceptor` propagates trace
  context in request headers, and `NewHealthHandler` serves grpc.health.v1
  Check and Watch from the Manager's health and readiness checks. Serve it
  with `httpx.Serve`; `H2CProtocols` enables plaintext HTTP/2 for gRPC
  clients. Releases are tagged `connect/vX.Y.Z` (#292).

- `kafka.EventBus.SubscribeWithOptions` runs broadcast Kafka handlers on a
  bounded `workerpool` (up to `Workers` at once, `QueueCapacity` waiting),
  matching the NATS, RabbitMQ, and Watermill adapters. Handler errors and
  panics are logged, and `Close` drains accepted handlers (#296).

- `mcpserver`'s `recommend_verification` tool now accepts an optional `root`
  parameter. When set, it discovers the repository's Go modules on disk and
  plans via `verify.PlanForModules`; when omitted, it preserves `verify.PlanFor` (#296).

### Changed

- **Breaking:** split `nats/`, `rabbitmq/`, `watermill/`, and `grpc/` (along with
  `examples/hexagonal/`, `examples/deployment/`, and `integration/`) into
  nested Go modules (`github.com/mediusfy/modulex/{nats,rabbitmq,watermill,grpc}`),
  removing `nats-server/v2`, `nats.go`, `amqp091-go`, `watermill`, and direct
  `google.golang.org/grpc` dependencies from the root `go.mod` (#302). The root module no longer contains these packages: add the nested
  module you use with `go get github.com/mediusfy/modulex/<adapter>@latest`.
  See [Migrating to v0.19.0](docs/planning/migration-guide.md#migrating-to-v0190-adapters-in-their-own-modules).

- `grpc.HealthChecker` is now an alias of the shared `internal/rpc` interface
  (same methods, so implementations are unaffected), `grpc.HealthServer` is no
  longer comparable with `==`, and the `ServerErrorInterceptorOption` function
  type now configures an internal type. Code that only calls the exported
  constructors and options is unaffected (#305).

- Resolved Wave 5 production Go SonarCloud findings by extracting helpers to
  reduce cognitive complexity (`nats`, `services/prreview/{ai,worker}`,
  `tools/modboundary`, `contract`, `review`, `discovery`), replacing
  8-parameter functions with parameter structs (`services/prreview/githubauth`,
  `rabbitmq`), grouping consecutive same-type parameters (`nats/jetstream`,
  `watermill`, `services/prreview/store`), deduplicating flag/prefix/error
  literals (`tools/agentcli/cmd/modulex`, `modtest`, `verify`), and updating
  `TECH_DEBT.md` (#307).

- Extracted `internal/rpc` (`HealthRouter`, `HealthChecker`, `ReadinessService`,
  `ServerErrorConfig`, `DefaultCode`, `LogHiddenError`) to share health-check
  routing and server error mapping between `connect` and `grpc` without
  changing public APIs (#305).

- Extracted `internal/textutil.TruncateUTF8` to share rune-safe string
  truncation between `patchapply` and `services/prreview/ai` (#305).

- Simplified `services/prreview/store` (`nowOrDefault`),
  `services/prreview/worker` (`prepareReview`, `runEngineAndAI`), and
  `services/prreview/engine` (`newGitRunner`, `fetchAndWarm`), split oversized
  test functions in `review/protectedpaths_test.go`, `wire_test.go`, and
  `modulex_test.go`, and updated `TECH_DEBT.md` to archive resolved items (#305).

- Consolidated `patchapply` secret redaction onto `provenance.RedactSecrets`,
  eliminating the duplicate `secretPatterns` list and `redact()` helper (#304).

- Extracted `runDurableFetchLoop` in `nats` to share the pull/backoff loop
  between `durableConsumeLoop` and `concurrentDurableConsumeLoop` (#304).

- Aligned `services/prreview`, `agentdocs`, `tools/scaffold`, and adapter
  packages (`grpc`, `httpx`, `otel`, `nats`, `kafka`, `rabbitmq`) with
  `CODING_STANDARDS.md` by replacing mutable package-level variables with
  helper functions and wrapping `apperrors.Error` sentinels on `fmt.Errorf`
  returns (#304).

- Extracted shared `internal/poolsub` and `internal/verifygate` helpers,
  unified JetStream durable keep-alive loops, simplified `Worker.reviewOnce`
  and `TestHandle`, and aligned remaining `logKey*` constants (#300).

- Documented repository-wide code review findings in `TECH_DEBT.md`,
  consolidated shared helpers across `health.go`, `diagnostics.go`, `dag.go`,
  `grpc`, `nats`, `review`, `tools/agentcli`, and `services/prreview`, and
  expanded `e2e_test.go` to >=90% core statement coverage (#303).

### Docs

- Synced adapter READMEs (`connect/README.md`, `nats/README.md`,
  `rabbitmq/README.md`, and new `watermill/README.md`), planning guides
  (`docs/planning/agent-cli-guide.md`,
  `docs/planning/eventbus-capabilities-guide.md`,
  `docs/planning/durable-consumer-operations-guide.md`), and the agent
  contract (`modulex.agent.yaml`,
  `contract/testdata/modulex.agent.example.yaml`, `AGENTS.md`, `CLAUDE.md`)
  with current adapter APIs, `verify.PlanForModules`, and `kafka.EventBus` (#299).

### Fixed

- RabbitMQ subscriptions of every kind (`Subscribe`, `SubscribeWithOptions`,
  `SubscribeDurable`, `SubscribeDurableWithOptions`) now requeue deliveries
  their consume loop never read when they stop, instead of leaving them
  unacknowledged until the channel closes (#309).

- `editors/tool-surface.json`, the VS Code extension, and the IntelliJ plugin
  now pass `root` to `recommend_verification`, enabling module-aware focused
  checks (`verify.PlanForModules`) for nested modules such as `kafka/` and
  `connect/` (#298).

- `services/prreview` now closes its Firestore or PostgreSQL store client on
  shutdown via `Store.Close()` (`cmd/receiver` and `cmd/worker`) (#298).

- `scripts/check-api-compat.sh` now includes `./apperrors` in the compatibility
  surface, and `make vuln` now runs `govulncheck` across all `NESTED_MODULES`
  in addition to the root module (#298).

- `kafka.EventBus` now rejects `kgo.ConsumeTopics` in `WithClientOptions`
  (`ErrConsumeTopicsOption`), marks unresolved `ReplayNew` offsets before
  allowing rebalances, bounds durable handler contexts to the poll's
  rebalance budget, and drains completed async dead-letter writes without
  waiting for the retry sleep window (#293).

- `verify.PlanFor` now recognizes the `kafka/` and `connect/` nested Go
  modules and recommends module-local `go -C <dir> test ./...` / `go -C <dir>
  vet ./...` checks instead of root-module patterns (#296).

## [0.18.0] - 2026-12-27

### Added

- `make ci` runs locally the checks the CI workflow runs (tidy, formatting,
  race tests, integration smoke, lint, govulncheck, the boundary checks,
  API compatibility, CHANGELOG check and the nested modules), for use when
  GitHub Actions is backed up. `make -k ci` reports every failing check (#281).

- `nats.EventBus.SubscribeWithOptions` runs core NATS handlers on a
  bounded `workerpool` (up to `Workers` at once, `QueueCapacity` waiting),
  matching the Watermill and RabbitMQ adapters. Handler errors and panics
  are still logged; `Close` waits for accepted handlers (#287).

- `verify.PlanForModules(changedFiles, modules)` maps changed files to
  focused checks using the Go modules `discovery.Discover` found on disk
  instead of the hardcoded `tools/`, `services/` convention. `modulex agent
  verify` now uses it (#287).

- `nats.JetStreamEventBus.SubscribeDurableWithOptions` runs up to
  `workerpool.Options.Workers` durable handlers at once for one
  subscription (ADR-0034 item 4). Ordering within the subscription is
  relaxed; acks still happen only after a handler returns, queued messages
  are kept alive with in-progress acks, and unstarted messages are handed
  back when the subscription ends. `SubscribeDurable` is unchanged (#286).

- `discovery.DiscoverContext(ctx, root)` bounds the `git status` call that
  `Discover` makes and returns ctx's error if the scan is cancelled. The MCP
  server passes each request's context through (#285).

- New Kafka adapter, `github.com/mediusfy/modulex/kafka`, in its own Go
  module so the root module gains no dependency. Built on franz-go, it
  implements `modulex.EventBus` (broadcast `Subscribe`, acknowledged
  `Publish` plus `PublishWithKey`) and `modulex.DurableConsumer` (consumer
  groups, in-place retry with backoff up to `WithDurableMaxDeliver`, then a
  `<topic>.dlq` dead-letter topic). Releases are tagged `kafka/vX.Y.Z`.
  Shipped in the v0.18.0 tag but missing from its notes until v0.19.0.

- `grpc.StreamServerErrorInterceptor` and `grpc.StreamClientErrorInterceptor`
  bring the unary error handling to streaming RPCs. The server side maps a
  streaming handler's returned error with the service's `ErrorMapping` and
  hides `codes.Internal`/`codes.Unknown` messages; the client side translates
  every `SendMsg`, `RecvMsg`, `Header` and `CloseSend` error to this
  package's sentinels. `ServerOptions` and `DialOptions` now include them, so
  a streaming handler's unmapped internal error no longer reaches the caller
  verbatim. `ServerOptions` also accepts `ServerErrorInterceptorOption`s,
  such as `WithServerErrorLogger`, and passes them to both interceptors.
  Shipped in the v0.18.0 tag but missing from its notes until v0.19.0.

### Changed

- Trimmed comments in `lifecycle.go`, `tasks.go` and `dag.go` that retold
  earlier versions of the code; no behaviour change.

- The root package's `modulex.go` is split into files by concern
  (`lifecycle.go`, `tasks.go`, `registry.go`, `health.go`, `dag.go`,
  `eventbus.go`, `interfaces.go`, `options.go`, `tracing.go`). No API or
  behaviour change (#283).
- SonarCloud no longer analyses generated `*.pb.go` files (#283).
- `make lint` now enforces three import groups (standard library,
  third-party, then `github.com/mediusfy/modulex/...`) with the `gci`
  formatter; `golangci-lint fmt ./...` fixes violations. Existing files were
  reformatted to match, and `CODING_STANDARDS.md` now shows the module's
  real import path (#284).

### Fixed

- `httpx.Serve` now closes connections still open when graceful shutdown
  runs past its timeout, instead of leaving them and their handlers running
  after the task has ended (#285).
- The PR review worker releases its lease, and the webhook receiver clears
  its duplicate-delivery record, even when the request's context has already
  ended. Before, a review cut short by its deadline blocked the retry until
  the lease expired, and a webhook GitHub hung up on had its redelivery
  dropped as a duplicate (#285).

## [0.17.2] - 2026-12-25

### Changed

- The quickstart, external-consumer and deployment example programs
  (`monolith` and the four `remote` processes) now log to stderr instead of
  discarding their logs, so running them shows what the framework is doing
  (#276).
- The PR review service (`services/prreview`) now declares its dependency
  interfaces in the packages that use them: `worker` and `receiver` define
  the store, queue, GitHub, engine, AI and tenant interfaces they call, and
  the `store`, `queue`, `githubauth`, `engine`, `ai` and `tenants` packages
  export only concrete types. No behaviour change (#277).

## [0.17.1] - 2026-12-23

### Security

- The PR review worker now rejects GitHub App RSA keys smaller than 2048
  bits at startup and before signing. It uses Go's `crypto.SignMessage`
  to sign App JWTs with the RS256 algorithm required by GitHub.

## [0.17.0] - 2026-12-23

Upgrading from v0.16.0: see "Migrating to v0.17.0" in
`docs/planning/migration-guide.md` for the breaking API change and the PR
review service's stricter environment variables.

### Changed

- **Breaking:** `discovery.ClassificationRules`, `review.Checks`,
  `verify.FullGates` and `semindex.DefaultMarkerReader` are now functions
  that return copies. Callers add `()`. Changing the result no longer changes
  which commands `ClassifyCommand` treats as safe, what `Review` runs or what
  `PlanFor` recommends (#271).
- Errors that callers inspect now wrap exported `apperrors.Error` sentinels,
  so they work with `errors.Is` (for example `modulex.ErrDuplicateHealthCheck`,
  `modulex.ErrTaskPanic`, `grpc.ErrAlreadyStarted`, `workerpool.ErrNilTask`).
  Duplicate health and readiness check errors now read
  `health check already registered: "name"`. `.golangci.yml` enables `err113`
  and errcheck `check-type-assertions` (#271).
- `services/prreview`: start-up fails when `LEASE_TTL`,
  `NATS_WORKER_CONCURRENCY` or `RATE_LIMIT_PER_HOUR` is set to an invalid
  value, instead of silently using the default (#271).
- `httpx` logs a failed health/readiness response write instead of dropping
  it, and the rabbitmq/watermill worker pools drain on a context that keeps
  the subscription's values (#271).
- Mock files are named after their interfaces (`mocks/EventBus.go`,
  `Module.go`, `Registry.go`), matching `.mockery.yaml` (#271).
- `.golangci.yml` enables `depguard` and denies `github.com/sirupsen/logrus`
  (use `log/slog`). The hexagonal and remote notification example mains now
  return errors from `run()` and exit once from `main`, so their deferred
  cleanup runs on failure (#272).

### Security

- `services/prreview` resolves `git` through `exec.LookPath`, and CI runs
  `npm ci --ignore-scripts` for the VSCode extension, clearing SonarCloud's
  open PATH and install-script findings. Its go:S5542 finding on the GitHub
  App JWT signature is a false positive (RS256 is PKCS#1 v1.5 signing, which
  GitHub requires), and a new test pins that signature to RS256 (#273).
- `services/prreview`: `GitFetcher.Fetch` passes every task-supplied value
  after `--` and inside `+src:dst` refspecs, and checks out a fixed local
  `prreview-head` branch, so no webhook or task value can be read as a git
  option. This shipped after v0.16.0 was tagged; its entry was previously
  filed under 0.16.0 (#269).

## [0.16.0] - 2026-12-22

### Added

- `modulex.WithTaskErrorHandler` to act on background task failures as they
  happen (#267).
- `rabbitmq.EventBus.PublishBatch`, which waits for all publisher confirms of
  a batch at once instead of one round trip per message (#267).

### Changed

- `make lint` and CI now lint every nested module (`tools/*`,
  `examples/external-consumer`, `services/prreview`), and `make lint` fails
  instead of skipping when golangci-lint is missing. `.golangci.yml` adds
  `sloglint` (`*Context` logging wherever a context is in scope, snake_case
  keys) and `nolintlint`.
- `services/prreview`: the receiver and worker shut down gracefully on
  SIGTERM, draining in-flight requests for up to 10s, and `os.Exit` is called
  only from `main`. Start-up helpers in `internal/bootstrap` return errors.
  HTTP errors go through a new `internal/disposition` package, and error
  response bodies are now the plain status text.
- `services/prreview`: `GitFetcher.Fetch` rejects a head SHA that is not a
  full commit SHA, and a clone URL or base ref that starts with `-` or
  contains whitespace or control characters.
- `tools/modboundary` registers its flags without an `init` function.
- Library logging in `app`, `httpx` and `grpc` uses the `*Context` slog
  variants.

### Fixed

- JetStream durable consumers send in-progress acks, so slow handlers and
  messages queued in a fetched batch are no longer redelivered mid-flight
  (and the PR review service no longer loses retries) (#267).
- Health and readiness checks return at their timeout even when a check
  ignores its context, and such a check now fails (#267).
- A failed `StartModules` stops every initialized module, including ones the
  phase never reached (#267).
- `verify` timeouts kill the command's process group on Unix (only the
  direct child elsewhere), including a background process left holding the
  output after the shell exits, bound how long output is awaited, and keep
  only the output tail (#267).
- Task failures are logged when they happen; stored task errors are capped
  at 100 (#267).
- Adapters warn when a subscription context has a deadline and log when a
  subscription stops because its context ended; core NATS unsubscribes when
  it does (#267).
- Health and readiness probes no longer start a new copy of a check whose
  earlier run is still stuck past its timeout (#267).
- JetStream durable consumers nak the unstarted messages of a fetched batch
  when the subscription context ends, so another consumer takes them at
  once (#267).
- `rabbitmq.EventBus.Publish` and `PublishBatch` reject work once `Close`
  has started (#267).
- A task error that joins a shutdown cancellation with another failure is
  logged and passed to `WithTaskErrorHandler` (#267).
- PR review service: duplicate tasks for an already-reviewed head are
  skipped (a reopened PR is reviewed again, and a late task follows the
  PR's current head), and host `GIT_CONFIG_*` settings are kept when adding
  the auth header (#267).
- PR review service: every task value passed to git follows a `--`, and the
  checkout uses a local ref, so a value can never be read as a git option
  (#267).
- A `verify` command whose shell fails while a background process still
  holds its output also has that process killed (#267).

## [0.15.0] - 2026-12-20

### Changed

- **BREAKING:** `contract.Load(root)` now returns `(*Contract, error)` instead
  of `(*Contract, bool, error)`, returning `(nil, nil)` when absent and
  `*contract.ParseError` when present but unparseable (#191).
- Extracted shared `internal/checkrun` health-check runner (concurrent execution,
  per-check timeout, nil-check guard, panic recovery) used by both `httpx` and
  `grpc` (#192), added `services/prreview/engine` adversarial test table, and
  pinned `services/prreview/Dockerfile` base images by digest.
- Replaced `golang.org/x/sync/errgroup` with stdlib `sync.WaitGroup.Go` in
  `Manager.waitForTasks` and `services/prreview/engine` where goroutines never
  return errors, removing the only external dependency from the core `modulex`
  package (#191).
- Updated `README.md` and `docs/planning/pr-review-adoption-guide.md` for
  first-class CodingWithOneCloud PR Pipeline integration, and removed stale
  downstream/personal-email references across docs and test fixtures.

## [0.14.0] - 2026-12-19

### Added

- Hosted PR reviews update a single progress comment with check results, scoped risk, AI commentary and optional verification evidence.
- Add comment-only PR Pipeline reviews through the pinned organization wrapper; keep existing CI and deterministic checks.
- Docs: PR review adoption guide (`docs/planning/pr-review-adoption-guide.md`,
  linked from the README) — the native deterministic engine job plus optional
  CodingWithOneCloud PR Pipeline AI commentary (GitHub App or reusable workflow).

### Fixed

- Re-queried registered health/readiness checks on every `grpc.HealthServer.Watch`
  tick so checks added after a stream starts are reflected (#189).
- Escaped the Mermaid reserved `end` keyword in `Manager.ExportDAG` (#190),
  allowed short dotted member expressions in `review.ScanSecrets` (#167), and
  switched `scripts/check-consumer-boundary.sh` to an import allowlist (#188).
- Go coding standards & lint enforcement: wrapped `rollbackErr` with `%w` in
  `patchapply`, added exhaustive switch defaults in `modulex` and `verify`,
  fixed `godot` doc comments and `noctx` listener/command calls (`httpx`,
  `discovery`, `semindex`, `gittest`), converted remaining `interface{}` to
  `any`, standardized `logKeyMatchedVia` to `matched_via` in `nats`, switched
  `modtest.quietLogger` to `slog.DiscardHandler`, tightened `.golangci.yml`
  (`errorlint`, `exhaustive`, `gochecknoinits`, `godot`, `revive`), and bumped
  `golang.org/x/net` to `v0.64.0` for `GO-2026-7052`.
- `rabbitmq`, `nats`: `Close` marks the event bus closed only after it has
  finished waiting for in-flight handlers, matching the `watermill` adapter. A
  `Close` whose context expired while handlers were still running now returns
  the timeout error without marking the bus closed, so the retry a caller makes
  with a fresh context waits again instead of returning `nil` while those
  handlers are still running. New publishes and subscriptions are still
  rejected from the moment `Close` starts (#187).
- `review`: `ChangedFiles` runs `git diff` with rename detection disabled
  (`--no-renames`, plus `-c diff.renames=false` so repository or global config
  cannot re-enable it), so a rename is reported as a delete of the old path
  plus an add of the new one. Renaming a protected file to an unprotected path
  — editing its contents in the same commit — no longer hides it from
  `CheckProtectedPaths`, and `find_affected_modules` sees the old path too
  (#182).
- `contract`: `Load` rejects a `modulex.agent.yaml` that is not a regular file
  (symlink, FIFO or device) and caps the read at 1 MiB, so a contract path
  pointing at an unbounded source such as `/dev/zero` can no longer hang or
  exhaust the memory of the reading process (#184).
- `review`: `CheckProtectedPaths` matches `protected_paths` globs with
  `doublestar` instead of a hand-rolled `**` recursion. The old matcher
  re-explored the same suffix pairs once per `**` split point, costing
  `O(n^k)` for `k` `**` segments (5.96s for `k=7` against a 40-segment path,
  roughly 8x per added `**`), so a contract declaring a pattern such as
  `**/**/**/**/**/**/**/**/x.md` could hang a review worker indefinitely —
  remotely triggerable, since `prreview` tenants control both
  `protected_paths` and the diff paths matched against them. The same inputs
  now resolve in microseconds. `CheckProtectedPaths` also checks `ctx` while
  scanning changed files and reports `StatusUnavailable` on a cancelled or
  expired context, so a worker that runs out of deadline part-way through a
  diff is never recorded as having passed the protected-paths gate.
  `Contract.Validate` additionally caps `protected_paths` at 1024 patterns of
  at most 4096 bytes each as defense in depth (#181).

## [0.13.0] - 2026-11-05

This release also ships the `0.12.1` fixes below; `v0.12.1` was prepared but
never tagged.

### Added

- `apperrors`: new package with `apperrors.Error`, a string-backed error type
  so sentinel errors can be declared as constants.
- `integration`: hermetic smoke tests that build and run every `package main`
  entry point (`make test-integration`). A completeness test fails when a new
  entry point is added without a row.

### Changed

- **BREAKING:** 45 exported sentinel errors are now typed constants
  (`apperrors.Error`) instead of `var` values created with `errors.New`, across
  the root package, `app`, `workerpool`, `grpc`, `patchapply`, `approval`,
  `nats`, `review` and `webhook`. `errors.Is` and `errors.As` behave as before;
  code that reassigns a sentinel or takes its address no longer compiles. See
  the v0.13.0 section of the migration guide.
- `grpc`: the health-check timeout is a per-`HealthServer` setting rather than
  a package variable.
- `scaffold`: generated module and service tests are table-driven, and
  `examples/scaffolded-sample` was regenerated from the templates.
- Tests are table-driven throughout, slog attribute keys are `logKey…`
  constants, and long functions (`app.Run`, module sorting, `Manager.Go`,
  exporter setup, `contract.RenderText`, composition-root discovery, diff
  parsing, JetStream and RabbitMQ consume paths) were split without behaviour
  changes.
- `prreview`: the receiver and worker share one internal bootstrap package.
- `scripts/pr-prep.sh`: local pre-PR fast-gate helper that runs `agent handoff`
  against any mediusfy repo, documented in the agent CLI guide.

### Removed

- `modboundary`: the `ContractFileName` shims.

### Fixed

- `rabbitmq`: the integration test closes the event bus before the channel,
  removing a shutdown hang in `TestEventBus_PlainHandlerPanicIsRecovered`.

## [0.12.1] - 2026-11-01

### Fixed

- `nats`: when a durable consumer is deleted between `sub.Fetch` polls, its
  `$JS.API.CONSUMER.MSG.NEXT.<stream>.<consumer>` subject returns
  `nats.ErrNoResponders` rather than `nats.ErrConsumerDeleted` (which broke
  `TestJetStreamEventBus_SubscribeDurable_FetchTerminalErrorStopsLoopPromptly`
  and the `v0.12.0` release workflow after #212 stopped treating
  `nats.ErrNoResponders` as unconditionally terminal). `durableConsumeLoop`
  now probes `ConsumerInfo` on `nats.ErrNoResponders` and exits only when the
  server confirms `nats.ErrConsumerNotFound` or `nats.ErrStreamNotFound`,
  while still backing off and retrying through transient JetStream RAFT leader
  elections.
- `modtest`: `AssertRespectsCancellation` and `AssertRespectsDeadline` now
  signal phase completion via `chan struct{}` instead of discarding an
  `error` receive on `chan error`, fixing `golangci-lint` (`errcheck`) on
  v2.15+.

## [0.12.0] - 2026-11-01

This release contains breaking API changes and behavior changes, so it is
tagged as a minor version (v0.12.0), not a patch.

### Added

- `modulex.ErrTaskHandleNotStarted`: `TaskHandle.Wait` on a zero-value
  handle returns it instead of blocking forever.
- `rabbitmq.WithPublisherConfirms`: opt-in publisher-confirm mode; `Publish`
  waits for the broker's ack/nack instead of returning once the message is
  written to the socket.
- `contract.Unmarshal`, `review.LoadProtectedPathsAtRef` and
  `review.ErrContractUnparseable`: read the protected-path policy as of a git
  ref.
- `grpc.ServerErrorInterceptorOption` with `WithExposeInternalErrors` and
  `WithServerErrorLogger`; `httpx.HandlerOption` with `WithDetailedErrors`
  and `WithHandlerLogger`.
- `patchapply.BatchScope`, `patchapply.RollbackOptions`,
  `ApplyOptions.Token` and `JournalEntry.OriginalMode`.
- `discovery.ClassificationRule.RejectArgs`.
- Hosted PR-review service: opt-in self-hosted backends,
  `STORE_BACKEND=postgres` (with `POSTGRES_DSN`; schema in
  `store/migrations/001_init_schema.sql`) and `QUEUE_BACKEND=nats` (NATS
  JetStream). The Firestore and Cloud Tasks defaults are unchanged.

### Changed

- **Breaking (API):** `grpc.UnaryServerErrorInterceptor` now takes
  `(ErrorMapping, ...ServerErrorInterceptorOption)`; `httpx.HealthHandler`
  and `httpx.ReadinessHandler` now take a trailing `...HandlerOption`.
  Existing calls compile, but code that assigns these functions to a
  variable of the old func type does not.
- **Breaking (API):** `patchapply.Rollback` takes a third `RollbackOptions`
  argument. Its deletions (removing files `Apply` created) are now
  approval-gated like `Apply`'s `Delete: true`: with a nil `Broker` and any
  such entry it deletes nothing and returns an error.
- **Breaking (API):** `discovery.ClassificationRule` is no longer comparable
  (new `RejectArgs` func field).
- **Breaking (behavior):** `grpc.UnaryServerErrorInterceptor` sends the
  generic message `internal error` for `codes.Internal` and `codes.Unknown`
  and logs the real error; `httpx` health/readiness responses report
  `"failed"` for a failing check instead of its error text. Use
  `WithExposeInternalErrors` / `WithDetailedErrors` to restore the old
  output for trusted callers.
- `grpc.HealthServer` runs its checks concurrently (each still under the
  5-second timeout); a nil check or a panicking check counts as unhealthy.
- **Breaking (behavior):** `review.ScanSecrets` only honors the suppression
  marker in the form `// nosecret: <reason>` (a non-empty reason is
  required); a bare `nosecret` substring, a `# nosecret` comment or a marker
  without a reason no longer suppresses a finding. It also now consumes diff
  hunks by their header counts instead of re-matching each line's prefix.
- `Manager.StopModules` now calls `Stop` on every initialized module
  (including ones whose `Start` never ran) and keeps stopping the rest after
  the caller's context expires; a failed `StartModules` rollback also stops
  the module whose own `Start` failed. `Stop` implementations must tolerate
  being called on a module that never started or whose `Start` failed.
- `app.Run`: `WithSetup` and module registration now run under the
  early-exit cleanup, so `WithPostStop` hooks run if they fail, and signals
  revert to their default behavior once shutdown begins so a second
  SIGINT/SIGTERM can force an exit.
- `patchapply.Apply` derives the approval scope's `Resource` from the batch
  itself (`BatchScope`) instead of trusting the caller's value, preserves an
  existing file's permission mode, and creates new files as 0644.
- `approval.Broker` prunes expired and used grants, and `Check` without a
  token consumes the earliest matching grant instead of an arbitrary one.
- `nats.JetStreamEventBus.SubscribeDurable` creates the durable consumer
  itself, so it survives `Close` and restarts as documented; a `Nack` backs
  off exponentially via `NakWithDelay` and the delivery that reaches
  `WithDurableMaxDeliver` is dead-lettered; fetch errors back off up to 30s.
  `nats.EventBus.Close` waits for in-flight handlers and `Subscribe` fails
  after `Close`.
- `rabbitmq` handler contexts are no longer derived from the subscription's
  context (cancelled only by `Close`); `watermill.Publish` no longer
  propagates the publisher's context to handlers (trace context only).
- `scripts/check-api-compat.sh` now covers every public package (it
  previously skipped `contract`, `review`, `discovery`, `approval`, `grpc`,
  `httpx`, `patchapply` and others, which hid the breaking changes above).
- Dependency bumps: `github.com/nats-io/nats.go` to `v1.55.0`,
  `github.com/nats-io/nats-server/v2` to `v2.15.2`, and
  `google.golang.org/grpc` to `v1.85.0`.

### Fixed

- Protected-path enforcement in `review`/`tools/mcpserver`/`tools/agentcli`
  and the hosted engine reads `modulex.agent.yaml` at the base ref and always
  protects the policy file itself, so a PR can no longer remove a path from
  `protected_paths` (or delete the contract) in the same change that touches
  it.
- `discovery.ClassifyCommand`: option smuggling no longer classifies
  `git diff --output=FILE`, `--ext-diff`, `-c` or `make build -f x.mk` as
  safe.
- `nats.JetStreamEventBus.SubscribeDurable` no longer fails when an existing
  durable consumer was created with a different `Replay` policy (JetStream
  cannot change it); the existing policy is kept and a warning is logged.
- The durable consume loop no longer exits permanently on
  `nats.ErrNoResponders`, which a JetStream leader election produces
  transiently.
- `review` pins `LC_ALL=C` for its git calls so detecting a missing contract
  does not depend on git's locale.
- `Manager.ExportDAG`/`ModuleContract` normalize `DependsOn` whitespace and
  empty entries; `Manager.Diagnostics` keeps reporting still-running tasks
  after a shutdown timeout; `workerpool.Handle.Wait` is idempotent.
- `otel`: OTLP endpoints with a path (`http://host:4318/v1`) are split into
  host and path instead of being passed whole as the host.
- Documentation (lifecycle guide, ADR-0033, ADR-0035, diff-review,
  discovery, atomic-patch, approval-broker, gRPC and httpx guides, README)
  updated to match the behavior above.

## [0.11.2] - 2026-10-25

No code or dependency changes; this release exercises the fixed release
workflow.

### Fixed

- `.github/workflows/release.yml` now sets `check-latest: true` on its
  `setup-go` step. The runner's cached `go1.26.9` failed the release's
  `make vuln` gate on GO-2026-6809 (fixed in `go1.26.10`) for both v0.11.0
  and v0.11.1, so neither tag's Release workflow run succeeded and their
  GitHub Releases were created manually.

## [0.11.1] - 2026-10-25

No public API changes; this is a dependency, CI and tooling patch release.

### Added

- Agent guidance in `.ai/` (coding standards, testing, architecture,
  security, and a full-repository review prompt), and a workflow that
  copies each merged PR's "AI Context & Rules Update" section into
  `.ai/recent_context.md`. The PR template gains that section and
  pre-merge checklist items for CI, Sonar and coverage.

### Fixed

- `scripts/check-changelog.sh` now exempts `go.mod`/`go.sum` changes in
  nested modules (not just the root) from requiring a CHANGELOG entry,
  matching its stated dependency-bump exemption. Also tidied
  `examples/external-consumer/go.sum` for the `go-chi/chi/v5` v5.5.0 bump.
- `.github/workflows/release.yml` pinned `go-version: '1.26'` (exact,
  no patch wildcard), which resolved to a stale cached `go1.26.8` on
  the runner and failed the release's `make vuln` gate on CVEs already
  fixed in `go1.26.9`; `ci.yml`'s matching jobs use `'1.26.x'` and were
  unaffected. This caused the v0.11.0 tag's own Release workflow run to
  fail, so its GitHub Release had to be created manually afterward.
  Aligned the version spec with `ci.yml`.
- `tools/modboundary` now depends on `golang.org/x/tools` v0.52.0;
  v0.48.0 could not read Go 1.27 export data, so `make check-module-boundary`
  failed in the PR Review workflow (which builds with the `stable` Go).

### Changed

- Bump `github.com/go-chi/chi/v5` from v5.3.2 to v5.5.0 (root and nested
  modules).
- Bump `github.com/rabbitmq/amqp091-go` from v1.15.0 to v1.16.0 (root and
  nested modules).
- Bump `actions/setup-java` from v6.0.1 to v6.1.0 in the CI workflow.
- Bump `golang.org/x/sync` from v0.23.0 to v0.24.0 (root and nested
  modules).
- Bump `github.com/nats-io/nats-server/v2` from v2.15.0 to v2.15.1 (root and
  nested modules).
- Bump `actions/upload-artifact` from v7.0.1 to v7.0.2 in the CI, PR Review
  and Scorecard workflows.
- Bump `actions/setup-node` from v7.0.0 to v7.1.0 in the CI workflow.
- Bump `actions/checkout` from v4.4.0 to v7.0.1 in the AI recent-context
  workflow.
- Bump `ossf/scorecard-action` from v2.4.4 to v2.5.0 in the Scorecard
  workflow.

## [0.11.0] - 2026-10-11

### Added

- Hosted PR-review AI commentary now supports OpenAI, DeepSeek, and
  Ollama in addition to Anthropic. Each installation selects its
  backend via a `provider` field in its `prreview-ai-<id>` secret;
  ADR-0035's caller-keyed model holds for every provider, including
  Ollama, where the installation supplies and owns its own server.
- Modulex editor plugins for VSCode (`editors/vscode`) and IntelliJ
  (`editors/intellij`), clients of the local read-only MCP server
  (`tools/mcpserver`) per ADR-0035 plan step 5: review a diff against a
  base ref, run focused/full declared verification, discover the
  repository, read the contract, and create a provenance handoff
  envelope — offline, with no hosted backend. Both share one
  editor-agnostic tool-surface description (`editors/tool-surface.json`)
  and hand-rolled stdio JSON-RPC clients with no MCP SDK dependency.
- Hosted PR-review GitHub App on GCP (`services/prreview` +
  `infra/prreview`), the optional zero-setup delivery of the review
  engine per ADR-0035 plan step 6: a scale-to-zero Cloud Run receiver
  (HMAC-verified, delivery-ID-deduped via native Firestore TTL,
  per-installation rate limits) and worker (Firestore per-PR lease
  serialization, installation-scoped tokens, incremental reviews,
  caller-keyed Anthropic commentary that degrades to engine-only,
  single PR comment updated in place, per-installation usage ledger),
  with Terraform for the full stack including a billing budget. No
  always-on datastore; no compute cost while idle.

### Changed

- Protected-path contract parsing (read `modulex.agent.yaml`, treat a
  missing file as absent, fail closed on a parse error) is now shared via
  `contract.Load` instead of being independently reimplemented across the
  CLI, the MCP server, and the hosted PR-review engine.
- `rabbitmq.EventBus.Close`, `watermill.EventBus.Close`, and
  `nats.JetStreamEventBus.Close` now share one "wait for shutdown,
  bounded by ctx" helper (`internal/busshutdown`) instead of each
  hand-rolling the same pattern independently.
- Dependency bump: `nats-io/nats-server/v2` v2.14.5 → v2.15.0 (Go toolchain to 1.26.0); nested modules re-tidied accordingly.
- Dependency bump: the `go.opentelemetry.io/otel` family (`otel`,
  `otel/sdk`, `otel/trace`, `otel/exporters/otlp/otlptrace/otlptracegrpc`,
  `otel/exporters/otlp/otlptrace/otlptracehttp`) v1.46.0 → v1.47.0, kept
  in lockstep across the family; `services/prreview`'s nested module
  re-tidied accordingly.
- Dependency bump: `ThreeDotsLabs/watermill` v1.5.2 → v1.5.3.

### Fixed

- `contract.Load`'s doc comment claimed a missing `root` directory reports
  `present=false, err!=nil`; the actual (and tested) behavior treats it the
  same as a missing contract file, `present=false, err=nil` — the comment
  now matches the code, per a hosted PR-review finding on #165.
- `github.com/nats-io/nats.go` restored to v1.54.0: PR #163 intentionally
  bumped it from v1.53.1, but the subsequent `nats-server` v2.15.0 bump
  (#161) silently re-resolved it back down to v1.53.1 in the same commit,
  with no mention in that PR's own changelog entry. Also retidied
  `examples/external-consumer` and `services/prreview` against the
  `google.golang.org/grpc` v1.84.0 bump (#162), which `make
  check-nested-modules` had been failing on since that PR merged.
- `review.CheckProtectedPaths`: protected-path glob patterns can now use
  `**` to match across directory boundaries (e.g. `docs/**/*.md`) —
  previously a single-segment pattern silently failed to match a file
  nested one directory deeper, since `path.Match`'s `*` never crosses a
  `/`.
- `patchapply.resolvedPath`'s symlink-escape check now also inspects the
  leaf target path itself, not just its parent directories — a symlink
  planted exactly at a `FileChange`'s target path was previously never
  detected before being followed.
- `grpc.HealthServer`: each health/readiness check now runs under the
  same 5-second per-check timeout `httpx`'s check runner already enforced
  — previously a slow, context-aware check had no timeout here and could
  hang a `Watch` stream indefinitely.
- `scripts/check-consumer-boundary.sh`: the forbidden-import check now
  also catches a core -> `httpx` dependency, closing a gap where the
  adapter-boundary script omitted modulex's own `httpx` package from its
  list of integration adapters.
- `verify.Run`: a missing `make` binary is now reported as
  `StatusUnavailable` instead of a false `StatusFail` — none of the
  built-in make-based checks declare `RequiredTool: "make"`, so this case
  previously fell through to a real (but misleading) command-not-found
  failure.
- `Manager.ExportDAG`: synthetic Mermaid node IDs no longer collide with
  a module's own literal name when that name happens to look like a
  synthetic ID (e.g. a module named `n0`).
- Hosted PR-review engine: `ScanSecrets` and `CheckProtectedPaths` now
  run concurrently instead of sequentially, since they are independent
  checks over the same diff range.
- `services/prreview`'s Docker build (`golang:1.25` base images) no
  longer breaks against `go.mod`'s `go >= 1.26.0` + `GOTOOLCHAIN=local`
  requirement; both build and worker stages bumped to `golang:1.26`.
- `tenants.parseAIConfigPayload`: a JSON secret payload using the wrong
  field names (missing `api_key`/`base_url`) no longer falls through to
  being treated as a literal bare API key — previously the whole JSON
  blob would have been sent to the provider as "the key".
- Hosted PR-review reliability: lease fencing tokens, re-anchoring on
  GitHub's authoritative PR head, immediate comment-ID persistence,
  dedup rollback on enqueue failure, a Cloud Tasks dispatch deadline
  exceeding the worker timeout, blobless fetches so three-dot diffs
  keep their merge base, and a prefix-conditioned IAM grant so
  per-installation AI keys activate without manual bindings.
- Editor plugins: IntelliJ gains dead-server respawn, a Settings page,
  and quote-aware server-command parsing; VSCode no longer spawns
  duplicate servers on concurrent commands.
- `make check-nested-modules` (and CI) now covers `services/prreview`,
  and CI gains editor-plugin test jobs — previously nothing built or
  tested those trees.
- prreview worker image: writable Go cache (HOME/GOCACHE/GOMODCACHE/
  GOPATH under /tmp) and 4Gi memory, so tenant checks that run go/make
  succeed under the nonroot uid; found by the first production review.
- `verify.PlanFor` now maps files under `services/*` to module-local
  `go -C` checks, extending the nested-module convention beyond
  `tools/*` and `examples/external-consumer`; previously a new
  `services/` module planned root-module `./services/...` commands that
  matched no packages and always failed.

### Security

- Dependency bump: `golang.org/x/net` v0.58.0 → v0.60.0, fixing
  [GO-2026-6617](https://pkg.go.dev/vuln/GO-2026-6617) (HTTP/2 server
  crash via an HPACK encoder race). `services/prreview`'s nested module
  re-tidied accordingly.
- Hosted PR-review worker: the engine now runs only the pure checks
  (secret scan, protected paths) and never a tenant-declared command —
  previously any PR author on an installed repo could execute arbitrary
  code beside the App's credentials. Also: fail-closed contract parsing,
  fence-escaped check output in PR comments, HTTP server timeouts on
  both services, and the App key dropped from the worker env after
  parsing.

## [0.10.2] - 2026-09-08

### Added

- Package doc comments for `app`, `approval`, `chi`, `otel`, `httpx`,
  `rabbitmq`, and `watermill`, which previously rendered with no synopsis
  on pkg.go.dev.
- Kimi Code CLI setup for the agent pointcuts (global
  `~/.kimi-code/config.toml` hooks); `pre.sh`/`while.sh` now read the
  session cwd from the hook payload and stay silent outside this
  repository, so globally-registered hooks are safe.

### Changed

- README: the embedded architecture-decision section is condensed into a
  short Design Rationale, and the agent-integration section is tightened
  into a pointcut table with per-agent setup (Claude Code, opencode,
  Antigravity, Kimi). The Agent Pointcuts Guide got the same trim.

## [0.10.1] - 2026-09-08

### Changed

- Dependency updates: the OpenTelemetry family to v1.46.0,
  `google.golang.org/grpc` to v1.83.2, `github.com/go-chi/chi/v5` to
  v5.3.2, `github.com/stretchr/testify` to v1.12.1,
  `github.com/nats-io/nats-server/v2` to v2.14.5, and
  `github.com/rabbitmq/amqp091-go` to v1.14.0. `actions/upload-artifact`
  bumped to v7.0.1 in the PR-review workflow. No public API changes
  (`make check-api-compat` clean against v0.10.0).

### Fixed

- `examples/external-consumer/go.sum` tidied after the v1.46 otel /
  dependency bumps left it with a stale entry, restoring a green
  `make check-nested-modules`.

## [0.10.0] - 2026-09-08

### Added

- Agent pointcuts: a tool-agnostic hook layer (`scripts/agenthooks/`) that
  wires the repository contract into Claude Code (`.claude/settings.json` +
  `.mcp.json`), opencode (`.opencode/plugin/` + `opencode.json`), and
  Antigravity (`.antigravity/hooks/hooks.json`). Four interception points —
  `pre` (session-start `modulex doctor` + generated-doc drift report),
  `guard` (blocks protected-path edits, hand-edits of the generated
  AGENTS.md/CLAUDE.md, and destructive/approval-required commands without a
  `modulex agent approve` grant), `while` (the contract's focused checks on
  each touched file), and `post` (gates session conclusion on drift, gofmt,
  and `modulex agent verify`). Every check shells into the `modulex` CLI, so
  `modulex.agent.yaml` has one enforcement path regardless of which agent is
  driving. See `docs/planning/agent-pointcuts-guide.md`.

- Three new CLI commands, each a thin face over existing library code:
  `modulex agent verify` plans the checks a `base...head` diff recommends
  (via `verify.PlanFor`) and runs them with `run_verification`'s exact
  safety posture — mutating/destructive/approval-required commands are
  never executed, reported `approval_required` instead; `modulex agent
  generate -check` reports drift between the checked-in
  AGENTS.md/CLAUDE.md and what the contract would generate, exiting 1 on
  drift; `modulex doctor` prints one diagnosis of a repository (discovery,
  tool availability, contract state).
- The `modulex` binary is now the unified CLI: `modulex new module` wraps
  tools/scaffold's generator and `modulex check boundary` drives the
  tools/modboundary analyzer, alongside the existing `modulex agent`
  commands. The single-purpose binaries remain; tools/provenanceci stays
  standalone deliberately (pure CI plumbing).
- `agentreview`: shared review-and-handoff orchestration behind both the
  `modulex agent` CLI and the MCP server, so `modulex agent review`/`handoff`
  and `review_diff`/`create_handoff` produce identical results by construction
  (ADR-0035, MOD-76) instead of via two parallel implementations.
- `tools/agentcli` gained two `modulex agent` subcommands: `review` runs the
  repository's review checks (boundary, compatibility, changelog, secret scan,
  protected paths) over a `base...head` diff and prints the results as JSON;
  `handoff` runs the same review and prints a redacted, validated
  `provenance.Envelope`. Both exit 1 when any check reports `StatusFail` (the
  JSON is still written first), so a CI step shelling out to them can key on
  the exit code alone.
- `docs/adr/adr-0035-pr-review-service-and-editor-integration.md`: why the
  private-reusable-workflow approach failed and the public reusable workflow +
  CLI design that replaces it.

### Changed

- Scrubbed ADR and Jira ticket references from Go doc comments, the
  repository contract's header, and the generated agent docs — comments now
  carry the reasoning inline instead of pointing at internal planning
  artifacts. The static CodeGraph tooling addendum is no longer appended to
  the generated AGENTS.md/CLAUDE.md (`tools/agentcli`'s `toolingAddendum`
  removed); the generated files are now purely contract-derived.
- `.github/workflows/pr-review.yml` no longer calls pr_pipeline's reusable
  workflow: GitHub refuses a public caller resolving a private repository's
  reusable workflow, and pr_pipeline is staying private (ADR-0035's
  2026-08-21 addendum). The deterministic review engine now runs natively
  in this repository's CI — built from the checkout, no secrets — with AI
  commentary delivered via the CodingWithOneCloud PR Pipeline dispatch instead. The engine job
  gates the PR on every check except protected-paths, whose hits surface
  as reviewer warnings instead (a protected-path change requires human
  approval, and approving the PR is that approval; the check already
  exempts additive `[Unreleased]` CHANGELOG edits and non-retract go.mod
  edits, so warnings appear only on genuinely sensitive paths).

- `verify.Run` (and therefore `review`, `modulex agent review`/`handoff`, and
  the MCP `review_diff`/`run_verification` tools): a `make <target>` check
  whose target cannot exist — the repository has no Makefile, or make
  reports no rule for the target — is now reported as `unavailable` with a
  reason instead of `fail`. A repository that never declared a gate hasn't
  failed it; this lets the review engine run against non-modulex
  repositories (ADR-0035's reusable workflow serves arbitrary callers)
  without every make-based check going red. A target that exists but fails
  still fails.
- `review`: the generic secret pattern no longer flags short (< 16 chars)
  separator-joined word chains (`ticket_key="pr-42-fix"`) — those are
  human-readable identifiers, not credential material. Long values and
  unbroken character runs are flagged exactly as before, and the `nosecret`
  marker remains the escape hatch.

### Fixed

- `verify.PlanFor` recommended `go test ./tools/...`-style focused checks
  for files in nested Go modules (tools/*, examples/external-consumer),
  which match no packages in the root module and always failed. Nested
  module paths now get `go -C <module-dir> test ./...` checks, and
  `discovery.ClassifyCommand` recognizes the shell-safe `-C` form as the
  same read-only class as plain `go test`. Follow-up hardening from
  review: the safe-go classification rule is now fully anchored and
  stricter — the `-C` directory can no longer contain `..` segments or be
  absolute, and trailing shell syntax or side-effecting go flags
  (`-exec`, `-toolexec`) after the verb no longer ride the safe class;
  `go mod verify` and `./scripts/check-*.sh` (commands `verify.PlanFor`
  itself recommends) now classify safe instead of falling to the
  approval-required default that made them unrunnable; a nested module's
  non-Go files (`go.mod`/`go.sum`, scripts) route to that module's own
  `go -C` checks instead of root-only full gates that never exercised it;
  and a `.go` file directly under `tools/` falls back to the full gates
  instead of a root-module `./tools/...` pattern that matches no packages.
- `modulex agent verify` exits 1 when no check actually executed (empty
  plan, or every check unavailable/skipped/approval-required) instead of
  reporting success with nothing verified, and `modulex agent generate
  -check` reports read errors other than a missing file (e.g. permission
  denied) as errors instead of misreporting them as contract drift.
- Tests: `TestEndToEnd_FullStackLifecycle` and `httpx`'s `TestServe` were
  flaky under Go 1.27 — the 1.27 client's more aggressive keep-alive reuse
  can leave a spare, never-used connection in its pool, which the server
  sees in `StateNew` and `Server.Shutdown` only reaps after a hardcoded
  ~5s grace, longer than the tests' shutdown windows. The tests now empty
  the client's connection pool before initiating shutdown. Production note
  for `httpx.Serve` consumers: clients holding never-used spare
  connections can extend graceful shutdown by up to ~5s; setting
  `http.Server.ReadHeaderTimeout` bounds how long such connections live.
- `tools/mcpserver`: `review_diff` now fails closed on a
  present-but-unparseable `modulex.agent.yaml` — previously it silently
  reviewed with zero protected paths, disabling the one check meant to catch
  unauthorized edits, and diverging from the CLI, which errors on the same
  input.

## [0.9.0] - 2026-08-09

### Fixed

- grpc: `Start`/`Stop` are now idempotent and safe to call out of order;
  calling `Stop` before `Start` closes the listener instead of leaking it.
- modulex: `RegisterService` now rejects nil and typed-nil service values
  (`ErrServiceNil`); fixed a `TaskHandle.finish` race.
- nats/rabbitmq/watermill: panicking `EventHandler`s are now recovered (via
  new internal `handlerpanic` package) instead of crashing the process.
- watermill: `Subscribe`/`SubscribeWithOptions` now derive the subscription
  context from the caller's `ctx` instead of always detaching it, so
  cancellation propagates as documented.
- patchapply: `rollbackEntries`/`Verify` resolve journal paths defensively
  instead of trusting a plain `filepath.Join`.
- review: git refs are validated before being shelled out to, preventing
  them from being parsed as command-line options.
- `examples/external-consumer/go.sum` retidied: it still pinned
  `go.opentelemetry.io/otel/exporters/otlp/otlptrace{,grpc,http}` at
  v1.44.0, stale since the root module's otel exporters were bumped to
  v1.45.0 (#98–#100) without re-tidying this nested example module.
  `go mod tidy`'s `-diff` check in `make release`'s
  `check-nested-modules` preflight now catches this class of drift before
  every tag.

## [0.8.0] - 2026-08-09

### Added

- `docs/blog/agent-provider-hooks.md`: an audit of which agent-facing
  surfaces ADR-0032 promised versus what's actually reachable today —
  `tools/mcpserver`'s six tools and `tools/agentcli generate` are wired
  end to end, while `approval`, `patchapply`, and `semindex` were, at the
  time of writing, fully implemented but had no CLI or MCP call site. The
  approval-package gap it identified is now closed (see the entries
  below).
- `tools/mcpserver`'s `run_verification` now consults an approval for every
  blocked (mutating/destructive/approval-required) check, adding
  `approval_status` (keyed by check name) to its output — whether a grant
  already exists, via the non-consuming `Broker.DryRunCheck`. This does not
  add an execution path: a blocked check is still never run, and nothing
  in `tools/mcpserver` can call `Broker.Grant`.
- `approval.FileStore` (`approval/store.go`): durable, file-backed grant
  storage (`Save`/`Load`, `DefaultStorePath`), bridging an approval across
  process boundaries — a grant made by one process must be visible to a
  separately-running MCP server, which has no way to share an in-memory
  `Broker` with it. `Broker` itself remains pure in-memory, unchanged.
- `tools/agentcli` gained a second `modulex agent` subcommand, `approve`
  (`agentcli.Approve`): grants an approval into `<root>/.modulex/approvals.json`
  (`approval.DefaultStorePath`) — the exact file `run_verification` reads —
  closing the loop the `approval_status` field above opened. Deliberately
  a human-run CLI command, not an MCP tool: an approval is only meaningful
  if granted outside the agent's own tool-calling loop. New
  `docs/planning/agent-cli-guide.md` documents both `generate` and
  `approve`; see also the Agent Approval Broker Guide's "Wired end to end"
  section.
- `modulex.agent.yaml` at the repository root: this repository's own
  ADR-0032 agent contract, promoted from
  `contract/testdata/modulex.agent.example.yaml` (which remains as a
  schema-test fixture, now kept in sync with the root file by a new
  `contract.TestRootContract_MatchesExample` drift guard). Previously
  `contract`'s `read_contract` and `tools/agentcli` (once it exists) had
  nothing to read for this repository itself. In the process of promoting
  it, corrected `verification.full`: it was missing `check-module-boundary`
  and `check-api-compat`, both of which are in `verify.FullGates` (the
  actual authoritative full-gate list); the example fixture had never been
  kept in sync with that list.
- `scripts/install-codegraph-hooks.sh`: installs `post-commit`,
  `post-checkout`, `post-merge`, and `post-rewrite` git hooks that run
  `codegraph sync`, per `AGENTS.md`'s "Keeping CodeGraph in sync" section —
  which referenced this script's path before the script existed.
  Idempotent (safe to re-run) and never overwrites a hook file that already
  has other content; it prints the line to add by hand in that case instead.
- `tools/agentcli`: a new nested Go module providing the `modulex` CLI
  binary (`tools/agentcli/cmd/modulex`), starting with `modulex agent
  generate`. It renders `AGENTS.md` and `CLAUDE.md` from
  `modulex.agent.yaml` via `agentdocs.Generate`, plus a static "CodeGraph"
  addendum (`tools/agentcli`'s `toolingAddendum`) covering tooling that has
  no `contract.Contract` field — CodeGraph usage and the per-agent hook
  setup (Kimi, Claude Code, Antigravity) previously hand-maintained
  directly in `AGENTS.md`. `AGENTS.md` is now generated (previously
  hand-written) and `CLAUDE.md` is new — both were regenerated once and
  checked in as part of this change. A new
  `agentcli.TestGeneratedFiles_MatchCheckedIn` test fails CI if either file
  drifts from `modulex.agent.yaml` again, operationalizing `agentdocs.Drift`
  (which existed since MOD-67 but nothing previously called against a real
  checked-in file). Added to `make check-nested-modules`.
- `provenance.VerificationProtectedPaths` and `review.CheckProtectedPaths`/
  `review.ChangedFiles`: `contract.Contract.ProtectedPaths` was, until now,
  schema and documentation only — `contract.RenderText` and
  `agentdocs.Generate` both render a contract's protected paths, but
  nothing checked a real diff against them. `review.Review` now runs
  `CheckProtectedPaths` automatically (alongside the existing secret scan)
  and `tools/mcpserver`'s `review_diff` wires it through from
  `read_contract` automatically. **Breaking change** (advisory-only per
  `COMPATIBILITY.md`'s v0 policy): `review.Review` gained a
  `protectedPaths []string` parameter. See
  `docs/planning/agent-diff-review-guide.md`'s new "Protected paths"
  section. `CheckProtectedPaths` now applies the file-scoped exceptions
  `docs/planning/agent-safety-policy.md` documents for `CHANGELOG.md`
  (adding to `## [Unreleased]

### Changed

- Resolved Wave 6 SonarCloud findings across `.github/scripts/ai_context.py`,
  `editors/vscode/src/*`, `services/prreview/Dockerfile`, and Go test/fixture
  files (`approval`, `semindex`, `nats`, `modulex_test.go`, `tools/modboundary`),
  and updated `TECH_DEBT.md`.` is allowed) and `go.mod` (only `retract`
  directives are protected) instead of flagging every change to either
  file — the naive whole-file match would have flagged this very changelog
  entry. `contract.Contract.Validate` now also rejects a malformed
  `protected_paths` glob pattern instead of letting it silently go
  unenforced, and `CheckProtectedPaths` itself fails naming any malformed
  pattern (while still enforcing the valid ones) instead of silently
  treating it as "never matches" — so every consumer of the `review`
  package gets the fail-closed behavior, not just `tools/mcpserver`. When
  the diff itself cannot be computed, the malformed patterns are named in
  the `StatusUnavailable` reason instead of being dropped.
  `tools/mcpserver`'s `review_diff` also now propagates a
  real `readContract` error (e.g. an unreadable `modulex.agent.yaml`) as a
  handler error instead of silently treating it as "no protected paths."
- New `workerpool` package (`workerpool.New`, `workerpool.Processor`):
  a small, technology-neutral bounded worker pool — fixed worker count,
  bounded waiting queue, panic recovery, and accept/complete/fail/reject
  counters via `Stats`. Implements ADR-0034's bounded-processor contract.
- `watermill.EventBus.SubscribeWithOptions` and
  `rabbitmq.EventBus.SubscribeWithOptions`: opt-in bounded concurrent
  message processing backed by `workerpool`. Default `Subscribe` behavior
  (one handler at a time, existing ack/ordering semantics) is unchanged;
  concurrency is opt-in only, per ADR-0034. RabbitMQ's prefetch is set to
  `Workers + QueueCapacity` to bound broker-side deliveries consistently
  with the pool's own capacity. Messages are acknowledged, nacked, or (for
  Watermill) nacked-for-redelivery only after the submitted handler
  completes or the pool rejects the message outright — a message is never
  left unresolved.
- Benchmarks for ADR-0034's item 1 ("Add benchmarks... before adding
  pooling or allocation optimizations"): `workerpool_bench_test.go`
  (JSON decode/encode baseline, `Processor.Submit`+`Wait` latency, and
  throughput at several worker counts), plus an adapter-level current-path
  vs `SubscribeWithOptions`-throughput comparison for Watermill and
  RabbitMQ (`watermill_bench_test.go`, `rabbitmq_bench_test.go`) and a
  current-path baseline for core NATS (`nats_bench_test.go`, which per
  ADR-0034 rule 4 does not get a `SubscribeWithOptions` — core NATS has no
  broker ack/retry semantics for a pool to sit in front of). On a local
  run, `Processor.Submit`+`Wait` overhead for a no-op task (~310ns,
  workers=1) is small relative to decoding a representative ~250-byte
  payload (~1.7µs) — pool overhead is not the bottleneck this workload's
  JSON handling is, matching ADR-0034's assumption. `ants/v2` is not added
  by this change; ADR-0034 gates that on these benchmarks justifying it,
  which is a separate follow-up decision.

- `app.WithPreStop`/`app.WithPostStop`: hooks that run immediately before
  and after `modulex.Manager.StopModules` inside `app.Run`, sharing its
  shutdown-timeout context. Addresses real feedback from `v0.7.0` downstream service adoption
  adoption review: `cmd/server`'s shutdown is a three-step
  `app.Shutdown` → `StopModules` → `tracer.Shutdown` sequence that
  `app.Run` previously had no way to express, since it only ever called
  `StopModules` with no hook points around it. `WithPostStop` hooks run
  even if `StopModules` or an earlier hook errored, so cleanup like
  shutting down a tracer provider is never skipped; all hook and
  `StopModules` errors are joined into `Run`'s returned error.

### Fixed

- `Manager.RegisterModule`/`RegisterService` no longer release `stateMu`
  before acquiring `mu` to perform the actual registration. The two-step
  lock hand-off reopened a TOCTOU race: a concurrent `InitModules` could
  transition the manager out of `StateConfiguring` and compute
  `orderedMods` in the gap between the state check and the registration
  taking effect, letting a module register successfully (a `nil` return)
  while being silently excluded from that init pass. Both methods now hold
  `stateMu` for their entire critical section.
- `review.retractLineRanges` (`review/protectedpaths.go`) no longer misses
  a go.mod `retract ( ... )` block whose closing `)` line — or opening
  `retract (` line — carries a trailing line comment (e.g.
  `retract ( // pre-1.0 releases had a critical bug`). Previously either
  comment collapsed the block to a single recorded line, so an edit inside
  it went unprotected by `CheckProtectedPaths`. Tab-separated single-line
  directives (`retract<TAB>v1.0.0`, valid modfile syntax) are now
  recognized too.
- `review.gitDiff` (`review/secrets.go`, used by `ScanSecrets`) now
  resolves `git` via `exec.LookPath` through the same `gitOutput` helper
  `protectedpaths.go`'s git invocations already use, instead of letting
  `exec.Command` search `PATH` implicitly (SonarQube go:S4036 / CWE-427,
  "uncontrolled search path element").
- `.sonarcloud.properties` added: SonarCloud runs as automatic analysis
  (no scanner step in CI), which reads this file rather than
  `sonar-project.properties`, so the `tools/provenanceci/go.mod` exclusion
  below now actually takes effect. The two files' exclusion lists are kept
  in sync.
- The remaining five `exec.Command`/`exec.CommandContext` call sites that
  passed a bare command name (`"git"` in
  `tools/mcpserver`'s `gitRevParse`, `tools/provenanceci`'s `isDirty`,
  `semindex.ResolveWorktreeRoot`, and `discovery`'s `discoverGitStatus`;
  `"sh"` in `verify`'s `runCommand`) now resolve the binary via
  `exec.LookPath` first, closing out SonarQube go:S4036 / CWE-427 across
  the repository. Each site keeps its existing error convention: hard
  errors propagate, best-effort signals (`isDirty`, `discoverGitStatus`)
  degrade to their documented defaults.
- `Manager.startSpan` now checks `loggerCtx.Enabled(ctx, slog.LevelDebug)`
  before building the "span started" debug log's fields, instead of always
  calling `DebugContext` and relying on `slog.Logger` to no-op internally.
  No observable behavior change (a disabled Debug level already suppressed
  the record); this only skips constructing its arguments when they'd be
  discarded.
- `rabbitmq.EventBus.Close` no longer risks blocking on a nil `stopped`
  channel until `ctx` is done. `stopped` is only ever nil for an `EventBus`
  constructed as a zero value (bypassing `NewEventBus`, which always sets
  it to an already-closed channel) with `closed: false` — no consumer ever
  registered, so there's nothing to wait for; `Close` now returns
  immediately in that case rather than falling into a `select` that can
  only be woken by `ctx.Done()`.
- `rabbitmq.EventBus.Subscribe`/`SubscribeWithOptions` waiting on the
  internal Qos+Consume lock no longer ignores the caller's `ctx`: if
  another subscription's Qos/Consume broker round trip stalls while
  holding the lock, a concurrent `Subscribe` call now returns `ctx.Err()`
  instead of blocking forever.
- `rabbitmq.EventBus.Subscribe` (the plain, non-pooled path) no longer
  calls `Qos` on the underlying channel at all, so it can no longer reset
  a prefetch value set by code sharing that channel outside the EventBus
  (see `NewEventBus`'s doc comment on channel sharing). Only
  `SubscribeWithOptions` configures Qos now, since only it needs a bounded
  prefetch.
- `app.WithPreStop`/`app.WithPostStop` doc comments now state explicitly
  that hooks also run on the early-exit cleanup path when `InitModules` or
  `StartModules` fails, not only after a full startup — this was already
  the implemented behavior but was undocumented, so a hook written
  assuming full startup could be surprised by running against
  uninitialized state.
- `rabbitmq.EventBus.Subscribe` no longer silently inherits a prefetch
  leaked by an earlier `SubscribeWithOptions` call on the same channel.
  `Channel.Qos` with `global=false` changes the channel's default prefetch
  for every consumer created afterward, not only the one immediately
  following the call, and there is no API to read a channel's current Qos
  value back in order to restore it once a pooled subscription no longer
  needs it. A plain `Subscribe` call made after `SubscribeWithOptions` on
  the same `EventBus` now fails immediately, before touching the channel,
  instead of creating a consumer silently bound by the pool's prefetch.

### Docs

- `docs/planning/agent-repository-contract-guide.md` and
  `docs/planning/agent-diff-review-guide.md` updated for
  `CheckProtectedPaths`' fail-closed malformed-glob behavior: both
  previously described the old "never matches" fallback and the deleted
  `tools/mcpserver` caller-side re-validation; the diff-review guide's
  outcomes table now documents the merged fail message and the
  `StatusUnavailable` reason naming malformed patterns.
- `docs/reviews/28-07-code_review.md` moved to
  `docs/archive/reviews/2026-07-28-code-review.md` with an archived-status
  preface: it was a point-in-time review whose findings (rabbitmq `Close`
  idempotency, Subscribe TOCTOU, and the rest) have all since been
  addressed, and its code excerpts no longer reflect `main`.
- `scripts/check-api-compat.sh` and `COMPATIBILITY.md` now track `app` and
  `workerpool` as part of the API-compatibility surface, alongside the
  existing adapter sub-packages. Both packages gained new exported API in
  this release (`app.WithPreStop`/`WithPostStop`, all of `workerpool`) but
  were missing from the compat script's hardcoded package list, so changes
  to them went unreported.
- ADR-0034's status is updated from "Proposed" to "Accepted", reflecting
  that implementation plan items 1-3 and 6 (benchmarks, the `workerpool`
  processor, and Watermill/RabbitMQ `SubscribeWithOptions` integration)
  have merged; items 4 (JetStream concurrent mode) and 5 (optional
  `ants/v2` adapter) remain open follow-up work.
- Trimmed several oversized doc comments in `review/protectedpaths.go`,
  `review/review.go`, `tools/mcpserver/review.go`, `contract/contract.go`,
  and the corresponding sections of `agent-diff-review-guide.md`/
  `agent-repository-contract-guide.md` — added during the protected-paths
  work (MOD-65), several restated the same rationale two or three times
  over. No behavior change.

## [0.7.0] - 2026-08-03

### Docs

- Added an "Adoption validation"
  section (Jira MOD-59, per ADR-0031's adoption-validation roadmap item)
  documenting real downstream Go service `web/backend` usage — build/vet/`-race`
  test/lint results (all passing) and a capability-by-capability adoption
  status table, distinguishing genuine low-risk next steps (`app.Run`,
  `WithTypedConfig[T]` are unused but would be drop-in replacements for
  existing hand-written equivalents) from intentional scope gaps (broader
  broker adapters cover messaging; Modulex deliberately does not aim to replace
  them).

### Fixed

- `watermill.EventBus.Subscribe` no longer derives its background consume
  loop's context from the caller-supplied `ctx`: a subscription is meant to
  stay active until `Close` is called, but deriving `subCtx` from `ctx`
  meant a caller passing a request-scoped or otherwise transient context
  (rather than a long-lived one) into `Subscribe` would have its
  subscription silently die whenever that context was cancelled, not only
  on `Close`. `subCtx` is now derived from `context.Background()` instead.
  `Close` also gained a `sync.Once` guard so a second call is a safe no-op
  rather than double-closing `w.pubSub`.

### Added

- New `review` package: `review.Review` runs an "agent diff review" —
  boundary (`check-consumer-boundary`, `check-module-boundary`), API
  compatibility (`check-api-compat`), and changelog (`check-changelog`)
  checks via `verify.Run`, plus a new diff-native secret scan
  (`review.ScanSecrets`) over the lines added between two refs, each
  labeled with the `provenance.VerificationCategory` that describes it
  (`VerificationBoundary`, `VerificationCompatibility`,
  `VerificationChangelog`, `VerificationSecretScan`). Implements ADR-0032
  P1, "Add diff review for boundaries, secrets, API compatibility, and
  changelog obligations" (Jira MOD-65). See
  `docs/planning/agent-diff-review-guide.md`.
  - `ScanSecrets` uses `provenance.RedactHighConfidenceSecrets` (the
    precise AWS/PEM/GitHub-token/JWT patterns) plus its own
    quote-required generic pattern, rather than `provenance`'s looser
    generic key/token/password/secret catch-all — smoke-tested against 30
    commits of this repository's own history, the looser pattern produced
    29 false positives from ordinary Go code (`token = hex.EncodeToString(buf)`,
    typed `XxxKey` identifiers, narrative comments); the stricter pattern
    drops that to 13, all legitimate (test fixtures intentionally
    exercising secret-detection code, or doc comments describing the
    patterns).
  - A `// nosecret` marker (any line containing the case-insensitive
    substring "nosecret") suppresses a finding, for a line that is
    secret-shaped on purpose.
- `provenance.RedactSecrets`: the exported form of the secret-shaped-value
  detection `provenance.Envelope.Redact` already used internally.
- `provenance.RedactHighConfidenceSecrets` and `provenance.RedactionMarker`:
  a narrower variant of `RedactSecrets` excluding the loose generic
  key/token/password/secret catch-all, for a caller (like `review.ScanSecrets`)
  scanning source code rather than free-text command output.
- New `tools/provenanceci` module (`provenanceci.BuildEnvelope`) and a
  `provenance` job in `.github/workflows/ci.yml`: every CI run now
  publishes a `provenance.Envelope` JSON artifact (`provenance-<sha>`,
  90-day retention) recording repository state and the pass/fail/skipped
  outcome of every CI job, mapped from GitHub Actions'
  `needs.<job>.result`. Runs with `if: always()` so a record is published
  even when other jobs fail or are cancelled. Implements ADR-0032 P2,
  "Publish provenance artifacts from CI" (Jira MOD-72). See
  `docs/planning/agent-provenance-ci-guide.md`.
- New `tools/mcpserver` module: a read-only MCP server (using the official
  `github.com/modelcontextprotocol/go-sdk`) exposing six tools —
  `discover_repository`, `read_contract`, `recommend_verification`,
  `run_verification`, `review_diff`, `create_handoff` — each a thin
  adapter over `discovery.Discover`, `contract.Contract`, `verify.PlanFor`/
  `Run`, `review.Review`, and `provenance.Envelope`, with no new domain
  logic. Implements ADR-0032's "MCP boundary" (Jira MOD-68). See
  `docs/planning/agent-mcp-server-guide.md`, including its safety notes on
  `run_verification` and `root`'s semantics.
  - `run_verification` classifies each check's `Command` with
    `discovery.ClassifyCommand` before running it: a command classifying as
    mutating, destructive, or approval-required is reported as
    `StatusApprovalRequired` instead of executed (mutating is blocked
    alongside the other two, not just destructive/approval-required, since
    this package's premise is that nothing in it can mutate the target
    repository). Not a new approval/auth mechanism (no grant, no token,
    nothing stateful) — it closes the gap a caller-supplied `Command` would
    otherwise leave in that guarantee, using only the already-built
    `discovery` package.
  - `root` is now a real working directory for `run_verification` and
    `review_diff`, not just a tool-detection hint: new `verify.CheckSpec.Dir`
    (empty = unchanged, process-cwd-relative behavior for every existing
    caller) and a new `dir` parameter on `review.Review`/`review.ScanSecrets`
    let `tools/mcpserver` thread the resolved `root` all the way to each
    check's `exec.Cmd.Dir` and the secret scan's `git -C <dir> diff`, so a
    caller pointing `root` at a different checkout than the server
    process's own cwd gets results computed against `root`, as documented,
    rather than silently against the server's cwd.

## [0.6.0] - 2026-07-30

### Fixed

- `patchapply.Rollback` no longer silently overwrites an existing file with
  empty content when given a `Journal` that was serialized (e.g. to JSON)
  and reloaded: `JournalEntry.OriginalContent` is deliberately excluded from
  JSON so a persisted Journal summary can never leak raw file content, but
  that made a round-tripped Journal's original bytes silently collapse to
  `nil` — indistinguishable from "this path didn't exist before." `Rollback`
  now detects this (a genuine capture always has non-nil content, even
  `[]byte{}`, for an existing file) and returns the new
  `patchapply.ErrJournalNotRestorable` instead of destroying data. `Journal`
  and `JournalEntry`'s doc comments now say explicitly that a Journal is an
  in-memory handle, not a durable/portable artifact.
- `Manager.RegisterHealthCheck`/`RegisterReadinessCheck` now reject a nil
  check function with the new `ErrHealthCheckNil`/`ErrReadinessCheckNil`
  sentinels, instead of silently storing it. A registered nil check would
  panic if any caller invoked it without `httpx`'s existing defensive nil
  guard.
- `Manager.ExportDAG` now escapes a module name containing Mermaid-
  significant characters (a literal `"`, `<`, `>`, `-->`, or `]`) instead of
  interpolating it verbatim: such a name is rendered via a synthetic node ID
  with its text safely quoted, rather than as a raw, unescaped node
  identifier and label, which could otherwise produce a malformed diagram or
  (in a permissive Mermaid rendering configuration) inject Mermaid/HTML
  syntax. Output for every already-well-formed module name (letters,
  digits, `_`, `-`) is byte-identical to before this change.
- `tools/modboundary`'s `-dbschema` glob and `scripts/check-module-
  boundary.sh`'s own existence check for migration files both previously
  matched only one directory level (Go's `filepath.Glob` and a bash glob
  without `shopt -s globstar` both treat `**` exactly like `*`), silently
  skipping a nested migrations directory. The Go analyzer now supports
  genuine recursive `**` matching (a pattern without `**` still matches
  exactly as before, for full backward compatibility); the shell script
  enables `shopt -s globstar` and its own `-dbschema` invocation uses
  `**/migrations/*.sql`.

### Added

- MOD-56: implement the fifth and final ADR-0031 roadmap item, a scaffolding
  workflow and an official reusable test harness. `tools/scaffold` is a new
  standalone Go module (own `go.mod`, following the `tools/modboundary`
  pattern) that generates the recommended
  domain/ports/service/adapters/module.go layout from a feature name using
  `text/template` and `go:embed` (stdlib only, no third-party templating
  dependency); generated modules use constructor injection as the default
  wiring (`service.New(repo)`, matching `examples/hexagonal/incident`) and
  additionally register their `Service` under a typed `modulex.Key` so typed
  service location remains an opt-in alternative, documented as such in both
  the generated `ports/service.go` and the generated `README.md`. The new
  `modtest` package (root-level, alongside `provenance`/`discovery`)
  provides composable, `testing.T`-based helpers —
  `AssertLifecycleOrder`, `AssertRollbackOnInitFailure`/
  `AssertRollbackOnStartFailure`, `AssertRespectsCancellation`/
  `AssertRespectsDeadline`, `AssertHealthCheck`/`AssertReadinessCheck`, and
  `AssertResourceOwnership` — that drive a module under test through a real
  `*modulex.Manager` to verify it against the lifecycle contract; five of
  the six are fully generic, while `AssertResourceOwnership` requires the
  module author to expose a `Closed() bool` on the resource it acquires
  (documented precisely, since Modulex has no generic way to introspect a
  module's owned resources). `modtest`'s own test suite proves each helper
  both passes a well-behaved module and detects a deliberately broken one
  (a module that ignores context cancellation/deadlines, and one whose
  `Stop` leaks its resource), using a `TB` interface and a fake recorder so
  an intentionally-failing helper call does not fail the outer test suite.
  `examples/scaffolded-sample/` is a real, committed module generated by
  the tool (regenerable via the command in its `README.md`) whose generated
  `module_test.go` exercises `modtest` end to end as part of this
  repository's own `make test`/`make test-arch`. See
  [`docs/planning/scaffolding-and-test-harness-guide.md`](docs/planning/scaffolding-and-test-harness-guide.md)
  for CLI usage, the full `modtest` helper reference, and a worked example.
- MOD-57: document the durable-consumer technology choice and semantic
  contract in [ADR-0033](docs/adr/adr-0033-durable-consumer-jetstream.md)
  (NATS JetStream over Kafka/Redpanda — zero new dependency, already-used
  infrastructure, direct semantic fit for ack/retry/replay/consumer-identity/
  dead-letter), and add
  [`docs/planning/durable-consumer-operations-guide.md`](docs/planning/durable-consumer-operations-guide.md)
  covering production configuration (ack-wait/max-deliver/batch-size/
  fetch-wait tuning tradeoffs) and operational failure modes (broker
  unreachable, ack-wait exceeded under load, max-deliver exhaustion and why
  dead-lettering is a handler decision rather than automatic, handler
  panics, shutdown mid-processing, and monitoring recommendations). No code
  changes: MOD-54 already delivered the `nats.JetStreamEventBus`
  `DurableConsumer` implementation and its integration test suite (success,
  nack/redelivery, panic recovery, dead-letter, consumer-identity
  resumption, replay policy, cancellation, and shutdown), which this ticket
  formalizes and documents rather than re-implementing.
- MOD-55: add an optional `grpc` package implementing the third ADR-0031
  roadmap item, gRPC-only (Connect is out of scope — see the package doc
  comment and `docs/planning/grpc-adapter-guide.md` for the scoping
  rationale). `grpc.Server` adapts a `*grpc.Server` into
  `modulex.Starter`/`modulex.Stopper` for Manager-owned lifecycle, with a
  bounded graceful shutdown (`GracefulStop`, falling back to a hard `Stop` if
  it doesn't complete before a configurable timeout). Trace context
  propagates over gRPC metadata via `TraceUnaryClientInterceptor`/
  `TraceUnaryServerInterceptor` and streaming counterparts, using the same
  `otel.GetTextMapPropagator()` mechanism the `nats`/`rabbitmq` adapters use
  for message headers. `UnaryServerErrorInterceptor` and `TranslateError`
  provide consistent, two-way domain-error-to-`codes.Code` mapping.
  `HealthServer` implements `grpc_health_v1.HealthServer` by evaluating a
  `modulex.Manager`'s actual registered health/readiness checks on every
  call, rather than reporting a hardcoded status. `google.golang.org/grpc`
  and `google.golang.org/protobuf` move from indirect to direct dependencies
  of this module (both were already pulled in transitively by the OTLP gRPC
  trace exporter); the core `modulex`/`wire` packages remain free of any
  gRPC/protobuf import, verified by `make check-consumer-boundary`. The
  `examples/deployment/notification` example gains a gRPC-based sibling to
  its existing HTTP remote example, binding the same `ports.Sender`/
  `ports.ServiceKey` to a local implementation in one process and a remote
  gRPC client in another. See
  [`docs/planning/grpc-adapter-guide.md`](docs/planning/grpc-adapter-guide.md)
  for the full design, the error-mapping table, and a walkthrough of the
  example.

- MOD-54: split `EventBus`'s bundled publish/subscribe surface into explicit,
  additive messaging capability interfaces: `Publisher` (`Publish`),
  `Subscriber` (`Subscribe`), and `DurableConsumer` (`SubscribeDurable`).
  `EventBus` itself, and every existing adapter's exported API
  (`nats.EventBus`, `nats.JetStreamEventBus`, `rabbitmq.EventBus`,
  `watermill.EventBus`), are unchanged — any type implementing `EventBus`
  already satisfies `Publisher` and `Subscriber` for free, since Go
  interfaces are structural. `DurableConsumer` is new: it documents
  acknowledgement, retry, replay, ordering, consumer identity, and
  dead-letter semantics explicitly, using a `DurableHandler` that returns an
  `AckDecision` (`Ack`/`Nack`/`DeadLetter`) instead of `EventHandler`'s bare
  `error`, so a caller can tell from the type system (and check via type
  assertion) whether an adapter actually provides durable delivery.
  `nats.JetStreamEventBus` now implements `DurableConsumer` using a real
  JetStream pull-based durable consumer (explicit ack/nack/term, configurable
  max-deliver/ack-wait/replay policy, and dead-letter republish); its
  existing `Publish`/`Subscribe`/`Close`/`NewJetStreamEventBus` signatures
  are unchanged. A panicking `DurableHandler` invocation is recovered and
  treated as `Nack` (logged, then redelivered) rather than crashing the
  process hosting the durable consume loop. See
  [`docs/planning/eventbus-capabilities-guide.md`](docs/planning/eventbus-capabilities-guide.md)
  for the full design and a migration note (existing `EventBus` usage needs
  no changes).

### Fixed

- `Manager.StopModules` (MOD-58) now rejects a concurrent call that lands
  while `InitModules` or `StartModules` is still running on another
  goroutine (`StateInitializing`/`StateStarting`), returning
  `ErrInvalidLifecycleState`. Previously it would race its own shutdown
  (task cancellation, event bus close) against the in-flight phase; once
  that phase completed it would silently overwrite `StateStopped` with
  `StateInitialized`/`StateRunning`, breaking the documented
  `StopModules` idempotency guarantee. Cancel the context passed to the
  in-flight `InitModules`/`StartModules` call instead, then call
  `StopModules` once it returns.
- `app.Run` now stops already-initialized modules if `InitModules` or
  `StartModules` fails partway through, rejects `nil` modules with an error
  naming the offending index, and includes the module's name when
  `RegisterModule` fails.
- `httpx.HealthHandler` and `httpx.ReadinessHandler` respond 503 with a
  descriptive error instead of panicking when given a `nil` provider;
  `httpx.Serve` similarly rejects a `nil` spawner. `runChecks` recovers from a
  panicking check (reporting it as failed) and always bounds each check with
  `defaultCheckTimeout`, deriving from the caller's context so an existing
  shorter deadline is still respected.
- `otel.Tracer`'s `SpanContext` methods (`IsValid`, `TraceID`, `SpanID`) and
  `ContextWithSpanContext` are now nil-safe.
- `otel.HTTPMiddleware`'s response-status wrapper no longer double-writes the
  status header and now forwards `http.Flusher`/`http.Hijacker` to the
  underlying `ResponseWriter`, so SSE and WebSocket handlers work correctly
  behind the middleware.
- `watermill.EventBus.Close` now waits for in-flight subscriber goroutines to
  exit (bounded by the caller's context) before returning, instead of
  returning immediately after requesting cancellation.

### Added

- New `discovery` package (MOD-64): a standalone, dependency-free (besides
  `provenance`) leaf package implementing step 1 of ADR-0032's "Standard
  agent workflow" — `discovery.Discover(root)` scans a repository for Go
  modules (correctly stopping at nested module boundaries, mirroring `go
  list ./...`), composition roots (`examples/` children plus any directory
  with a `func main()`), well-known agent-instruction files, `Makefile`
  targets, CI workflow files, semantic-index presence (`.codegraph`,
  `.git`, `.tokensave`), available tools on `PATH`, and git dirty-worktree
  state — all without depending on global/user-scoped state and without
  ever executing a discovered binary. `discovery.ClassifyCommand` reuses
  `provenance.CommandClass` to classify a command string against an
  extensible, first-match-wins rule table built from
  `docs/planning/agent-safety-policy.md`, with an explicit
  approval-required fail-safe default for unrecognized commands and a
  documented tie-break for commands (like `make publish-godev`) that are
  both networked and externally visible. See
  `docs/planning/agent-discovery-guide.md`.
- `Manager.ModuleContract` (MOD-60): returns a machine-readable
  `ModuleContract` (`ModuleContractEntry` per module) describing registered
  modules and their dependency edges, independent of the existing Mermaid
  `ExportDAG`. Modules and each module's `DependsOn` list are sorted
  alphabetically so the JSON output is byte-identical across calls, making it
  safe to diff between releases or deployments.
- `Manager.Diagnostics` (MOD-60): returns a `Diagnostics` snapshot covering
  lifecycle state, the module contract, registered service names (never
  values), supervised task status (`TaskDiagnostic`), health/readiness check
  names, and lifecycle timings (`LifecycleTimings`, `ModuleTiming`). The
  result is safe to log or attach to a support ticket since it never exposes
  service values, check function bodies, or task closures. `TaskHandle` gained
  non-blocking `Done` and `Err` accessors to support this. See
  `docs/planning/diagnostics-guide.md`.
- New `provenance` package (MOD-66): a standalone, dependency-free schema
  (`Envelope`, versioned via `SchemaVersion`) for recording agent
  provenance/handoff data — repository state, agent identity, changed files,
  command results, verification results, approvals, and rollback status.
  `Status` distinguishes pass/fail/skipped/unavailable/approval-required
  rather than a bare bool; `Envelope.Redact` scrubs common secret-shaped
  patterns from free-text fields and `Envelope.Validate` rejects both
  missing required fields and any unredacted secret-shaped value left
  behind. See `docs/planning/provenance-handoff-schema.md` and
  `provenance/testdata/sample-handoff.json` for a full example.
- `otel.WithInsecure` provider option and `OTEL_EXPORTER_OTLP_INSECURE`
  environment variable to explicitly force TLS on/off for the OTLP exporter.
  Endpoints are now scheme-sanitized, and loopback hosts default to insecure
  when unspecified.
- `docs/planning/agent-safety-policy.md` (MOD-61): documents safe defaults,
  command classification, protected paths, secret-handling rules, and the
  human-approval boundary for AI coding agents (Claude, Kimi, OpenAI/Codex,
  generic MCP clients, no-hook environments) working in this repository.
  Linked from `AGENTS.md`.
- New `verify` package (MOD-63): a standalone leaf package (depending only on
  `provenance` and `discovery`) implementing step 5 of ADR-0032's "Standard
  agent workflow" — `verify.PlanFor(changedFiles)` maps changed paths to
  focused checks (per-package `go test`/`go vet`, example builds, changed
  scripts, `go.mod`/`go.sum` compatibility checks, etc.) via a first-match
  rule table, falling back to the full gate set rather than recommending
  nothing for an unmapped path; `verify.FullGates` is the fixed,
  unconditional list of this repository's required gates (`make build`,
  `test`, `test-arch`, `lint`, `check-consumer-boundary`,
  `check-module-boundary`, `check-api-compat`, `check-changelog`), always
  present in a `Plan` regardless of what changed. `verify.Run` executes a
  `[]CheckSpec` against a `discovery.Repository`'s `Tools` and an explicit
  `allowNetwork` flag, producing exactly one `provenance.VerificationResult`
  per input check — a missing required tool reports `StatusUnavailable`
  (without ever invoking the command) and a networked check without
  `allowNetwork` reports `StatusSkipped`, both with a `Reason`, so a missing
  tool or skipped check is never confused with success.
  `verify.RenderText` renders results as a human-readable summary grouped by
  category. Since `changedFiles` may come from an untrusted diff,
  `PlanFor` never builds a `CheckSpec.Command` from a path containing shell
  metacharacters or a `..` traversal segment — such a path falls back to the
  full gate set instead, preventing shell injection into the commands
  `Run` later executes via `sh -c`. See
  `docs/planning/agent-verification-guide.md`.
- New `contract` package (MOD-62): a standalone leaf package (depending only
  on `provenance` and `gopkg.in/yaml.v3`) defining `Contract`, a versioned,
  YAML-marshalable schema for a repository's declared agent contract
  (`modulex.agent.yaml`) per ADR-0032's "Canonical repository contract" —
  projects/Go modules/composition roots, instruction-file precedence,
  lifecycle/module boundaries, classified commands (reusing
  `provenance.CommandClass`), focused/full verification checks (shaped to
  convert to/from `verify.CheckSpec`), protected/generated paths, required
  tools, optional services, required credential *names* (never values), and
  a named handoff format. `Contract.Validate` returns every problem found via
  `errors.Join`: missing required fields, an unknown `CommandDecl.Class`
  value (explicitly checked, since YAML happily unmarshals any string into
  the enum), and any free-text field matching a secret-shaped pattern
  (mirroring `provenance`'s detection) — unlike `provenance.Envelope`, this
  package has no redaction step, since a checked-in contract file is meant
  to be hand-edited, so a live-looking credential fails validation outright
  rather than being silently rewritten. `RenderText` produces a
  human-readable summary. `contract/testdata/modulex.agent.example.yaml`
  is a complete, valid example describing this repository itself, loaded
  and validated by its own regression test so the schema and the example
  can never drift apart. See
  `docs/planning/agent-repository-contract-guide.md`.
- New `agentdocs` package (MOD-67): a standalone leaf package (depending
  only on `contract`) implementing ADR-0032's "Portability" section —
  `agentdocs.Generate(contract.Contract, target)` renders one contract into
  provider-specific agent instruction documents for four targets
  (`TargetAGENTS`, `TargetCLAUDE`, `TargetKimi`, `TargetCodex`), each
  identifying its source contract and schema version, and each carrying a
  command matrix (sorted by class then name), focused/full verification
  guidance, a standalone safety-policy summary (protected paths, required
  credential names, and the approval-boundary rules from
  `docs/planning/agent-safety-policy.md`), and handoff guidance when
  `Contract.HandoffFormat` is set. Every contract slice is copied and
  sorted before rendering so `Generate` is byte-identical across repeated
  calls for the same input and never mutates the caller's `Contract`.
  `agentdocs.Drift(contract.Contract, target, existingContent)` reports
  whether a checked-in file (e.g. `AGENTS.md`) is stale relative to the
  contract, without reading or writing any file itself. See
  `docs/planning/agent-instruction-generation-guide.md`.
- New `semindex` package (MOD-71): a standalone, dependency-free leaf
  package implementing P2 of ADR-0032's roadmap — "Add CodeGraph/TokenSave
  index-root validation and diagnostics." `semindex.Diagnose(worktreeRoot,
  indexDir, name, reader)` compares a semantic index's declared root
  (read via a caller-supplied `RootReader`, or the package's own
  `DefaultMarkerReader` for indexes adopting the new `.modulex-index-root`
  marker-file convention) against the active worktree root, resolving
  symlinks on both sides before comparing so platform differences (e.g.
  `/tmp` vs. `/private/tmp` on macOS) never produce a false-positive
  mismatch. Results are a four-state `Status`
  (`StatusOK`/`StatusMismatch`/`StatusMissing`/`StatusUnverifiable`) rather
  than a boolean, so "the root couldn't be determined" is never confused
  with "it matches." `semindex.ResolveWorktreeRoot` prefers `git
  rev-parse --show-toplevel` with a caller-supplied fallback.
  `semindex.EvaluateSeverity(diagnosis, policy)` turns a non-OK diagnosis
  into a warn/block decision from a simple `Policy` struct, without
  requiring a `contract.Contract`. This package cannot inspect real
  CodeGraph/TokenSave index formats directly (undocumented, tool-owned,
  and out of scope for Modulex's dependency graph) — it only validates
  indexes that adopt its marker-file convention or that a caller supplies
  a custom `RootReader` for. See
  `docs/planning/semantic-index-diagnostics-guide.md`.
- New `approval` package (MOD-69): a standalone, stdlib-only leaf package
  implementing P2 of ADR-0032's roadmap — "Add an approval broker for
  elevated agent tools." `approval.Broker` is a thread-safe, in-memory,
  live decision mechanism for whether an elevated action (push, release,
  deletion, infrastructure change, database migration, Jira/PR mutation)
  is currently authorized — distinct from `provenance.Approval`, which is
  only a static audit record with no scope or expiry. `NewBroker` starts
  with zero grants, so nothing is approved by default; `Broker.Grant`
  issues a scoped, unguessable (`crypto/rand`-generated), expiring,
  single-use `Grant` for an exact `Scope{Action, Resource}` pair, rejecting
  a non-positive TTL, empty action, or empty approver outright.
  `Broker.Check`/`Broker.CheckToken` fail closed on every path except an
  exact, unexpired, unused scope/token match — an unknown scope, an
  expired grant, an already-consumed grant, or a mismatched action or
  resource are all denied identically, and a matched single-use grant is
  consumed atomically under the broker's lock so two concurrent callers
  can never both consume the same grant. `Broker.DryRunCheck`/
  `DryRunCheckToken` preview a decision without consuming a grant.
  `Grant.Token` is treated as a bearer credential: it is excluded from
  JSON encoding and from `Grant.String()`/default `%v`/`%+v` formatting in
  favor of `TokenHash` (a SHA-256 digest), and `Grant.ToProvenanceApproval`
  converts a grant to a `provenance.Approval` for handoff-artifact
  continuity. `RequiresApproval(contract.Contract, commandName)` derives
  approval policy from a contract's existing `CommandDecl.Class` (true for
  `ClassApprovalRequired`/`ClassDestructive`) without any new field on
  `contract.Contract`, returning an error for an unrecognized command that
  callers must treat as fail-closed. This package has no persistence layer
  (a process restart invalidates all grants, by design) and is not yet
  wired into any CLI or MCP server. See
  `docs/planning/agent-approval-broker-guide.md`.
- New `patchapply` package (MOD-70): a standalone leaf package (depending
  only on `approval` and `provenance`, stdlib otherwise) implementing P2 of
  ADR-0032's roadmap — "Add atomic patch application and rollback
  journaling." `patchapply.Apply(targetDir, []FileChange, ApplyOptions)`
  applies a batch of content-based file mutations (write new content to a
  path, or delete a path — not unified-diff/patch-file parsing) as a single
  all-or-nothing transaction: every path is validated to stay within
  `targetDir` (rejecting an absolute path, a `..` traversal, or a path that
  resolves outside `targetDir` via a symlink planted anywhere in its
  existing directory chain), any batch containing a `Delete: true` entry is
  refused outright unless an approved `approval.Broker`/`Scope` is
  supplied, and every file's current on-disk content is checked against an
  optional `FileChange.ExpectedPriorContent` — all before a single byte is
  written — so a batch that would clobber an unrelated dirty-worktree edit
  fails closed instead of silently overwriting it. Writes use a
  temp-file-then-`os.Rename` pattern in the target file's own directory for
  per-file atomicity; if any individual write/delete in the batch fails
  partway through, `Apply` immediately rolls back everything already
  applied earlier in the same call using the returned `Journal`, so a
  caller only ever observes full success or a full revert, never a
  partially-applied batch. `patchapply.Rollback(targetDir, Journal)` undoes
  a previously successful `Apply` call standalone, and
  `patchapply.Verify(targetDir, Journal)` re-reads every touched file to
  confirm the directory exactly matches its pre-`Apply` state, naming any
  drifted file. `Journal.String()` never includes file content, and the
  few error paths that do preview content (an `ExpectedPriorContent`
  mismatch, a `Verify` drift report) redact secret-shaped values first,
  using a locally copied subset of `provenance`'s secret-pattern detection.
  See `docs/planning/agent-atomic-patch-guide.md`.

### Changed

- SonarCloud code-smell cleanup (MOD-52): renamed single-method capability
  interfaces to follow Go's `-er` naming convention (`Startable` ->
  `Starter`, `Stoppable` -> `Stopper`, `ServiceRegistrar` ->
  `ServiceRegisterer`, `HealthCheckRegistrar` -> `HealthCheckRegisterer`,
  `ReadinessRegistrar` -> `ReadinessRegisterer`); no method signatures
  changed. See the migration guide for details. Also addressed duplicate
  string literals, grouped same-type parameters, added missing doc comments,
  and tightened shell script conditionals; no behavior changes.

## [0.5.2] - 2026-07-29

### Fixed

- `Manager.InitModules` and `Manager.StartModules` now share a common
  phase-runner helper, eliminating duplicated lifecycle-loop logic flagged by
  SonarCloud.
- `rabbitmq.EventBus.Subscribe` is refactored into `checkClosed`,
  `startConsumer`, `registerConsumer`, and `consumeLoop` helpers.
- `nats.EventBus.Subscribe` no longer spawns a per-subscription goroutine to
  unsubscribe on context cancellation; `Close` already unsubscribes all
  subscriptions.
- `TestRun_SetupHookRunsBeforeInit` no longer races with `StartModules` by
  cancelling the context before the module has started.

### Tests

- Added `internal/eventbustest` shared helpers (`RunPublishSubscribeTests`,
  `RunHandlerErrorLoggingTests`, `SyncBuffer`) and refactored `nats` and
  `rabbitmq` adapter tests to use them, removing duplicated test code flagged
  by SonarCloud.

### Changed

- `app.Run` stores the user-provided base context as a function rather than a
  `context.Context` value to avoid the context-in-struct anti-pattern.
- Bumped `github.com/rabbitmq/amqp091-go` from v1.12.0 to v1.13.0.
- Bumped `ossf/scorecard-action` from v2.4.3 to v2.4.4.

### CI / Security

- Replaced broad `permissions: read-all` in `.github/workflows/ci.yml` and
  `.github/workflows/scorecard.yml` with explicit, minimal permissions.
- Pinned all GitHub Actions to full commit SHAs in CI, Release, and Scorecard
  workflows to address SonarCloud supply-chain findings.
- Enforced HTTPS on redirects in the Release workflow's proxy.golang.org /
  pkg.go.dev notification `curl` calls.

### Added

- `sonar-project.properties` for SonarCloud analysis.
- `docs/reviews/28-07-code_review.md`: moved the code-review artifact out of
  the repository root.

## [0.5.1] - 2026-07-28

### Fixed

- `rabbitmq.EventBus.Close` is now idempotent; calling it more than once no
  longer attempts redundant `ch.Cancel` calls.
- `rabbitmq.EventBus.Subscribe` removes the TOCTOU window between the initial
  closed check and consumer registration.
- `nats.EventBus.Subscribe` no longer spawns a redundant goroutine per
  subscription; `Close` unsubscribes all subscriptions and cancels their
  contexts.
- `otel.NewProviderFromEnv` returns an error for a malformed
  `OTEL_TRACES_SAMPLER_ARG` instead of silently defaulting to `1.0`
  (always-sample).

### Changed

- Cleaned up redundant doc comments and clarified `EventBus` / `EventHandler`
  semantics in `modulex.go`.
- Refactored `chi/chi_test.go` error-path tests into a single table-driven
  test.
- Updated wording in `CODING_STANDARDS.md`, `Makefile`, `README.md`, and
  planning docs.
- Minor `examples/` cleanups.

### Added

- `docs/reviews/28-07-code_review.md`: documented the v0.5.0
  code-review findings and their resolutions.
- `docs/adr/adr-0031-modulex-value-and-specialization-roadmap.md`.
- `docs/adr/adr-0032-agent-first-development-experience.md`.
- `modulex/app` package referenced from `doc.go`.

## [0.5.0] - 2026-07-28

### Changed

- **Breaking:** `nats.NewEventBus` and `rabbitmq.NewEventBus` now accept
  optional adapter options. Existing calls must continue to compile by adding
  no options or passing the new options explicitly; callers using function
  values must update their signatures.

### Fixed

- `app.Run` now defaults a nil logger safely, and manager startup failure paths
  close the configured EventBus after rolling back modules.
- Module and service registration now coordinates lifecycle-state checks with
  the mutation lock, preventing registration races during initialization.
- `WithTypedConfig` rejects nil typed pointers instead of panicking.
- Health/readiness check names and service lookup names now use consistent
  whitespace validation and normalization.
- NATS, RabbitMQ, Watermill, and JetStream adapters reject cancelled publish or
  subscribe contexts before using the broker client; subscriptions reject nil
  handlers, and NATS subscriptions now follow context cancellation.
- `rabbitmq.EventBus.Subscribe` no longer auto-acks messages before the
  handler runs. It now acks on success and nacks without requeue (logging the
  error) on failure, so a failing handler no longer silently drops the
  message with no visibility.
- `nats.EventBus.Subscribe` now logs handler errors instead of discarding
  them silently. NATS core has no ack/nack semantics, so the message still
  cannot be redelivered, but the failure is no longer invisible.
- `watermill.EventBus.Subscribe`/`Close` no longer track per-subscription
  cancel funcs by comparing `fmt.Sprintf("%p", ...)` of `context.CancelFunc`
  values, which is unreliable since closures from the same call site can
  format identically. Cancel funcs are now tracked by a unique subscription
  ID.
- RabbitMQ EventBus shutdown now rejects new subscriptions after closing,
  waits for active consumers without racing registration, and returns the
  caller's context cancellation or deadline when handlers do not finish.

### Added

- `rabbitmq.WithLogger` and `nats.WithLogger` options to configure the
  `*slog.Logger` used to report subscribe-handler errors (defaults to
  `slog.Default()`).
- A dedicated `integration-test` CI job that runs the RabbitMQ adapter's
  integration tests against a real broker service container. Previously
  these tests always skipped in CI since no broker was reachable.
- `TestEndToEnd_FullStackLifecycle` (`e2e_test.go`): an end-to-end test
  composing `Manager`, `chi`, `httpx` (health/readiness + `Serve`), `otel`
  tracing, and the `watermill` `EventBus` through a full
  Init→Start→exercise→Stop lifecycle.
- `modulex/app`: a new package providing `Run(logger, configLoader, modules,
  opts...)`, an opinionated bootstrap helper that owns manager construction,
  module registration, signal-aware context creation, and the full
  Init→Start→wait→Stop lifecycle — removing the ~30-line skeleton every
  service entrypoint otherwise hand-writes. Configurable via
  `WithContext`, `WithSignals`, `WithShutdownTimeout`, `WithManagerOptions`,
  and `WithSetup`. See `examples/bootstrap`.
- `modulex.WithTypedConfig[T any](cfg T) ManagerOption`: removes the
  hand-written type-assert-and-copy closure every `WithConfigLoader` caller
  otherwise repeats. Returns `ErrConfigTypeMismatch` from `GetConfig` when
  called with a target that isn't `*T`.
- `otel.NewProviderFromEnv(serviceName string, opts ...ProviderOption)`: an
  opt-in helper that builds an OTLP-exporting `*sdktrace.TracerProvider` from
  standard `OTEL_EXPORTER_OTLP_*` environment variables (exporter
  protocol/endpoint, sampling ratio, resource attributes) — the generic
  OTLP-provider-construction boilerplate every OTLP-exporting service
  otherwise hand-rolls. New `go.mod` dependencies:
  `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc` and
  `.../otlptracehttp`.
- `nats.JetStreamEventBus`: a new, deliberately publish-only `EventBus`
  implementation backed by NATS JetStream, for services that need
  acknowledged publishing but not JetStream consumption (which requires
  substantially more configuration than the `EventBus` interface can
  express). `Subscribe` returns `ErrJetStreamSubscribeUnsupported`.

## [0.4.2] - 2026-07-22

### Fixed

- Retracted v0.4.0 in `go.mod`. It was tagged on the wrong commit — a
  CI-permissions-only change branched off an older `main` — and published to
  the module proxy before the mistake was caught. v0.4.1 already carries the
  content that was originally intended for v0.4.0 (see that entry below); the
  proxy treats published versions as immutable, so the retraction itself
  could only take effect starting with this release, not v0.4.1.

## [0.4.1] - 2026-07-22

Republishes the content originally intended for v0.4.0 (below) under a new
version, since v0.4.0 was tagged on the wrong commit and the module proxy
would not pick up a corrected tag at the same version.

### Added

See the [0.4.0] entry below — this release's content is identical.

## [0.4.0] - 2026-07-22

**Retracted, do not use.** This version was tagged on the wrong commit and
does not actually contain the changes described below. They are published as
v0.4.1 instead.

### Added

- Readiness checks: `ReadinessRegistrar` and `ReadinessProvider` capability
  interfaces, embedded into `Registry` alongside the existing
  `HealthCheckRegistrar`/`HealthCheckProvider`. Readiness checks are a
  distinct namespace from health (liveness) checks — a failing health check
  means the process should be restarted, a failing readiness check means the
  instance should be pulled from load balancing without being restarted.
  `Manager.RegisterReadinessCheck` and `Manager.ReadinessChecks` mirror the
  existing `RegisterHealthCheck`/`HealthChecks` behavior.
- `modulex/httpx` package: `HealthHandler` and `ReadinessHandler` expose the
  registered health/readiness checks as JSON over HTTP (running checks
  concurrently, each bounded by the request deadline or a 5-second default),
  and `Serve` spawns a `*http.Server` via `modulex.TaskSpawner` with graceful
  shutdown, removing the "ListenAndServe + select + Shutdown with a timeout"
  boilerplate every HTTP-serving consumer previously hand-wrote.
- Automatic traceID/spanID propagation: `SpanContext` now carries trace and
  span IDs, and `Manager` logs parent/child span relationships via `slog`
  during `InitModules`, `StartModules`, `StopModules`, each module lifecycle
  phase, and supervised `Go` tasks.
- README documentation for the previously-undocumented
  `HealthCheckRegistrar`/`HealthCheckProvider` capability interfaces and
  `Manager.ExportDAG()` (Mermaid DAG export of the registered module graph),
  plus a new "Health Checks, Readiness, and HTTP Exposure" section covering
  `modulex/httpx`.

### Fixed

- `Manager.ExportDAG()` now renders modules and their dependencies in sorted
  order. It previously iterated the module map directly, so the generated
  Mermaid DAG's node/edge order varied from call to call, producing spurious
  diffs for consumers that regenerate and commit the DAG (e.g. a `make
  module-dag` target) even when the module topology hadn't changed.
- `StopModules`/`waitForTasks` no longer drops or double-reports supervised
  task errors depending on timing. Task errors were read from two different
  places — a per-`TaskHandle` check and a separate `m.taskErrs` slice — which
  meant a task that had already finished (and been removed from the manager's
  live task set) *before* `StopModules` was called had its error silently
  dropped whenever the overall wait then timed out, while a task that
  finished *while* `StopModules` was still waiting on it had its error
  reported twice. Task errors are now read from `m.taskErrs` exactly once,
  which is the single point every supervised task already records its result
  to before signalling completion.

## [0.3.0] - 2026-07-20

### Added

- `HealthCheckRegistrar`/`HealthCheckProvider` capability interfaces,
  embedded into `Registry`, and `Manager.RegisterHealthCheck`/`HealthChecks`
  for registering and aggregating module health checks.
- `Manager.ExportDAG()`: Mermaid-compatible DAG visualization of the
  registered module dependency graph.
- `WithEventBus` and `WithLogger` `ManagerOption`s.

### Changed

- **Breaking:** `NewManager` now takes only `...ManagerOption` instead of
  positional `(eb, logger, configLoader, opts...)` arguments; pass
  `WithEventBus`/`WithLogger` explicitly where those were previously
  positional.
- RabbitMQ and Watermill `EventBus` adapters: propagate trace context over
  AMQP headers, and fix a subscriber-cancellation bug on the Watermill
  adapter.

## [0.2.0] - 2026-07-18

### Added

- Goroutine leak detection via `go.uber.org/goleak` in the core module and
  all adapter sub-packages (chi, nats, rabbitmq, watermill, otel).
- `make release` target to tag, push, and create GitHub releases.
- `make publish-godev` target to manually request go.dev re-indexing.
- Release workflow notifies `proxy.golang.org` and `pkg.go.dev` to
  trigger module indexing after a new version tag is pushed.
- `make publish-godev` fetches the latest version from `proxy.golang.org`
  and links to `pkg.go.dev` for manual re-indexing.
- `modboundary` analyzer: `-dbschema` and `-sqltables` flags for
  cross-module database table reference detection.
- `modulex/otel/middleware.go`: HTTP middleware (`HTTPMiddleware`) and
  subscriber middleware (`SubscriberMiddleware`) for automatic span
  creation with OpenTelemetry.

### Changed

- Marked the library readiness checklist's "publish v0 prereleases" items
  complete, referencing the [v0.1.0](https://github.com/mediusfy/modulex/releases/tag/v0.1.0)
  release.
- Marked ADR-0030 (Modulex Open-Source Release Readiness Plan) as
  Implemented.

## [0.1.0] - 2026-07-18

Initial v0 prerelease.

### Added

- Typed service keys and generic `Provide`/`Resolve` helpers (`Key[T]`) for
  type-safe service wiring.
- `ErrServiceTypeMismatch` sentinel for typed resolution failures.
- Supervised background task execution with `TaskHandle`, `PanicPolicy`, and
  lifecycle-owned cancellation.
- `Registry.Go` now propagates OpenTelemetry trace context, recovers panics,
  returns a handle, and awaits tasks during shutdown.
- `CONTRIBUTING.md`, `SECURITY.md`, and this changelog.
- `make test-arch` target for race-detector tests.
- GitHub Actions CI workflow (`ci.yml`) running build, vet, race tests, format
  checks, `go mod tidy` verification, and `golangci-lint` on pull requests and
  `main` pushes, with the build-and-test job running on Ubuntu and macOS
  runners.
- Dependabot configuration for weekly Go module and GitHub Actions updates.
- GitHub Actions release workflow (`release.yml`) that gates releases on
  formatting, `go mod tidy`, vet, lint, vulnerability scanning, build, and
  tests before creating auto-generated releases for version tags.
- `make vuln` target and GitHub Actions vulnerability scanning job using
  `govulncheck`.
- Explicit `.golangci.yml` configuration and CI pin to `golangci-lint` v2.12.2.
- Public subpackages for framework adapters: `modulex/nats`, `modulex/rabbitmq`,
  `modulex/watermill`, `modulex/chi`, and `modulex/otel`.
- GitHub issue templates (bug report and feature request) and pull request
  template.
- README CI status badge.
- `COMPATIBILITY.md` documenting the project’s compatibility policy.
- Package-level `doc.go` for root package documentation.
- Table-driven tests for the Watermill `EventBus` adapter.
- Library readiness checklist under `docs/planning/library-readiness-checklist.md`.
- `SUPPORT.md` documenting how to get help, report bugs, and ask questions.
- `docs/planning/comparison-with-alternatives.md` comparing Modulex with plain
  constructor injection, Wire, Fx, and Dig.
- `docs/planning/migration-guide.md` documenting breaking v0 changes.
- Go version matrix in CI (`1.26.x` and `stable`) for Ubuntu and macOS runners.
- `.github/CODEOWNERS` for default review routing.
- Fuzz test for dependency graph validation (`FuzzGraphValidation`).
- Failure-injection test asserting start rollback joins stop errors.
- Isolated table-driven tests for the NATS `EventBus` adapter using an
  embedded NATS server.
- Table-driven tests for the RabbitMQ `EventBus` adapter that skip gracefully
  when no broker is available.
- Adapter-specific README files for `modulex/nats` and `modulex/rabbitmq`.
- OpenSSF Scorecard workflow and README badge for supply-chain health checks.
- README links to compatibility, comparison, migration, support, security, and
  contributing documentation.
- `docs/planning/lifecycle-guide.md` documenting lifecycle states,
  transitions, rollback, shutdown, and task supervision.
- `docs/planning/task-supervision-guide.md` documenting supervised background
  tasks, panic policies, and task error handling.
- `docs/planning/error-handling-guide.md` documenting sentinel errors,
  lifecycle errors, rollback errors, and task errors.
- Pluggable `modulex.Tracer` interface with a built-in no-op implementation.
- `WithTracer` manager option to inject a custom tracer implementation.
- `modulex/otel` package adapting an OpenTelemetry `TracerProvider` to
  `modulex.Tracer`, including span status and error recording.
- `modulex/chi` package providing typed service-key registration and resolution
  for Chi routers so the core package does not depend on Chi.
- Monolith and remote-adapter deployment examples under `examples/deployment`
  showing how the same domain interfaces can be wired locally or remotely.
- `golang.org/x/sync/errgroup` dependency for structured concurrent awaiting of
  supervised background tasks during shutdown.
- `notification.RemoteModule` example demonstrating a remote client adapter
  registered under the same typed service key as the local implementation.
- Optional `modulex.Startable` and `modulex.Stoppable` lifecycle capability
  interfaces so modules can opt into startup and shutdown hooks.
- Smaller registry capability interfaces (`ServiceRegistry`, `ServiceRegistrar`,
  `ServiceResolver`, `EventBusProvider`, `ConfigProvider`, `LoggerProvider`,
  `TaskSpawner`) so modules can depend on only the operations they need.
- Tests verifying that modules without `Startable`/`Stoppable` are skipped
  during startup, shutdown, and rollback.
- `examples/external-consumer`, a standalone Go module (its own `go.mod`)
  that imports only the core `modulex` package, plus
  `scripts/check-consumer-boundary.sh` and a `make check-consumer-boundary`
  target that fail CI if any integration adapter dependency (chi, nats,
  rabbitmq, watermill, otel) leaks into a core-only consumer's build graph.
- `TestEventBusClosedAfterAllModulesStop` proving `StopModules` closes the
  shared `EventBus` only after every module has stopped.
- Explicit doc comments and tests on the `nats` and `rabbitmq` adapters
  clarifying that `Close` does not close the caller-owned connection/channel,
  and documentation in `docs/planning/lifecycle-guide.md` describing which
  integration resources the manager owns versus the caller.
- `tools/modboundary`, an optional `go/analysis` module providing a
  `modboundary` analyzer that flags direct imports between sibling feature
  modules (only allow-listed subpackages such as `ports` may cross a
  boundary), exempting composition roots and a module's own external test
  package. Includes `analysistest`-driven allowed/forbidden import-graph
  fixtures, `scripts/check-module-boundary.sh` (`make
  check-module-boundary`), and a `module-boundary` CI job that runs it
  against `examples/deployment`.
- `scripts/check-api-compat.sh` (`make check-api-compat`), which reports
  API compatibility since the latest git tag for the core package and each
  adapter sub-package using `golang.org/x/exp/cmd/apidiff`, wired into CI
  as the `api-compat` job.
- `scripts/check-changelog.sh` (`make check-changelog`), which fails a pull
  request that touches non-exempt files without updating `CHANGELOG.md`
  (dependency-bump-only and `.github/**`-only changes, and any
  `dependabot[bot]` PR, are exempt), wired into CI as the `changelog` job.

### Changed

- **BREAKING:** `Registry.Go` signature changed from
  `Go(ctx, name, func(ctx context.Context))` to
  `Go(ctx, name, func(ctx context.Context) error) (*TaskHandle, error)`.
- **BREAKING:** `NewManager` no longer accepts a Chi router. Applications that
  use Chi register the router via `modulex/chi.RegisterRouter` and modules
  resolve it via `modulex/chi.ResolveRouter`.
- **BREAKING:** `Registry.Router()` and `Registry.Tracer()` are removed. The
  router is resolved as a typed service and the tracer is injected via
  `WithTracer`.
- Incident example updated to register its service via a typed key and to start
  a supervised heartbeat task.
- README expanded with typed wiring documentation, non-goals, and an honest
  comparison with plain constructor injection.
- **BREAKING:** NATS, RabbitMQ, and Watermill event-bus constructors moved from
  the root package to `modulex/nats`, `modulex/rabbitmq`, and `modulex/watermill`.
  Adapter type names are now `EventBus` and constructors are `NewEventBus` in
  each subpackage.
- **BREAKING:** The `Module` interface no longer requires `Start` and `Stop`.
  Modules that need startup/shutdown behavior now implement `modulex.Startable`
  and/or `modulex.Stoppable`.
- **BREAKING:** `NewManager` now returns `(*Manager, error)` instead of
  `*Manager`. Construction fails with `ErrInvalidPanicPolicy` if
  `WithPanicPolicy` is given a value outside the defined `PanicPolicy` enum.
  A `nil` event bus still defaults to a no-op implementation, so existing
  callers that pass `nil` for local development are unaffected beyond the
  new return value.

### Fixed

- Race in `StopModules` where errors from supervised tasks that finish early
  were not collected during shutdown.

## [0.0.0] - 2026-07-17

### Added

- Initial prototype: module lifecycle orchestration, dependency graph validation,
  service locator, and pluggable event-bus adapters (Chi, NATS, RabbitMQ,
  Watermill, OpenTelemetry).

[Unreleased]: https://github.com/mediusfy/modulex/compare/v0.19.0...HEAD
[0.19.0]: https://github.com/mediusfy/modulex/compare/v0.18.0...v0.19.0
[0.18.0]: https://github.com/mediusfy/modulex/compare/v0.17.2...v0.18.0
[0.17.2]: https://github.com/mediusfy/modulex/compare/v0.17.1...v0.17.2
[0.17.1]: https://github.com/mediusfy/modulex/compare/v0.17.0...v0.17.1
[0.17.0]: https://github.com/mediusfy/modulex/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/mediusfy/modulex/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/mediusfy/modulex/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/mediusfy/modulex/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/mediusfy/modulex/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/mediusfy/modulex/compare/v0.11.2...v0.12.0
[0.11.2]: https://github.com/mediusfy/modulex/compare/v0.11.1...v0.11.2
[0.11.1]: https://github.com/mediusfy/modulex/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/mediusfy/modulex/compare/v0.10.2...v0.11.0
[0.10.2]: https://github.com/mediusfy/modulex/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/mediusfy/modulex/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/mediusfy/modulex/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/mediusfy/modulex/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/mediusfy/modulex/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/mediusfy/modulex/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/mediusfy/modulex/compare/v0.5.2...v0.6.0
[0.5.2]: https://github.com/mediusfy/modulex/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/mediusfy/modulex/compare/v0.4.2...v0.5.1
[0.4.2]: https://github.com/mediusfy/modulex/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/mediusfy/modulex/compare/v0.3.0...v0.4.1
[0.4.0]: https://github.com/mediusfy/modulex/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/mediusfy/modulex/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/mediusfy/modulex/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/mediusfy/modulex/releases/tag/v0.1.0
[0.0.0]: https://github.com/mediusfy/modulex/releases/tag/v0.0.0
