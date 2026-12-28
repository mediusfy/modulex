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
