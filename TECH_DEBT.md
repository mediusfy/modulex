# Technical debt

## Resolved (wave 2)

- **Secret redaction duplication (`patchapply/secrets.go`)**: Consolidated onto `provenance.RedactSecrets`.
- **JetStream fetch loop duplication (`nats/jetstream.go`, `nats/jetstream_concurrent.go`)**: Extracted shared `runDurableFetchLoop` alongside `startKeepAliveLoop`.
- **Contract diagnostic handling (`tools/agentcli`, `tools/mcpserver`)**: Extracted `contract.Inspect` / `contract.Diagnostic` so both CLI `Doctor` and MCP `read_contract` share parse/validation classification. (Note: `LoadProtectedPathsAtRef` error handling remains intentionally distinct — `agentcli` fails on bad `baseRef`, whereas `mcpserver.reviewDiff` only fails on `review.ErrContractUnparseable` and lets `CheckProtectedPaths` report `StatusUnavailable` inside `Results`.)
- **Coding standards alignment**: Replaced mutable package-level `var`s (`services/prreview` `reviewedActions`, `ReviewsStreamSubjects`, `openAIProviders`, `minimalReviewPermissions`; `agentdocs.docTemplate`; `tools/scaffold` `tmpl`/`fileSpecs`) with helper functions, and wrapped `apperrors.Error` sentinels on `fmt.Errorf` returns in `services/prreview/{store,githubauth,worker}` and `grpc`, `httpx`, `otel`, `nats`, `kafka`, `rabbitmq`.

## Remaining

### services/prreview/worker/worker.go — comment delivery across lease changes

GitHub writes and job-store transactions cannot commit atomically. The worker limits writes to the lease deadline, retains a newly created ID during a transient store outage, checks delivery before metering, and reconciles App-owned comments marked with `<!-- modulex-prreview:comment -->` via `CommentFinder.FindComment` when `CommentID` is absent. A server accepting a stale edit after client cancellation can still leave a stale note until the next push or takeover.

### Go standards audit (Dec 2026) — deferred low findings

These were left out on purpose when the rest of the audit was fixed. Each needs a decision or is mechanical churn with little payoff.

- **Test complexity.** `review/protectedpaths_test.go`, `wire_test.go` and `modulex_test.go` have test functions over the funlen/gocognit limits. Production code is within them.
- **Exported functions that take large structs by value** (`agentdocs.Generate`, `agentdocs.Drift`, `agentreview.Review`, `agentreview.Envelope`, `approval.Grant.ToProvenanceApproval`, `semindex.EvaluateSeverity`). Switching to pointers is an API change for a copy that is not on a hot path.
- **`nlreturn`** (blank line before return) is not enabled. The codebase never followed it, and adopting it rewrites ~860 lines.
- **Log messages are literals**, not `logMsg*` constants (~25 library sites). The messages are each used once.
- **External `_test` packages** (`testpackage` flags 32 in root). Both styles are in use; pick one before enforcing either.

## Repository-wide code review (Dec 2026)

Findings identified during the repository-wide review (tracked here and addressed on `feat/code-review-fixes-d80bfc`):

### Bugs, resource leaks & edge-case gaps
- `connect/health.go`: `HealthService.Watch` ignores `ctx` cancellation and can leak its ticker goroutine if `stop()` is not called.
- `grpc/health.go`: `HealthServer.Watch` panics on a zero-value `HealthServer{}` (`h.watchInterval <= 0`).
- `nats/nats.go`: `EventBus.Close` sets `n.closed = true` before `busshutdown.WaitGroup`, making retries after timeout a no-op.
- `services/prreview/worker/progress.go`: `**Some checks failed.**` banner is emitted inside the per-check loop instead of once per report.
- `services/prreview/internal/bootstrap/bootstrap.go` & `cmd/{receiver,worker}`: `OpenStore` clients (`*firestore.Client` / `*store.Postgres`) are never closed on shutdown.
- `services/prreview/internal/bootstrap/bootstrap.go`: `serve` logs shutdown with a cancelled `ctx` instead of `context.WithoutCancel(ctx)`.
- `services/prreview/ai/ai.go`: `openAICompatibleComment` lacks dial-time SSRF IP checks and `CheckRedirect` blocking; `buildPrompt` truncates `diff` at raw byte boundaries.
- `services/prreview/worker/evidence.go`: `(*verification).status()` and `refreshEvidence` lack nil guards on `*verification`.
- `services/prreview/store/memory.go`: `(*Memory).Seen` never prunes expired entries from `m.dedup`.
- `tools/modboundary/modboundary.go`: `globToRegexp` fails on trailing `**` (e.g. `foo/**`); `checkSQLTableRef` compiles a regex per table per literal in nested loops.
- `patchapply/secrets.go` & `tools/scaffold/scaffold.go`: UTF-8 unsafe byte slicing (`previewContent`, `deriveNames`), missing Go keyword guard in `deriveNames`, and comment/quote handling in `parseModuleDirective`.
- `approval/store.go`: `FileStore.Save` writes to a fixed `.tmp` path instead of `os.CreateTemp` with cleanup and `Chmod`.
- `editors/vscode` & `editors/intellij`: child MCP process leaks on failed `initialize`, missing request timeouts, incomplete `VerificationStatus` enum in `ToolSurface.kt`, unchecked `service.root!!` in `Actions.kt`, webview panel proliferation in `extension.ts`, and fragile `git status --porcelain` parsing without `-z`.

### Duplication & simplification
- Secret-detection regexes duplicated across `provenance/provenance.go`, `contract/secrets.go`, and `patchapply/secrets.go`.
- `connect/` and `grpc/` duplicate health-service routing/runners and error-mapping/translation (`grpc.TranslateError` also lacks double-wrap guard and multi-unwrap).
- `nats/`, `kafka/`, and `rabbitmq/` duplicate `SubscribeWithOptions` preambles; `nats/jetstream.go` and `nats/jetstream_concurrent.go` duplicate fetch/keepalive loops; `nats/jetstream.go` uses a custom `recover()` instead of `internal/handlerpanic.Recover`.
- `tools/agentcli/` and `tools/mcpserver/` duplicate verification classification/approval/execution and contract load/validate handling; `agentcli` ignores `ctx` in `Discover` and diverges on `LoadProtectedPathsAtRef` error handling.
- `health.go`, `diagnostics.go`, and `dag.go` can use `maps.Clone`, `slices.Sorted(maps.Keys(...))`, and a shared `normalizedDependsOn` helper.
- `services/prreview/githubauth/githubauth.go` duplicates GitHub REST request/header/body-limit boilerplate; `services/prreview/store/` duplicates `now()` clock fallback.
- `review/protectedpaths.go` and `review/secrets.go` duplicate hunk-header regexes.
- `editors/vscode` and `editors/intellij` duplicate `render`, `server` resolution, and `git status` helpers.

### Style alignment (`CODING_STANDARDS.md`)
- Bare `fmt.Errorf` without sentinel `apperrors.Error` constants in `services/prreview/`, adapters (`grpc`, `httpx`, `otel`, `nats`, `kafka`, `rabbitmq`), and `review/protectedpaths.go` (`var errInvalidRef`).
- Raw string log keys instead of `logKey*` constants (`httpx/httpx.go`, `kafka/durable.go`).
- Mutable package-level `var`s (`services/prreview`, `agentdocs`, `tools/scaffold`).
- Missing OpenTelemetry tracing in `services/prreview`.

