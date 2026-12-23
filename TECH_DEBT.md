# Technical debt

## services/prreview/worker/worker.go — comment delivery across lease changes

GitHub writes and job-store transactions cannot commit atomically. The worker limits writes to the lease deadline, retains a newly created ID during a transient store outage and checks delivery before metering. A crash before persistence or a server accepting an edit after client cancellation can still leave an orphan or a stale note. A future reconciler should identify App-owned comments with a stable PR marker and restore the latest confirmed result after a takeover.

## Go standards audit (Dec 2026) — deferred low findings

These were left out on purpose when the rest of the audit was fixed. Each needs a decision or is mechanical churn with little payoff.

- **`modulex.go` is ~2,000 lines in one file.** Splitting it (lifecycle, registry, tasks, health) would make review easier but touches every open branch. Do it in a quiet window.
- **Test complexity.** `review/protectedpaths_test.go`, `wire_test.go`, `modulex_test.go` and `services/prreview/worker/worker_test.go` have test functions over the funlen/gocognit limits. Production code is within them.
- **Exported functions that take large structs by value** (`agentdocs.Generate`, `agentdocs.Drift`, `agentreview.Review`, `agentreview.Envelope`, `approval.Grant.ToProvenanceApproval`, `semindex.EvaluateSeverity`). Switching to pointers is an API change for a copy that is not on a hot path.
- **`nlreturn`** (blank line before return) is not enabled. The codebase never followed it, and adopting it rewrites ~860 lines.
- **Log messages are literals**, not `logMsg*` constants (~25 library sites). The messages are each used once.
- **External `_test` packages** (`testpackage` flags 32 in root). Both styles are in use; pick one before enforcing either.
- **Import grouping.** The repo's `CODING_STANDARDS.md` asks for three groups (stdlib, third-party, module); the Go standards doc asks for two. Reconcile the docs before enforcing either.
- **Sonar scope.** `sonar-project.properties` excludes `mocks/**` but not `cmd/` or generated `*.pb.go`.
