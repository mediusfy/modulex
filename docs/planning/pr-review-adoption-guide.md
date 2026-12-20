# PR reviews for your repository (modulex + CodingWithOneCloud PR Pipeline)

Status: living guide — 2026-12-20. Audience: teams that use modulex in their
own repositories and want automated pull-request review with first-class
**CodingWithOneCloud PR Pipeline** integration.

There are two complementary layers. Adopt either or both:

| Layer | What it does | Where it runs | Secrets needed |
|---|---|---|---|
| **Deterministic engine** (modulex) | Runs your repo's declared checks (boundaries, protected paths, secrets scan, changelog, your `make` targets) against the PR diff and posts a provenance envelope | Your CI, from the PR head — same trust model as the rest of CI | None |
| **CodingWithOneCloud PR Pipeline** | Multi-agent AI review (architecture, security, logic, tests) that reads the diff and posts structured findings and summaries to the PR | Organization reusable workflow (`pull_request_target` on GitHub) or GitHub App integration | Organization runner/app secrets (never exposed to `pull_request` fork heads) |

The deterministic engine is exact and enforces the rules declared in
`modulex.agent.yaml`; the **CodingWithOneCloud PR Pipeline** reads intent,
catches cross-file design or security issues rules cannot express, and
consumes the repository's modulex contract without executing untrusted PR code.

## 1. Deterministic engine (no secrets, works on fork PRs)

Copy the `engine` job from modulex's own
[`.github/workflows/pr-review.yml`](https://github.com/mediusfy/modulex/blob/main/.github/workflows/pr-review.yml)
into your repository and adjust:

1. Declare your repository contract in `modulex.agent.yaml` (projects,
   boundaries, protected paths, verification commands). See the
   [agent repository contract guide](agent-repository-contract-guide.md).
2. The job builds the CLI from a modulex checkout and runs
   `modulex agent handoff -base origin/<base> -head HEAD`. It executes your
   repo's `make` targets from the PR head — exactly what your CI already
   does, so it needs no secrets and holds a read-only token.
3. Pin the modulex checkout to a release tag or commit SHA; bump
   deliberately.

GitLab/Azure equivalents follow the same shape (build the CLI, run
`agent handoff`); the engine is host-agnostic.

## 2. CodingWithOneCloud PR Pipeline (first-class AI review integration)

**Reusable workflow path (recommended for GitHub):** copy
[`.github/workflows/pr-pipeline.yml`](https://github.com/mediusfy/modulex/blob/main/.github/workflows/pr-pipeline.yml)
into your repository. Key security and integration considerations:

- **Trigger with `pull_request_target`, never `pull_request`, when passing
  secrets:** GitHub executes `pull_request_target` from the trusted default
  branch (`main`), so a PR author cannot alter the caller workflow to
  exfiltrate organization credentials.
- **Gate out drafts and forks:** keep the job-level guard
  `!github.event.pull_request.draft && github.event.pull_request.head.repo.full_name == github.repository`
  so untrusted fork PRs never reach secret-bearing jobs.
- **Least-privilege token:** declare `permissions: contents: read` at the top
  level; review comments are written via the scoped GitHub App installation
  token rather than broadening `GITHUB_TOKEN`.
- **Full-SHA pinning & concurrency:** pin the reusable workflow to a full
  40-character commit SHA and set a per-PR `concurrency` group with
  `cancel-in-progress: true` so rapid pushes supersede stale runs.
- **Contract-aware reviews:** keep `modulex.agent.yaml` and `AGENTS.md`
  current so the CodingWithOneCloud PR Pipeline can align its review with your
  declared module boundaries, protected paths, and verification commands.

**GitHub App path:** install the **CodingWithOneCloud PR Pipeline** GitHub
App on your repository for comment-only reviews by default, with optional
merge-gate enforcement once calibrated.
