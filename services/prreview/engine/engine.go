// Package engine adapts the modulex review engine for the hosted worker
// (ADR-0035 "The hosted App is a third thin adapter over the same engine";
// it adds delivery and tenancy, never new check logic).
//
// SECURITY BOUNDARY: unlike CI and the editor plugins — which run in the
// repository owner's own trust domain — the hosted worker reviews
// UNTRUSTED tenant checkouts inside the shared multi-tenant service. It
// therefore runs ONLY the engine's pure checks (review.ScanSecrets,
// review.CheckProtectedPaths), never a tenant-declared command:
// agentreview.Review would execute the checkout's own make targets via
// sh -c, handing every PR author arbitrary code execution next to the
// App's credentials. Declared-gate coverage for hosted tenants belongs in
// their own CI, where their code already runs.
package engine

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/review"
)

// Reviewer runs the deterministic review engine over a checkout.
type Reviewer interface {
	Review(ctx context.Context, dir, baseRef, headRef string) ([]provenance.VerificationResult, error)
}

// Modulex is the production Reviewer: the pure-check subset of the review
// engine (see the package comment for why declared commands never run
// here).
type Modulex struct{}

func (Modulex) Review(ctx context.Context, dir, baseRef, headRef string) ([]provenance.VerificationResult, error) {
	// The contract is read fail-CLOSED, matching the mcpserver and
	// agentcli adapters: a present-but-broken modulex.agent.yaml must
	// error, not silently disable protected-path enforcement.
	//
	// It is read from baseRef, not dir's checked-out head: dir is the
	// tenant PR under review, so a PR that both violates a protected path
	// and removes it from protected_paths (or deletes modulex.agent.yaml
	// outright) in the same change must not be able to make this check
	// pass by editing the policy that judges it. baseRef predates the PR.
	protectedPaths, err := review.LoadProtectedPathsAtRef(ctx, dir, baseRef)
	if err != nil {
		return nil, err
	}

	// ScanSecrets and CheckProtectedPaths are fully independent checks over
	// the same diff range — run them concurrently instead of back-to-back,
	// halving the wall-clock cost of this step on every hosted review.
	results := make([]provenance.VerificationResult, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		results[0] = review.ScanSecrets(ctx, dir, baseRef, headRef)
	})
	wg.Go(func() {
		results[1] = review.CheckProtectedPaths(ctx, dir, baseRef, headRef, protectedPaths)
	})
	wg.Wait()

	return results, nil
}

// Fetcher produces a local checkout of the PR to review and the diff text
// the AI layer summarizes.
type Fetcher interface {
	// Fetch clones owner/repo at headSHA (with baseRef available for the
	// diff as BaseRefName) into a fresh directory, authenticating with
	// token. The caller runs cleanup when done.
	Fetch(ctx context.Context, cloneURL, token, baseRef, headSHA string) (dir string, cleanup func(), err error)
	// Diff returns the unified diff between baseRef and headRef in dir.
	Diff(ctx context.Context, dir, baseRef, headRef string) (string, error)
}

// GitFetcher is the production Fetcher, shelling out to git. The token is
// passed via a one-shot Basic auth header, carried entirely through the
// subprocess's environment (GIT_CONFIG_COUNT/KEY/VALUE, git >= 2.31) rather
// than a "-c" command-line argument or the remote URL — never written to
// disk, never in argv (readable via `ps` or /proc/<pid>/cmdline by anything
// else in the same process namespace; env is readable only via
// /proc/<pid>/environ by the same user or root, a materially smaller
// exposure), and never in .git/config.
type GitFetcher struct{}

func (GitFetcher) Fetch(ctx context.Context, cloneURL, token, baseRef, headSHA string) (string, func(), error) {
	if err := validateFetchArgs(cloneURL, baseRef, headSHA); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "prreview-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	authHeader := "Authorization: Basic " +
		basicAuth("x-access-token", token)
	authEnv := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + cloneURL + ".extraheader",
		"GIT_CONFIG_VALUE_0=" + authHeader,
	}
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), authEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, redactToken(string(out), token))
		}
		return nil
	}
	// The diff base may be a branch name (first review) or the
	// last-reviewed commit SHA (incremental review, MOD-84); a SHA is
	// fetched directly, a branch via an explicit refspec — a combined
	// fetch would leave FETCH_HEAD ambiguous. Fetches are blobless
	// partial fetches (--filter=blob:none), NOT shallow: the review diffs
	// use the three-dot base...head form, which needs the merge base — a
	// shallow fetch drops it whenever the branch point is older than the
	// depth, silently disabling the secret and protected-path checks on
	// exactly the large, stale PRs that most need them. Blobless keeps
	// the full commit graph small; the changed-file blobs are then
	// materialized up front by an authenticated warm-up diff after
	// checkout, below, rather than left to fetch on demand while diffing.
	//
	// No task-supplied value is ever parsed as a git option: every fetch
	// ends option parsing with "--" and names what it fetches through a
	// "+src:dst" refspec (which cannot start with "-"), the remote is
	// added after "--", and checkout uses a fixed local ref name.
	baseSrc := "refs/heads/" + baseRef
	if isCommitSHA(baseRef) {
		baseSrc = baseRef
	}
	steps := [][]string{
		{"init", "--quiet"},
		{"remote", "add", "--", "origin", cloneURL},
		{"fetch", "--quiet", "--filter=blob:none", "--", "origin", "+" + headSHA + ":refs/heads/" + HeadRefName},
		{"fetch", "--quiet", "--filter=blob:none", "--", "origin", "+" + baseSrc + ":refs/heads/" + BaseRefName},
		{"checkout", "--quiet", HeadRefName},
	}
	for _, step := range steps {
		if err := run(step...); err != nil {
			cleanup()
			return "", nil, err
		}
	}

	// Warm the local object store over the exact range the review diffs.
	// The blobless fetches above defer file-content fetches to diff time,
	// but the secret and protected-path checks — and the AI diff — run
	// `git diff` from the review package with no token in their environment
	// (they are pure checks that take a dir, not a credential), so their
	// on-demand promisor fetches would fail with "could not read Username"
	// and report the checks as unavailable. Force the diff once here, while
	// this process still carries the auth header, so every changed blob is
	// already local and no later fetch is needed.
	//
	// This must use the exact same command review.ScanSecrets/
	// CheckProtectedPaths run (git diff --unified=0 --no-color
	// base...head) rather than a cheaper proxy like --stat: a diff variant
	// that can special-case renames, binaries, or size thresholds to avoid
	// reading full blob content could warm less than those checks actually
	// read, silently reopening the same gap this whole warm-up exists to
	// close. Running the identical invocation guarantees every blob the
	// real checks need is already local, by construction, regardless of
	// git version.
	//
	// It must also use BaseRefName specifically, matching what worker.go
	// passes to Reviewer.Review and Fetcher.Diff (see both call sites) —
	// warming any other range (e.g. "origin/"+baseRef) would materialize
	// the wrong blobs. This holds today because every Fetch call builds a
	// brand-new temp directory and creates BaseRefName fresh within it
	// (above), so there is no stale ref from a prior call to diverge from;
	// keep it that way if this function is ever changed to reuse a
	// directory across calls.
	warmUpArgs := []string{"diff", "--unified=0", "--no-color", BaseRefName + "...HEAD"}
	if err := run(warmUpArgs...); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("warming blobs for diff-time checks: %w", err)
	}

	return dir, cleanup, nil
}

// BaseRefName is the local ref GitFetcher creates for the PR's base, which
// the worker passes to the engine as the diff base.
const BaseRefName = "prreview-base"

// HeadRefName is the local branch Fetch checks out at the PR head SHA.
const HeadRefName = "prreview-head"

func basicAuth(user, token string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
}

// ErrUnsafeGitArg rejects a Fetch argument that git could read as an
// option instead of a value.
const ErrUnsafeGitArg apperrors.Error = "unsafe git argument"

// validateFetchArgs keeps task-supplied values out of git's option parsing:
// headSHA reaches `git fetch` and `git checkout` as a bare argument, so it
// must be a full commit SHA, and cloneURL and baseRef must not start with
// "-". The values come from HMAC-verified webhooks or IAM-authenticated
// tasks, so this is defense in depth rather than the only gate.
func validateFetchArgs(cloneURL, baseRef, headSHA string) error {
	switch {
	case !commitSHAPattern.MatchString(headSHA):
		return fmt.Errorf("%w: head SHA %q is not a full commit SHA", ErrUnsafeGitArg, headSHA)
	case !nonOptionPattern.MatchString(cloneURL):
		return fmt.Errorf("%w: clone URL %q", ErrUnsafeGitArg, cloneURL)
	case !nonOptionPattern.MatchString(baseRef):
		return fmt.Errorf("%w: base ref %q", ErrUnsafeGitArg, baseRef)
	}
	return nil
}

// Allow-list patterns for validateFetchArgs: a full lowercase hex SHA, and
// any non-empty value without whitespace or control characters that does
// not start with "-".
var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	nonOptionPattern = regexp.MustCompile(`^[^-\s\x00-\x1f][^\s\x00-\x1f]*$`)
)

func isCommitSHA(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for _, c := range ref {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Diff returns the unified diff the AI layer summarizes. Part of Fetcher so
// worker tests need no git.
func (GitFetcher) Diff(ctx context.Context, dir, baseRef, headRef string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "diff", baseRef+"..."+headRef)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git diff: %w", err)
	}
	return string(out), nil
}

func redactToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}
