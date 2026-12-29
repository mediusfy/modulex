# Technical debt

## Remaining

### services/prreview/worker/worker.go — comment delivery across lease changes

GitHub writes and job-store transactions cannot commit atomically. The worker limits writes to the lease deadline, retains a newly created ID during a transient store outage, checks delivery before metering, and reconciles App-owned comments marked with `<!-- modulex-prreview:comment -->` via `CommentFinder.FindComment` when `CommentID` is absent. A server accepting a stale edit after client cancellation can still leave a stale note until the next push or takeover.

### Go standards audit (Dec 2026) — intentional deferrals

These were left out on purpose when the rest of the audit was fixed. Each needs a decision or is mechanical churn with little payoff.

- **Exported functions that take large structs by value** (`agentdocs.Generate`, `agentdocs.Drift`, `agentreview.Review`, `agentreview.Envelope`, `approval.Grant.ToProvenanceApproval`, `semindex.EvaluateSeverity`). Switching to pointers is an API change for a copy that is not on a hot path.
- **`nlreturn`** (blank line before return) is not enabled. The codebase never followed it, and adopting it rewrites ~860 lines.
- **Log messages are literals**, not `logMsg*` constants (~25 library sites). The messages are each used once.
- **External `_test` packages** (`testpackage` flags 32 in root). Both styles are in use; pick one before enforcing either.

## Resolved

### Wave 6

- **Remaining non-complexity SonarCloud findings**:
  - Fixed `.github/scripts/ai_context.py` super-linear heading regex (`python:S8786`) and constant-return `_cmd_from_push` (`python:S3516` BLOCKER).
  - Fixed `editors/vscode/src/` TypeScript findings (`extension.ts` unnecessary `async`, `mcpClient.ts` `readonly` + optional chaining, `render.ts` nested template literal).
  - Sorted `apt-get install` packages alphanumerically in `services/prreview/Dockerfile` (`docker:S7018`).
  - Renamed shadowed `real` identifiers in `approval/adversarial_repro_test.go` and `semindex/semindex_test.go` (`go:S978`), inlined `CheckToken` in `approval/adversarial_repro_test.go` (`go:S8193`), grouped consecutive parameters in `nats/jetstream_internal_test.go` and `modulex_test.go` (`go:S8209`), and documented the empty `main()` in `tools/modboundary/testdata/src/allowed/comproot/main.go` (`go:S1186`).

### Wave 5

- **Production Go SonarCloud findings**:
  - Reduced cognitive complexity (`go:S3776`) by extracting focused helpers in `nats/nats.go` (`buildSubscribeCallback`, `watchSubscribeContext`), `services/prreview/ai/ai.go` (`ssrfDialContext`), `services/prreview/worker/worker.go` (`lookupExistingCommentID`), `tools/modboundary/modboundary.go` (`buildTableMatchers`, `scanLiteralsForTableRefs`, `translateGlobSegment`), `contract/contract.go` (`validateProjects`, `validateCommands`, `validateProtectedPaths`), `contract/secrets.go` (`appendVerificationFields`, `appendIndexedStrings`), `review/protectedpaths.go` (`firstProtectedMatch`), and `discovery/discovery.go` (`fileHasMainFunc`).
  - Replaced 8-parameter functions (`go:S107`) with parameter structs in `services/prreview/githubauth/githubauth.go` (`githubRequest`) and `rabbitmq/rabbitmq.go` (`consumeLoopConfig`), and grouped consecutive same-type parameters (`go:S8209`) in `nats/jetstream.go`, `watermill/watermill.go`, and `services/prreview/store/{postgres,firestore,memory}.go`.
  - Extracted duplicated literals (`go:S1192`) in `tools/agentcli/cmd/modulex/main.go`, `modtest/rollback.go`, and `verify/verify.go`, simplified `modtest/rollback.go` (`go:S8193`), and reused `ctx` for shutdown timeout in `examples/hexagonal/main.go` (`go:S8239`).

### Wave 4

- **`services/prreview` OpenTelemetry tracing**: Wired opt-in `modulex.Tracer` spans (`receiver.handle`, `worker.Handle`, `worker.reviewOnce`, `worker.runEngineAndAI`) via nil-safe `services/prreview/internal/traceutil` with safe metadata attributes (`delivery_id`, `owner`, `repo`, `pr_number`), error recording, and unit tests in `receiver` and `worker`. (Shipped binaries still leave `Tracer` nil until concrete OTel wiring is added.)

### Wave 3

- **Shared RPC health/error primitives (`connect/`, `grpc/`)**: Extracted `internal/rpc` (`HealthRouter`, `HealthChecker`, `ReadinessService`, `DefaultWatchInterval`, `DefaultCheckTimeout`, `ServerErrorConfig`, `DefaultCode`, `LogHiddenError`, `InternalErrorMessage`) while preserving all exported `connect` and `grpc` APIs.
- **Error-tree flattening & UTF-8 truncation**: Extracted `apperrors.Flatten` (replacing `agentreview.flattenErrors` and `tools/mcpserver.unwrapErrors`) and `internal/textutil.TruncateUTF8` (replacing the `utf8.RuneStart` walk-back loops in `patchapply/secrets.go` and `services/prreview/ai/ai.go`).
- **`services/prreview/` simplifications**: Extracted `nowOrDefault` in `services/prreview/store/`, and split `(*Worker).reviewOnce` and `(GitFetcher).Fetch` into focused helpers.
- **Test complexity (`funlen`/`gocognit`)**: Split oversized test functions in `review/protectedpaths_test.go`, `wire_test.go`, and `modulex_test.go` into focused test cases and helpers.

### Wave 2 (PR #304)

- **Secret redaction duplication (`patchapply/secrets.go`)**: Consolidated onto `provenance.RedactSecrets`.
- **JetStream fetch loop duplication (`nats/jetstream.go`, `nats/jetstream_concurrent.go`)**: Extracted shared `runDurableFetchLoop` alongside `startKeepAliveLoop`.
- **Contract diagnostic handling (`tools/agentcli`, `tools/mcpserver`)**: Extracted `contract.Inspect` / `contract.Diagnostic` so both CLI `Doctor` and MCP `read_contract` share parse/validation classification. (Note: `LoadProtectedPathsAtRef` error handling remains intentionally distinct — `agentcli` fails on bad `baseRef`, whereas `mcpserver.reviewDiff` only fails on `review.ErrContractUnparseable` and lets `CheckProtectedPaths` report `StatusUnavailable` inside `Results`.)
- **Coding standards alignment**: Replaced mutable package-level `var`s (`services/prreview` `reviewedActions`, `ReviewsStreamSubjects`, `openAIProviders`, `minimalReviewPermissions`; `agentdocs.docTemplate`; `tools/scaffold` `tmpl`/`fileSpecs`) with helper functions, and wrapped `apperrors.Error` sentinels on `fmt.Errorf` returns in `services/prreview/{store,githubauth,worker}` and `grpc`, `httpx`, `otel`, `nats`, `kafka`, `rabbitmq`.

### Repository-wide code review (PR #303)

- **Bugs, resource leaks & edge-case gaps**: Fixed `connect/health.go` `Watch` context cancellation/ticker leak, `grpc/health.go` zero-value `HealthServer` panic, `nats/nats.go` `EventBus.Close` retry guard, `services/prreview/worker/progress.go` failure banner placement, `services/prreview` `Store.Close()` on shutdown and `context.WithoutCancel` shutdown logging, `services/prreview/ai/ai.go` SSRF dial/redirect guards and UTF-8 diff truncation, `services/prreview/worker/evidence.go` nil `*verification` guards, `services/prreview/store/memory.go` expired dedup pruning, `tools/modboundary` trailing `**` globs and precompiled SQL table regexes, `patchapply/secrets.go` & `tools/scaffold/scaffold.go` UTF-8/keyword/module-directive handling, `approval/store.go` atomic `os.CreateTemp` save, and `editors/{vscode,intellij}` MCP lifecycle/timeouts/status parsing.
- **Duplication & simplification**: Consolidated shared helpers across `health.go`, `diagnostics.go`, `dag.go`, `grpc`, `nats`, `review`, `tools/agentcli`, `services/prreview/githubauth`, and `editors/{vscode,intellij}`.
- **Style alignment**: Aligned `logKey*` constants (`httpx/httpx.go`, `kafka/durable.go`) and `var errInvalidRef` (`review/protectedpaths.go`) with `CODING_STANDARDS.md`.
