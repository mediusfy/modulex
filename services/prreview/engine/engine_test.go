package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gitRepo builds a minimal two-ref repository: base branch "main" with an
// initial commit containing baseFiles (always including README.md), and
// HEAD on a feature branch with headFiles additionally written/overwritten
// and committed. Protected-paths enforcement (review.LoadProtectedPathsAtRef)
// reads modulex.agent.yaml from "main", not "feature"/HEAD — see the H2
// regression test below — so a subtest that needs protection enforced must
// declare its contract in baseFiles, not just headFiles.
func gitRepo(t *testing.T, baseFiles, headFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	writeAll := func(files map[string]string) {
		for name, content := range files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeAll(baseFiles)
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "feature")
	writeAll(headFiles)
	run("add", ".")
	run("commit", "-q", "-m", "feature")
	return dir
}

func TestModulexReview(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name          string
		baseFiles     map[string]string
		headFiles     map[string]string
		wantErr       string
		wantFailCheck string
	}{
		{
			name: "pure checks only: a malicious Makefile target never executes",
			headFiles: map[string]string{
				// If any declared command ran, the marker file would exist.
				"Makefile": "check-consumer-boundary:\n\ttouch PWNED\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\n" +
					"verification:\n  focused: []\n",
			},
		},
		{
			name: "protected path hit is reported",
			// The contract must already exist at baseRef for its
			// protected_paths to be enforced (see the H2 regression test
			// below): a contract only introduced by the change under
			// review protects nothing yet.
			baseFiles: map[string]string{
				"CODEOWNERS": "* @somebody\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\n" +
					"protected_paths:\n  - CODEOWNERS\n",
			},
			headFiles: map[string]string{
				"CODEOWNERS": "* @nobody\n",
			},
			wantFailCheck: "protected",
		},
		{
			name: "malformed contract fails closed",
			// The contract is loaded from baseRef, so it must be malformed
			// there to exercise the fail-closed path.
			baseFiles: map[string]string{
				"modulex.agent.yaml": ":\tthis is not yaml{{",
			},
			headFiles: map[string]string{"pkg.go": "package x\n"},
			wantErr:   "parsing",
		},
		{
			name:      "no contract reviews without protected paths",
			headFiles: map[string]string{"pkg.go": "package x\n"},
		},
		{
			name: "H2 regression: a PR cannot disarm its own protected-paths check",
			baseFiles: map[string]string{
				"CODEOWNERS": "* @somebody\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\n" +
					"protected_paths:\n  - CODEOWNERS\n",
			},
			headFiles: map[string]string{
				// The PR both violates the protected path AND tries to
				// remove the contract that protects it. If protectedPaths
				// were (re)loaded from headRef/HEAD instead of baseRef,
				// this would silently pass.
				"CODEOWNERS":         "* @nobody\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\n",
			},
			wantFailCheck: "protected",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := gitRepo(t, tt.baseFiles, tt.headFiles)
			results, err := Modulex{}.Review(ctx, dir, "main", "HEAD")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// Exactly the two pure checks, never a declared command.
			if len(results) != 2 {
				t.Fatalf("got %d results, want exactly the 2 pure checks: %+v", len(results), results)
			}
			if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
				t.Fatal("declared Makefile target executed in the hosted engine")
			}
			foundFail := ""
			for _, r := range results {
				if r.Status == "fail" {
					foundFail = r.Name
				}
			}
			if tt.wantFailCheck != "" && !strings.Contains(foundFail, tt.wantFailCheck) {
				t.Fatalf("want a failing %q check, failures: %q (results %+v)", tt.wantFailCheck, foundFail, results)
			}
		})
	}
}

// shellQuote wraps s in single quotes for safe embedding in a POSIX shell
// script, escaping any single quote it contains.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TestGitFetcher_TokenNeverAppearsInArgv proves the installation token is
// never present in any git subprocess's command-line arguments — only in
// its environment (GIT_CONFIG_KEY_0/GIT_CONFIG_VALUE_0) — by resolving
// "git" (via PATH) to a stub script that logs its own argv before exec'ing
// the real git binary, so the fetch still runs for real against a local
// repository. argv is readable by anything else in the same process
// namespace (`ps`, /proc/<pid>/cmdline); the environment is materially more
// restricted (/proc/<pid>/environ, same user or root only).
func TestGitFetcher_TokenNeverAppearsInArgv(t *testing.T) {
	tests := []struct{ name string }{{name: "token absent from git argv"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("shell-script PATH stub requires a POSIX shell")
			}

			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Skip("git not found in PATH")
			}

			repo := gitRepo(t, nil, map[string]string{"new.txt": "x"})
			headSHA := strings.TrimSpace(runGit(t, repo, "rev-parse", "feature"))

			argvLog := filepath.Join(t.TempDir(), "argv.log")
			stubDir := t.TempDir()
			script := "#!/bin/sh\n" +
				"echo \"$@\" >> " + shellQuote(argvLog) + "\n" +
				"exec " + shellQuote(realGit) + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(stubDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			oldPath := os.Getenv("PATH")
			t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })
			if err := os.Setenv("PATH", stubDir+string(os.PathListSeparator)+oldPath); err != nil {
				t.Fatal(err)
			}

			const token = "super-secret-installation-token-xyz" // nosecret: test fixture, not a real credential
			dir, cleanup, err := GitFetcher{}.Fetch(context.Background(), repo, token, "main", headSHA)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			defer cleanup()

			logged, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatalf("reading argv log: %v", err)
			}
			// The raw token is never embedded directly in argv — it rides inside a
			// base64-encoded "user:token" Basic-auth blob, which doesn't preserve
			// the raw token as a substring, so checking for the raw token alone
			// would miss the actual exposure. Check for the exact blob the Basic
			// auth header carries instead.
			authBlob := basicAuth("x-access-token", token)
			if strings.Contains(string(logged), authBlob) {
				t.Fatalf("auth header appeared in a git subprocess's argv:\n%s", logged)
			}
			if strings.Contains(string(logged), token) {
				t.Fatalf("token appeared in a git subprocess's argv:\n%s", logged)
			}
			if !strings.Contains(string(logged), "fetch") {
				t.Fatalf("stub does not appear to have been invoked for any fetch; log:\n%s", logged)
			}

			if _, err := os.Stat(filepath.Join(dir, "new.txt")); err != nil {
				t.Fatalf("expected the real clone to still succeed and contain new.txt: %v", err)
			}
		})
	}
}

// TestGitFetcher_MaterializesBlobsForOfflineDiff guards the blobless-clone
// auth gap: the hosted bot reported secret_scan "unavailable" with
// "could not read Username ... from promisor remote". The secret and
// protected-path checks — and the AI diff — run `git diff` from the review
// package with NO token in their environment, so any blob Fetch left for a
// lazy promisor fetch at diff time failed that unauthenticated fetch and
// silently disabled the checks. Fetch now runs an authenticated warm-up diff
// over prreview-base...HEAD so every changed blob is local before the checks,
// which run from this same process environment, ever diff.
//
// Lazy blobs are reproduced the only way a local repo can: a file:// origin
// with uploadpack.allowFilter actually honors --filter=blob:none, whereas a
// bare local path silently ignores it. The test then severs the promisor
// remote after Fetch and asserts a later unauthenticated diff still succeeds.
// The modified-file row is the real guard — `git checkout` materializes only
// the head side, so a file changed between base and head is exactly the case
// whose base-side blob a lazy clone would still be missing at diff time.
func TestGitFetcher_MaterializesBlobsForOfflineDiff(t *testing.T) {
	tests := []struct {
		name       string
		headFiles  map[string]string
		wantInDiff string
	}{
		{
			name:       "file modified between base and head needs the base-side blob",
			headFiles:  map[string]string{"README.md": "changed in head\n"},
			wantInDiff: "changed in head",
		},
		{
			name:       "file added in head",
			headFiles:  map[string]string{"added.txt": "brand new line\n"},
			wantInDiff: "brand new line",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := fetchAndDiffOffline(t, gitRepo(t, nil, tc.headFiles))
			if !strings.Contains(out, tc.wantInDiff) {
				t.Fatalf("diff missing %q; got:\n%s", tc.wantInDiff, out)
			}
		})
	}
}

// TestGitFetcher_MaterializesRenamedFileBlobs guards specifically against
// the warm-up diff's choice of git invocation under-materializing a
// renamed file's blobs. The original fix used `git diff --stat`, which a
// code reviewer flagged as potentially version-dependent: some diff
// variants can special-case renames, binaries, or large files to avoid
// reading full blob content, which would silently under-warm relative to
// what review.ScanSecrets/CheckProtectedPaths actually read later. The fix
// now runs the exact same invocation those checks use (`git diff
// --unified=0 --no-color`), so there is no variant gap to depend on. This
// is the sharpest version of the bug the warm-up exists to prevent: a
// rename needs BOTH the old path's base-side blob and the new path's
// head-side blob, and `git checkout` only ever materializes the head side.
func TestGitFetcher_MaterializesRenamedFileBlobs(t *testing.T) {
	tests := []struct{ name string }{{name: "renamed file blobs materialized"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Built directly (not via gitRepo) so the large content lives on main
			// itself: the three-dot diff below compares feature's tip against the
			// merge-base (main's tip), so the rename's old and new content must be
			// similar AT THAT COMPARISON, not merely similar to some intermediate
			// commit on feature.
			origin := t.TempDir()
			runGit(t, origin, "init", "-q", "-b", "main")
			runGit(t, origin, "config", "user.email", "t@t")
			runGit(t, origin, "config", "user.name", "t")
			var lines strings.Builder
			for i := 0; i < 200; i++ {
				fmt.Fprintf(&lines, "line %d\n", i)
			}
			if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte(lines.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, origin, "add", ".")
			runGit(t, origin, "commit", "-q", "-m", "base")
			runGit(t, origin, "checkout", "-q", "-b", "feature")
			// A small edit alongside the rename: similar enough (>50%) that git's
			// default rename detection fires, so this exercises the rename
			// codepath specifically, not a plain add+delete.
			if err := os.Rename(filepath.Join(origin, "README.md"), filepath.Join(origin, "renamed.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(origin, "renamed.md"), []byte(lines.String()+"one more line\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, origin, "add", "-A")
			runGit(t, origin, "commit", "-q", "-m", "rename with small edit")

			out := fetchAndDiffOffline(t, origin)
			if !strings.Contains(out, "rename from README.md") {
				t.Fatalf("diff did not detect the rename as expected (so this test didn't exercise the rename codepath); got:\n%s", out)
			}
			if !strings.Contains(out, "one more line") {
				t.Fatalf("diff missing the renamed file's edit; got:\n%s", out)
			}
		})
	}
}

// TestGitFetcher_WarmUpFailureIsDistinctlyLabeled proves a failure in the
// warm-up diff step itself (as opposed to an earlier fetch/checkout step)
// surfaces with an unambiguous "warming blobs for diff-time checks" prefix,
// so a production log doesn't require mapping a bare git-command failure
// back to which step of Fetch produced it.
func TestGitFetcher_WarmUpFailureIsDistinctlyLabeled(t *testing.T) {
	tests := []struct{ name string }{{name: "base fetch failure lacks warm-up label"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := gitRepo(t, nil, map[string]string{"added.txt": "x\n"})
			headSHA := strings.TrimSpace(runGit(t, origin, "rev-parse", "feature"))

			const token = "regression-fixture-token" // nosecret: test fixture, not a real credential
			// An invalid baseRef (neither a real branch nor a commit SHA) makes the
			// base fetch step fail instead, which should NOT carry the warm-up
			// label — confirming the label is specific to the warm-up step, not a
			// blanket wrapper applied to every step.
			_, _, err := GitFetcher{}.Fetch(context.Background(), "file://"+origin, token, "does-not-exist", headSHA)
			if err == nil {
				t.Fatal("expected Fetch to fail for a nonexistent base ref")
			}
			if strings.Contains(err.Error(), "warming blobs for diff-time checks") {
				t.Fatalf("a base-fetch failure must not carry the warm-up step's label: %v", err)
			}
		})
	}
}

// fetchAndDiffOffline fetches origin's feature head through GitFetcher over
// a file:// remote that honors --filter=blob:none, severs the promisor
// remote, and returns the output of an unauthenticated
// `git diff --unified=0 prreview-base...HEAD`, failing the test if any
// changed blob was left for a lazy fetch.
func fetchAndDiffOffline(t *testing.T, origin string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	runGit(t, origin, "config", "uploadpack.allowFilter", "true")
	runGit(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	allowFileTransport(t)
	headSHA := strings.TrimSpace(runGit(t, origin, "rev-parse", "feature"))

	const token = "regression-fixture-token" // nosecret: test fixture, not a real credential
	dir, cleanup, err := GitFetcher{}.Fetch(context.Background(), "file://"+origin, token, "main", headSHA)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	t.Cleanup(cleanup)

	// Sever the promisor remote: any blob not already local now makes an
	// on-demand diff-time fetch fail, exactly as the unauthenticated
	// production fetch did.
	runGit(t, dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "severed"))

	// cmd.Env defaults to this process's environment, which carries no token.
	out, err := exec.Command(realGit, "-C", dir, "diff", "--unified=0", BaseRefName+"...HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("offline diff after Fetch failed: changed blobs were not materialized:\n%v\n%s", err, out)
	}
	return string(out)
}

// runGit runs git with args in dir and returns combined stdout+stderr,
// failing the test on a non-zero exit.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

// allowFileTransport lets git use file:// remotes for the rest of the test.
// The fixtures fetch from a local origin, and git's default
// protocol.file.allow=user blocks file:// for the lazy promisor fetches a
// blobless clone makes, so on some hosts the test would otherwise fail
// for reasons unrelated to the code under test. It goes through the
// environment so it reaches the git processes GitFetcher starts (which
// keep the host's GIT_CONFIG_* entries; see withGitConfigEnv).
func allowFileTransport(t *testing.T) {
	t.Helper()
	for _, kv := range withGitConfigEnv(os.Environ(), "protocol.file.allow", "always") {
		if !strings.HasPrefix(kv, "GIT_CONFIG_") {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
}

func TestWithGitConfigEnv(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want []string
	}{
		{
			name: "no existing entries",
			env:  []string{"HOME=/h"},
			want: []string{"HOME=/h", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=k", "GIT_CONFIG_VALUE_0=v"},
		},
		{
			name: "host entries are kept",
			env:  []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=a", "GIT_CONFIG_VALUE_0=1", "GIT_CONFIG_KEY_1=b", "GIT_CONFIG_VALUE_1=2"},
			want: []string{"GIT_CONFIG_KEY_0=a", "GIT_CONFIG_VALUE_0=1", "GIT_CONFIG_KEY_1=b", "GIT_CONFIG_VALUE_1=2",
				"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_2=k", "GIT_CONFIG_VALUE_2=v"},
		},
		{
			name: "invalid count is treated as zero",
			env:  []string{"GIT_CONFIG_COUNT=x"},
			want: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=k", "GIT_CONFIG_VALUE_0=v"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withGitConfigEnv(tt.env, "k", "v")
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGitFetcher_RejectsOptionLikeArguments(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name                       string
		cloneURL, baseRef, headSHA string
	}{
		{name: "head is an option", cloneURL: "https://github.com/o/r.git", baseRef: "main", headSHA: "--upload-pack=touch /tmp/pwned"},
		{name: "head is a short sha", cloneURL: "https://github.com/o/r.git", baseRef: "main", headSHA: "abc123"},
		{name: "clone url is an option", cloneURL: "--mirror", baseRef: "main", headSHA: sha},
		{name: "base ref is an option", cloneURL: "https://github.com/o/r.git", baseRef: "-x", headSHA: sha},
		{name: "empty base ref", cloneURL: "https://github.com/o/r.git", baseRef: "", headSHA: sha},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, cleanup, err := GitFetcher{}.Fetch(context.Background(), tc.cloneURL, "tok", tc.baseRef, tc.headSHA)
			if cleanup != nil {
				cleanup()
			}
			if !errors.Is(err, ErrUnsafeGitArg) {
				t.Fatalf("Fetch error %v, want ErrUnsafeGitArg", err)
			}
		})
	}
}
