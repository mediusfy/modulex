package worker

import (
	"context"

	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/services/prreview/ai"
	"github.com/mediusfy/modulex/services/prreview/store"
	"github.com/mediusfy/modulex/services/prreview/tenants"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

// The interfaces below are the worker's view of its dependencies. They are
// declared here, at the point of use, rather than beside their
// implementations, so each one names only the methods the worker calls and
// the implementing packages (store, queue, githubauth, engine, ai, tenants)
// stay free of abstractions they do not themselves consume.

// JobStore persists Job documents with a serializable read-modify-write
// primitive; implementations run mutate inside their transaction.
// store.Memory, store.Firestore and store.Postgres satisfy it.
type JobStore interface {
	// Mutate reads the job (zero value if absent), applies mutate, and
	// writes the result atomically. It returns the mutated job.
	Mutate(ctx context.Context, key store.JobKey, mutate func(store.Job) store.Job) (store.Job, error)
	// Get reads the job document (zero value if absent).
	Get(ctx context.Context, key store.JobKey) (store.Job, error)
}

// Ledger aggregates usage per installation (MOD-87).
type Ledger interface {
	// Add records a completed review's usage for an installation.
	Add(ctx context.Context, installationID, reviews, tokens int64) error
	// Total returns the installation's aggregate usage.
	Total(ctx context.Context, installationID int64) (store.Usage, error)
}

// Enqueuer enqueues the follow-up review when the PR's head moved while a
// review was running. queue.CloudTasks and queue.NATS satisfy it.
type Enqueuer interface {
	Enqueue(ctx context.Context, req webhook.ReviewRequest) error
}

// TokenMinter mints a short-lived installation-scoped access token. No job
// ever holds a token for any other installation. githubauth.AppAuth is the
// production implementation.
type TokenMinter interface {
	InstallationToken(ctx context.Context, installationID int64, owner, repo string) (string, error)
}

// Commenter posts or updates the App's single review comment on a PR
// (ADR-0035 "update its existing PR comment instead of posting a duplicate").
type Commenter interface {
	// CreateComment posts a new issue comment and returns its ID.
	CreateComment(ctx context.Context, token, owner, repo string, prNumber int, body string) (int64, error)
	// UpdateComment replaces an existing comment's body.
	UpdateComment(ctx context.Context, token, owner, repo string, commentID int64, body string) error
}

// CommentFinder is optionally implemented by a Commenter that can locate an
// existing App-owned comment containing marker on a PR, so ensureComment can
// recover its ID after a crash before persistence instead of posting a
// duplicate.
type CommentFinder interface {
	FindComment(ctx context.Context, token, owner, repo string, prNumber int, marker string) (int64, error)
}

// PRReader resolves a PR's current head SHA — the authoritative ordering
// source the lease state machine lacks (Cloud Tasks deliveries are
// unordered, so the worker re-anchors its target on GitHub's answer).
type PRReader interface {
	PRHead(ctx context.Context, token, owner, repo string, prNumber int) (string, error)
}

// Fetcher produces a local checkout of the PR to review and the diff text
// the AI layer summarizes. engine.GitFetcher is the production
// implementation.
type Fetcher interface {
	// Fetch clones owner/repo at headSHA (with baseRef available for the
	// diff as BaseRefName) into a fresh directory, authenticating with
	// token. The caller runs cleanup when done.
	Fetch(ctx context.Context, cloneURL, token, baseRef, headSHA string) (dir string, cleanup func(), err error)
	// Diff returns the unified diff between baseRef and headRef in dir.
	Diff(ctx context.Context, dir, baseRef, headRef string) (string, error)
}

// Reviewer runs the deterministic review engine over a checkout.
// engine.Modulex is the production implementation.
type Reviewer interface {
	Review(ctx context.Context, dir, baseRef, headRef string) ([]provenance.VerificationResult, error)
}

// Commentary produces the optional AI-review section of the PR comment.
// ai.Dispatch is the production implementation.
type Commentary interface {
	// Comment drafts commentary over the engine's results for one PR. It
	// returns the text and the model token usage the ledger records
	// (MOD-87). A Config with no provider configured returns empty text
	// and no error.
	Comment(ctx context.Context, cfg ai.Config, results []provenance.VerificationResult, diff string) (text string, tokens int64, err error)
}

// TenantResolver looks up an installation's AI configuration.
// tenants.SecretManager is the production implementation.
type TenantResolver interface {
	AIConfig(ctx context.Context, installationID int64) (tenants.AIConfig, error)
}
