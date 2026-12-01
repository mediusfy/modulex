# PR reviews for your repository (modulex + Badger)

Status: living guide — 2026-11-29. Audience: teams that use modulex in their
own repositories and want automated pull-request review.

There are two independent layers. Adopt either or both:

| Layer | What it does | Where it runs | Secrets needed |
|---|---|---|---|
| **Deterministic engine** (modulex) | Runs your repo's declared checks (boundaries, protected paths, secrets scan, changelog, your `make` targets) against the PR diff and posts a provenance envelope | Your CI, from the PR head — same trust model as the rest of CI | None |
| **AI commentary** (Badger PR Review) | An injection-hardened LLM crew reviews the diff and posts one atomic review (blockers/suggestions) to the PR | Badger's infrastructure; PR content is read as inert text, never executed | One Badger org service token (YAML path) or none (GitHub App path) |

The engine is precise but only knows the rules you declare; the AI layer
reads intent and catches what rules cannot express. They do not overlap:
modulex never calls the AI pipeline, and the AI pipeline never runs your
code (ADR-0035, 2026-08-21 addendum).

## 1. Deterministic engine (no secrets, works on fork PRs)

Copy the `engine` job from modulex's own
[`.github/workflows/pr-review.yml`](https://github.com/mediusfy/modulex/blob/main/.github/workflows/pr-review.yml)
into your repository and adjust:

1. Declare your repository contract in `modulex.agent.yaml` (projects,
   boundaries, protected paths, verification commands). See the
   [agent repository contract guide](agent-repository-contract-guide.md).
2. The job builds the CLI from a modulex checkout and runs
   `modulex agent handoff -base origin/<base> -head HEAD`. It executes YOUR
   repo's `make` targets from the PR head — exactly what your CI already
   does, so it needs no secrets and holds a read-only token.
3. Pin the modulex checkout to a release tag or commit SHA; bump
   deliberately.

GitLab/Azure equivalents follow the same shape (build the CLI, run
`agent handoff`); the engine is host-agnostic.

## 2. AI commentary (Badger PR Review)

**Zero-YAML path (GitHub):** install the **Badger PR Review** GitHub App on
your org/repo and connect it in Badger. Reviews arrive automatically on
every PR — comment-only by default, blocking merge-gate mode is a per-repo
opt-in once you trust the reviewer.

**YAML path (GitHub, GitLab, Azure DevOps):** for teams that want the review
inside a pipeline they control, copy the thin template for your host from
[`mediusfy/badger-pr-review`](https://github.com/mediusfy/badger-pr-review)
and store one secret — a Badger org service token with the `reviews:submit`
scope. The template makes a single HTTPS call
(`POST /api/v1/reviews/trigger`); Badger fetches the diff with a short-lived
per-run credential and posts the review to the PR. You hold no LLM keys and
no git-host PATs.

Pick one trigger path per repo (App *or* YAML) to avoid double reviews; the
YAML path works with automatic reviews turned off.

Reviews are metered in credits (one per run); new orgs get a signup grant
and a monthly free tier. Results are also readable via
`GET /api/v1/reviews` with a `reviews:read` token.

## What this guide does not cover

- Running the AI crew yourself: the pipeline (`mediusfy/pr_pipeline`) is
  private by design (ADR-0035 addendum); Badger is the only broker.
- Editor integrations (VS Code / IntelliJ): tracked separately in
  pr_pipeline's ADR-0002 Decision 3.
