# Agent MCP Server Guide

This guide covers `tools/mcpserver`: the read-only MCP server for agent
workflows, per [ADR-0032](../adr/adr-0032-agent-first-development-experience.md)
("Agent-First Development Experience")'s "MCP boundary" section (Jira
MOD-68):

> The initial MCP server is read-only and should expose stable operations
> such as: discover projects; read the repository contract; inspect the
> module graph; find affected modules; recommend verification; run
> declared verification; review a diff; create a handoff.
>
> Write-capable tools are separate, disabled by default, and require an
> explicit approval token or human confirmation. The MCP server must call
> the same domain and CLI APIs rather than implementing a second source of
> repository logic.

Every tool below is a thin adapter over an existing leaf package —
`discovery.Discover`, `contract.Contract`/`Validate`, `verify.PlanFor`/`Run`,
`review.Review`, `provenance.Envelope` — with no new domain logic; see each
package's own guide for the mechanics `mcpserver` inherits rather than
reimplements.

`tools/mcpserver` is a separate, nested Go module (own `go.mod`), like
`tools/modboundary`, `tools/scaffold`, and `tools/provenanceci`: this keeps
the MCP SDK dependency
([`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk),
the official Go SDK, maintained with Google) out of the root module's build
graph. It depends on the root module via a local `replace` directive, the
same way `tools/provenanceci` does. Verified alongside the other nested
modules by `make check-nested-modules`.

## No write-capable tools

Nothing in this package can mutate the target repository, run a git command
beyond a read-only one (`status`, `diff`, `rev-parse`), grant or consume an
approval, or apply a patch. This is what makes the server "read-only" per
the ADR. A future ticket may add a separate, explicitly write-capable tool
set (behind its own approval mechanism, per ADR-0032's "Safety and
governance" section) — this package intentionally does not.

`run_verification` does consult a blocked check's approval status, but only
by loading root's `approval.FileStore` (`approval.DefaultStorePath`) and
calling the non-consuming `Broker.DryRunCheck` (see the
[Agent Approval Broker Guide](agent-approval-broker-guide.md)'s "Dry runs"
section) — it reports whether an approval already exists elsewhere,
nothing more. No tool here can call `Broker.Grant`; a grant can only be
created by `modulex agent approve` (see the
[Agent CLI Guide](agent-cli-guide.md)), a separate, human-run CLI process.

## The eight tools

| Tool | Input | Output | Backing call |
|---|---|---|---|
| `discover_repository` | `root` | `repository` (`discovery.Repository`) | `discovery.Discover` |
| `read_contract` | `root` | `present`, `contract`, `validation_errors` | read `<root>/modulex.agent.yaml` + `yaml.Unmarshal` + `contract.Contract.Validate` |
| `inspect_repository` | `root` | `report` (`agentplan.InspectReport`) | `agentplan.Inspect` (also `modulex agent inspect`) |
| `plan_change` | `root`, `intent`, `files` | `plan` (`agentplan.PlanRecord`) | `agentplan.Plan` (also `modulex agent plan`); reads only, writes nothing |
| `recommend_verification` | `changed_files`, `root` (optional) | `plan` (`verify.Plan`) | `verify.PlanFor` (or `discovery.Discover` + `verify.PlanForModules` when `root` is set) |
| `run_verification` | `root`, `checks`, `allow_network` | `results` (`[]provenance.VerificationResult`), `approval_status` (`map[string]provenance.Status`) | `discovery.Discover` (tools) + `verify.Run` + `approval.Broker.DryRunCheck` |
| `review_diff` | `root`, `base_ref`, `head_ref`, `allow_network` | `results` (`[]provenance.VerificationResult`) | `discovery.Discover` (tools) + `review.Review` |
| `create_handoff` | `root`, `agent_name`, `verification` | `envelope` (`provenance.Envelope`) | `discovery.Discover` + `git rev-parse` + `provenance.Envelope.Redact`/`Validate` |

Two of ADR-0032's eight listed operations collapse into an existing tool
rather than getting one of their own, because the underlying package output
already contains both:

- **"inspect the module graph"** → `discover_repository`. `discovery.Repository.Modules`
  and `.CompositionRoots` already *are* the module graph; a separate tool
  would return a strict subset of `discover_repository`'s own output.
- **"find affected modules"** → `recommend_verification`. `verify.PlanFor`'s
  `Plan.FocusedChecks` already *is* "what's affected by these changed
  files"; `recommend_verification` and "find affected modules" are the same
  call under two names.

Every tool's handler is a thin `AddTool` adapter over a plain, table-tested
Go function (`discoverRepository`, `readContract`, `recommendVerification`,
`runVerification`, `reviewDiff`, `buildHandoffEnvelope`) — see
`tools/mcpserver/*.go` and their `*_test.go` files.

### `read_contract`'s tri-state result

`read_contract` never treats "no contract file" as an error — most
repositories don't have a `modulex.agent.yaml` yet, and that's a normal
outcome an agent should be able to branch on, not a failure to catch:

| `present` | `contract` | `validation_errors` | Meaning |
|---|---|---|---|
| `false` | — | — | No `modulex.agent.yaml` at `root` |
| `true` | `null` | one parse-error string | File present but not valid YAML |
| `true` | parsed contract | one string per violated rule | File present, parsed, but fails `Contract.Validate()` |
| `true` | parsed contract | `null` | File present and fully valid |

## Safety: `run_verification` classifies the `Command` you give it before running it

`run_verification`'s `checks[i].command` is executed by `verify.Run` via a
shell (`sh -c`) — this is not a new risk introduced by the MCP layer;
`verify.CheckSpec.Command` has always worked this way for its existing
callers (`verify.FullGates()`, `review.Checks()`). What's new is that
`run_verification` lets an MCP *caller* supply `Command` directly, rather
than only ever running commands `verify.PlanFor` built itself from this
repository's own trusted rule table.

Before handing any check to `verify.Run`, `runVerification` classifies its
`Command` with `discovery.ClassifyCommand` — the same fail-safe classifier
ADR-0032's command-classification model already defines (`safe`,
`mutating`, `networked`, `destructive`, `approval_required`, with anything
unrecognized failing safe to `approval_required`). A `Command` classifying
as `mutating`, `destructive`, or `approval_required` is never executed: it
comes back as `StatusApprovalRequired` with `ClassifyCommand`'s own reason,
instead of running. `mutating` is blocked alongside the other two — not
just `destructive`/`approval_required` — because this package's whole
premise is that nothing in it can mutate the target repository, and a
`mutating` command (e.g. `git add`/`git commit`, `make fmt`) is,
definitionally, exactly that; "the classifier says it's safe to run
unattended" is a different question from "safe for a read-only tool to
run." Only `safe` and `networked` commands run (`networked` still subject
to the existing `Networked`/`allow_network` gate in `verify.Run`). This
does not itself grant, consume, or authenticate anything — it only refuses
to run what the repository's existing classifier already flags as unsafe
or mutating, closing the gap a caller-supplied `Command` would otherwise
leave open.

For every blocked check, `approval_status[name]` additionally reports
whether an [`approval.Broker`](agent-approval-broker-guide.md) grant
already exists for `approval.Scope{Action: name}`, via a fresh
`approval.FileStore.Load()` from root's `.modulex/approvals.json`
(`approval.DefaultStorePath`) and the non-consuming `Broker.DryRunCheck` —
so a caller can distinguish "blocked, no approval yet" from "blocked,
already approved elsewhere" without this tool ever gaining an execution
path for a blocked command. Loaded fresh on every call, not cached, so a
grant created by a separate `modulex agent approve` invocation (see the
[Agent CLI Guide](agent-cli-guide.md)) — even one run after this server
started — is still seen. Nothing in this package can call `Broker.Grant`;
this tool only ever reads the file `modulex agent approve` writes.

**`run_verification` remains intended for `Command` values that originated
from this repository's own tooling** — copied from a prior
`recommend_verification` or `review_diff` result, or from `verify.FullGates()`
— **not arbitrary caller-authored shell.** The classifier is defense in
depth, not a substitute for that expectation: it recognizes a narrow,
Go/git/make-specific rule table (see `discovery/classify.go`), so an
unrecognized-but-actually-harmless command (e.g. a one-off `echo` or a
non-Go toolchain's own test runner) is also reported as
`StatusApprovalRequired` under the same fail-safe default, not just a truly
dangerous one. This is consistent with the ADR's framing: "run declared
verification" is explicitly listed as part of the *read-only* server's
surface. Read-only here means "no tool writes to the repository or mutates
external state" (no file writes, no git mutation, no approvals) — not "no
tool ever spawns a process."

`review_diff`'s `base_ref`/`head_ref`, by contrast, are safe from injection
by construction regardless of content: `review.Review`'s `git diff`
invocation uses an argv slice (`exec.CommandContext`), never a shell — a bad
ref just makes the git command fail, surfaced as a `StatusUnavailable`
result, never as arbitrary code execution.

## `root` is a real working directory for every tool

`root` is resolved once per call (defaulting empty to `"."`) and used both
to detect which tools are on `PATH` (`discovery.Discover(root).Tools`,
gating `RequiredTool`) *and* as the actual working directory the
underlying commands run in:

- `run_verification` sets every runnable check's `verify.CheckSpec.Dir` to
  the resolved `root`, so `Command` executes there (`exec.Cmd.Dir`), not in
  the MCP server process's own cwd.
- `review_diff` passes the resolved `root` as `review.Review`'s `dir`
  parameter, which threads it the same way into `review.Checks()`'
  `verify.Run` invocation *and* into the secret scan's `git diff`
  invocation (`git -C <root> diff ...`).
- `discover_repository` and `read_contract` already genuinely scanned
  whatever `root` named, since `discovery.Discover` and the
  `modulex.agent.yaml` read both take `root` as a real filesystem path.

So a caller pointing `root` at a checkout other than the server process's
own cwd gets results computed against `root`, as documented — this was not
always true (an earlier version of this server only used `root` for tool
detection while commands silently ran in the server's cwd; see
`verify.CheckSpec.Dir` and `review.Review`'s `dir` parameter for the
underlying mechanism this now relies on).

## Worked example

The server is stateless across calls — an agent chains tool calls itself,
passing results from one into the next:

1. `discover_repository{root: "."}` — read the module layout, available
   tools, and whether the tree is dirty.
2. `read_contract{root: "."}` — check for repository-specific rules and
   safe/mutating/destructive command classifications (or
   `inspect_repository{root: "."}` for discovery and the contract joined in
   one report).
   Before editing, `plan_change{root: ".", files: [...]}` records the
   affected modules, boundaries, approvals the change needs, and how to
   roll it back.
3. `recommend_verification{changed_files: ["verify/verify.go"]}` — get
   focused checks for what changed, plus the full gate list.
4. `run_verification{root: ".", checks: <plan.focused_checks>}` — run them.
5. `review_diff{root: ".", base_ref: "origin/main", head_ref: "HEAD"}` —
   check the diff for boundary/secret/compatibility/changelog issues.
6. `create_handoff{root: ".", agent_name: "claude", verification: <results from 4 and 5>}` —
   assemble a `provenance.Envelope` recording what ran and what it found.

## Running the server

```
cd tools/mcpserver && go build -o mcpserver ./cmd/mcpserver
```

The binary speaks MCP over stdio (`mcp.StdioTransport`) — a host like
Claude Code spawns it as a subprocess and communicates over its stdin/stdout,
the same way `tools/provenanceci`'s CLI is invoked from a CI step, except
`mcpserver` is long-running rather than one-shot.

## Related work

- [ADR-0032: Agent-First Development Experience](../adr/adr-0032-agent-first-development-experience.md)
- [`docs/planning/agent-verification-guide.md`](agent-verification-guide.md) —
  `verify.CheckSpec`/`Run`/`PlanFor`, which `run_verification`/`recommend_verification` wrap
- [`docs/planning/agent-diff-review-guide.md`](agent-diff-review-guide.md) —
  `review.Review`, which `review_diff` wraps
- [`docs/planning/agent-discovery-guide.md`](agent-discovery-guide.md) —
  `discovery.Repository`, which `discover_repository` wraps and every
  tool-gated call (`run_verification`, `review_diff`) relies on
- [`docs/planning/agent-repository-contract-guide.md`](agent-repository-contract-guide.md) —
  `modulex.agent.yaml`'s schema, which `read_contract` parses
- [`docs/planning/provenance-handoff-schema.md`](provenance-handoff-schema.md) —
  `provenance.Envelope`, which `create_handoff` assembles
- [Agent Approval Broker Guide](agent-approval-broker-guide.md) —
  `approval.Broker`/`FileStore`, which `run_verification`'s `approval_status` reads
- [Agent CLI Guide](agent-cli-guide.md) —
  `modulex agent approve`, the only way to write a grant this server can see
- [Agent Pointcuts Guide](agent-pointcuts-guide.md) — the session hooks that
  register this server with Claude Code (`.mcp.json`) and opencode
  (`opencode.json`) and enforce the same contract around every tool call
- Jira MOD-63/MOD-65/MOD-64/MOD-66: `verify`/`review`/`discovery`/`provenance`,
  the packages this server wraps
