package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mediusfy/modulex/provenance"
)

// TestChangedFiles covers single- and multi-file diffs as rows of the same
// setup-base/edit/diff shape.
func TestChangedFiles(t *testing.T) {
	tests := []struct {
		name string
		edit func(t *testing.T, root string)
		want []string
	}{
		{
			name: "single file changed",
			edit: func(t *testing.T, root string) {
				writeFile(t, root, "a.go", "package a\n\nfunc F() {}\n")
				runGit(t, root, "commit", "--quiet", "-am", "change a")
			},
			want: []string{"a.go"},
		},
		{
			name: "multiple files changed",
			edit: func(t *testing.T, root string) {
				writeFile(t, root, "a.go", "package a\n\nfunc F() {}\n")
				writeFile(t, root, "b.go", "package b\n\nfunc G() {}\n")
				runGit(t, root, "commit", "--quiet", "-am", "change a and b")
			},
			want: []string{"a.go", "b.go"},
		},
		{
			// Rename detection is disabled, so a rename reports both the
			// old and the new path. Were it enabled, only "c.go" would
			// appear and CheckProtectedPaths could not see that a.go was
			// touched at all (#182).
			name: "rename reports both the old and the new path",
			edit: func(t *testing.T, root string) {
				runGit(t, root, "mv", "a.go", "c.go")
				runGit(t, root, "commit", "--quiet", "-am", "rename a to c")
			},
			want: []string{"a.go", "c.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)

			writeFile(t, root, "a.go", "package a\n")
			writeFile(t, root, "b.go", "package b\n")
			runGit(t, root, "add", "a.go", "b.go")
			runGit(t, root, "commit", "--quiet", "-m", "base")
			runGit(t, root, "branch", "base")

			tt.edit(t, root)

			got, err := ChangedFiles(context.Background(), root, "base", "HEAD")
			if err != nil {
				t.Fatalf("ChangedFiles() error = %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("ChangedFiles() = %v, want %v", got, tt.want)
			}
			for i, f := range tt.want {
				if got[i] != f {
					t.Errorf("ChangedFiles()[%d] = %q, want %q", i, got[i], f)
				}
			}
		})
	}
}

func TestChangedFiles_BadRefReturnsError(t *testing.T) {
	tests := []struct {
		name    string
		baseRef string
	}{
		{name: "nonexistent ref", baseRef: "this-ref-does-not-exist"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)

			if _, err := ChangedFiles(context.Background(), root, tt.baseRef, "HEAD"); err == nil {
				t.Fatal("ChangedFiles() error = nil, want an error for a nonexistent ref")
			}
		})
	}
}

// goModRetractOpenComment is a go.mod whose retract block's opening line
// carries a trailing comment — retractLineRanges must record the whole
// block, not just the opening line.
const goModRetractOpenComment = "module example.com/app\n\nretract ( // pre-1.0 releases had a critical bug\n\tv0.9.0\n)\n"

// changelogFixtureBase has a preamble, an "## [Unreleased]" section, and
// one already-released version section.
const changelogFixtureBase = `# Changelog

## [Unreleased]

### Added

- initial entry

## [1.0.0] - 2026-01-01

### Added

- first release
`

// TestCheckProtectedPaths_SingleFileScenarios covers plain file/glob
// matching, an unrelated change, no protectedPaths declared, and the
// CHANGELOG.md/go.mod exceptions — table-driven since every case shares the
// same repo-setup shape.
type singleFileCase struct {
	name           string
	file           string
	initial        string
	updated        string
	protectedPaths []string
	wantStatus     provenance.Status
	wantMessageHas string
}

func runSingleFileCases(t *testing.T, tests []singleFileCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)
			writeFile(t, root, tt.file, tt.initial)
			runGit(t, root, "add", tt.file)
			runGit(t, root, "commit", "--quiet", "-m", "base")
			runGit(t, root, "branch", "base")

			writeFile(t, root, tt.file, tt.updated)
			runGit(t, root, "commit", "--quiet", "-am", "update "+tt.file)

			result := CheckProtectedPaths(context.Background(), root, "base", "HEAD", tt.protectedPaths)
			assertProtectedPathResult(t, result, tt.wantStatus, tt.wantMessageHas)
		})
	}
}

func assertProtectedPathResult(t *testing.T, result provenance.VerificationResult, wantStatus provenance.Status, wantMessageHas string) {
	t.Helper()
	if result.Status != wantStatus {
		t.Fatalf("Status = %q, want %q; Message: %s", result.Status, wantStatus, result.Message)
	}
	if wantMessageHas != "" && !strings.Contains(result.Message, wantMessageHas) {
		t.Errorf("Message = %q, want it to contain %q", result.Message, wantMessageHas)
	}
}

func TestCheckProtectedPaths_Globs(t *testing.T) {
	runSingleFileCases(t, []singleFileCase{
		{
			name:           "exact match on a file with no exception fails",
			file:           "SECURITY.md",
			initial:        "# Security\n",
			updated:        "# Security\n\nReport issues privately.\n",
			protectedPaths: []string{"SECURITY.md"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: "SECURITY.md",
		},
		{
			name:           "glob match fails",
			file:           ".github/workflows/ci.yml",
			initial:        "name: ci\n",
			updated:        "name: ci\non: push\n",
			protectedPaths: []string{".github/workflows/*.yml"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "single-segment glob does not reach a nested file",
			file:           ".github/workflows/sub/ci.yml",
			initial:        "name: ci\n",
			updated:        "name: ci\non: push\n",
			protectedPaths: []string{".github/workflows/*.yml"},
			wantStatus:     provenance.StatusPass,
		},
		{
			name:           "** glob matches a file nested arbitrarily deep",
			file:           "docs/a/b/notes.md",
			initial:        "# notes\n",
			updated:        "# notes\n\nmore\n",
			protectedPaths: []string{"docs/**/*.md"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "** glob also matches directly under the root",
			file:           "docs/notes.md",
			initial:        "# notes\n",
			updated:        "# notes\n\nmore\n",
			protectedPaths: []string{"docs/**/*.md"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "unrelated change passes",
			file:           "app.go",
			initial:        "package app\n",
			updated:        "package app\n\nfunc Hello() {}\n",
			protectedPaths: []string{"go.mod", ".github/workflows/*.yml"},
			wantStatus:     provenance.StatusPass,
		},
		{
			name:           "no protected paths declared passes trivially",
			file:           "go.mod",
			initial:        "module example.com/app\n",
			updated:        "module example.com/app\n\nrequire nothing v0.0.0\n",
			protectedPaths: nil,
			wantStatus:     provenance.StatusPass,
		},
	})
}

func TestCheckProtectedPaths_Changelog(t *testing.T) {
	runSingleFileCases(t, []singleFileCase{
		{
			name:    "changelog addition within Unreleased passes",
			file:    "CHANGELOG.md",
			initial: changelogFixtureBase,
			updated: strings.Replace(changelogFixtureBase, "- initial entry\n",
				"- initial entry\n- a new entry, added like the check-changelog gate requires\n", 1),
			protectedPaths: []string{"CHANGELOG.md"},
			wantStatus:     provenance.StatusPass,
		},
		{
			name:           "changelog edit outside Unreleased fails",
			file:           "CHANGELOG.md",
			initial:        changelogFixtureBase,
			updated:        strings.Replace(changelogFixtureBase, "- first release\n", "- first release, rewritten\n", 1),
			protectedPaths: []string{"CHANGELOG.md"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:    "changelog release cut fails",
			file:    "CHANGELOG.md",
			initial: changelogFixtureBase,
			updated: strings.Replace(changelogFixtureBase, "## [Unreleased]\n",
				"## [Unreleased]\n\n## [1.1.0] - 2026-02-01\n", 1),
			protectedPaths: []string{"CHANGELOG.md"},
			wantStatus:     provenance.StatusFail,
		},
	})
}

func TestCheckProtectedPaths_GoMod(t *testing.T) {
	runSingleFileCases(t, []singleFileCase{
		{
			name:           "go.mod retract edit fails",
			file:           "go.mod",
			initial:        "module example.com/app\n\nretract v0.1.0\n",
			updated:        "module example.com/app\n\nretract v0.1.0\nretract v0.2.0\n",
			protectedPaths: []string{"go.mod"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "go.mod require edit passes",
			file:           "go.mod",
			initial:        "module example.com/app\n\nretract v0.1.0\n",
			updated:        "module example.com/app\n\nrequire example.com/dep v1.2.3\n\nretract v0.1.0\n",
			protectedPaths: []string{"go.mod"},
			wantStatus:     provenance.StatusPass,
		},
		{
			name:           "go.mod retract block edit fails even when the closing paren has a trailing comment",
			file:           "go.mod",
			initial:        "module example.com/app\n\nretract (\n\tv0.9.0\n) // pre-1.0 releases had a critical bug\n",
			updated:        "module example.com/app\n\nretract (\n\tv0.9.0\n\tv0.9.1\n) // pre-1.0 releases had a critical bug\n",
			protectedPaths: []string{"go.mod"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "go.mod retract block edit fails even when the opening paren has a trailing comment",
			file:           "go.mod",
			initial:        goModRetractOpenComment,
			updated:        strings.Replace(goModRetractOpenComment, "\tv0.9.0\n", "\tv0.9.0\n\tv0.9.1\n", 1),
			protectedPaths: []string{"go.mod"},
			wantStatus:     provenance.StatusFail,
		},
		{
			name:           "go.mod tab-separated retract addition fails",
			file:           "go.mod",
			initial:        "module example.com/app\n",
			updated:        "module example.com/app\n\nretract\tv0.1.0\n",
			protectedPaths: []string{"go.mod"},
			wantStatus:     provenance.StatusFail,
		},
	})
}

func TestCheckProtectedPaths_InvalidGlobs(t *testing.T) {
	runSingleFileCases(t, []singleFileCase{
		{
			name:           "invalid glob pattern fails naming the pattern even when no protected file changed",
			file:           "app.go",
			initial:        "package app\n",
			updated:        "package app\n\nfunc Hello() {}\n",
			protectedPaths: []string{".github/workflows/[.yml"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: `.github/workflows/[.yml`,
		},
		{
			name:           "valid patterns are still enforced alongside an invalid one",
			file:           "SECURITY.md",
			initial:        "# Security\n",
			updated:        "# Security\n\nReport issues privately.\n",
			protectedPaths: []string{"[", "SECURITY.md"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: `SECURITY.md matches protected path "SECURITY.md"`,
		},
	})
}

// securityFixtureBase is long enough that a one-line edit leaves git's
// default rename detection well above its similarity threshold, so a
// rename-plus-edit of this file is exactly the case that used to slip past
// CheckProtectedPaths unseen.
const securityFixtureBase = `# Security Policy

## Supported versions

Only the latest minor release receives fixes.

## Reporting a vulnerability

Mail security@example.com; do not open a public issue.
We acknowledge within three working days.
`

// TestCheckProtectedPaths_RenameScenarios covers the rename bypass (#182):
// under git's default rename detection a `git diff --name-only` names only a
// renamed file's new path, so moving a protected file to an unprotected path
// — editing its contents in the same commit — hid the protected path from
// the check entirely. ChangedFiles disables rename detection, so a rename is
// reported as a delete plus an add and both sides are matched against
// protectedPaths.
func TestCheckProtectedPaths_RenameScenarios(t *testing.T) {
	tests := []struct {
		name string
		// baseExtra, when set, is an unrelated file committed at base so
		// that to's parent directory already exists for `git mv`.
		baseExtra string
		from      string
		to        string
		initial   string
		// updated, when set, is written to to after the rename, modelling a
		// rename and an edit in the same commit.
		updated        string
		protectedPaths []string
		wantStatus     provenance.Status
		wantMessageHas string
	}{
		{
			name:      "protected file renamed to an unprotected path and edited fails",
			baseExtra: "docs/index.md",
			from:      "SECURITY.md",
			to:        "docs/SEC.md",
			initial:   securityFixtureBase,
			updated: strings.Replace(securityFixtureBase, "Mail security@example.com",
				"Mail someone-else@example.com", 1),
			protectedPaths: []string{"SECURITY.md"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: `SECURITY.md matches protected path "SECURITY.md"`,
		},
		{
			name:           "protected file renamed to an unprotected path without an edit fails",
			baseExtra:      "docs/index.md",
			from:           "SECURITY.md",
			to:             "docs/SEC.md",
			initial:        securityFixtureBase,
			protectedPaths: []string{"SECURITY.md"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: `SECURITY.md matches protected path "SECURITY.md"`,
		},
		{
			name:           "unprotected file renamed onto a protected path fails",
			baseExtra:      ".github/workflows/existing.yml",
			from:           "notes.md",
			to:             ".github/workflows/ci.yml",
			initial:        "# notes\n",
			updated:        "name: ci\non: push\n",
			protectedPaths: []string{".github/workflows/*.yml"},
			wantStatus:     provenance.StatusFail,
			wantMessageHas: `.github/workflows/ci.yml matches protected path ".github/workflows/*.yml"`,
		},
		{
			name:           "rename between two unprotected paths passes",
			baseExtra:      "docs/index.md",
			from:           "notes.md",
			to:             "docs/notes.md",
			initial:        "# notes\n",
			updated:        "# notes\n\nmore\n",
			protectedPaths: []string{"SECURITY.md", ".github/workflows/*.yml"},
			wantStatus:     provenance.StatusPass,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)
			writeFile(t, root, tt.from, tt.initial)
			writeFile(t, root, tt.baseExtra, "# placeholder\n")
			runGit(t, root, "add", tt.from, tt.baseExtra)
			runGit(t, root, "commit", "--quiet", "-m", "base")
			runGit(t, root, "branch", "base")

			runGit(t, root, "mv", tt.from, tt.to)
			if tt.updated != "" {
				writeFile(t, root, tt.to, tt.updated)
			}
			runGit(t, root, "commit", "--quiet", "-am", "rename "+tt.from+" to "+tt.to)

			result := CheckProtectedPaths(context.Background(), root, "base", "HEAD", tt.protectedPaths)

			if result.Status != tt.wantStatus {
				t.Fatalf("Status = %q, want %q; Message: %s", result.Status, tt.wantStatus, result.Message)
			}
			if tt.wantMessageHas != "" && !strings.Contains(result.Message, tt.wantMessageHas) {
				t.Errorf("Message = %q, want it to contain %q", result.Message, tt.wantMessageHas)
			}
		})
	}
}

func TestCheckProtectedPaths_BadRefReturnsUnavailable(t *testing.T) {
	tests := []struct {
		name      string
		baseRef   string
		protected []string
	}{
		{name: "nonexistent ref", baseRef: "this-ref-does-not-exist", protected: []string{"go.mod"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)

			result := CheckProtectedPaths(context.Background(), root, tt.baseRef, "HEAD", tt.protected)

			if result.Status != "unavailable" {
				t.Fatalf("Status = %q, want unavailable", result.Status)
			}
			if result.Reason == "" {
				t.Error("Reason is empty, want an explanation naming the failed diff computation")
			}
		})
	}
}

// TestCheckProtectedPaths_BadRefStillReportsInvalidGlob: a diff failure
// must not swallow the malformed-glob diagnostic — broken git state and a
// broken contract can coincide, and the unavailable Reason has to surface
// both.
func TestCheckProtectedPaths_BadRefStillReportsInvalidGlob(t *testing.T) {
	tests := []struct {
		name      string
		baseRef   string
		protected []string
		wantInMsg string
	}{
		{
			name:      "nonexistent ref with malformed glob",
			baseRef:   "this-ref-does-not-exist",
			protected: []string{"go.mod["},
			wantInMsg: `"go.mod["`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)

			result := CheckProtectedPaths(context.Background(), root, tt.baseRef, "HEAD", tt.protected)

			if result.Status != "unavailable" {
				t.Fatalf("Status = %q, want unavailable", result.Status)
			}
			if !strings.Contains(result.Reason, tt.wantInMsg) {
				t.Errorf("Reason = %q, want it to name the invalid glob pattern alongside the diff failure", result.Reason)
			}
		})
	}
}

// TestMatchProtectedPath pins matchProtectedPath's "**" semantics directly
// — CheckProtectedPaths' integration-level table exercises only a few
// patterns per scenario, not the zero-segment, trailing, and malformed
// "**" edge cases that are easy to get wrong. These rows are also the
// compatibility contract for the matcher swap in #181: they passed against
// the hand-rolled segment recursion and must keep passing against
// doublestar.
func TestMatchProtectedPath(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
		want    bool
		wantErr bool
	}{
		{name: "bare ** matches everything", pattern: "**", path: "a/b/c.go", want: true},
		{name: "bare ** matches a single segment", pattern: "**", path: "a.go", want: true},
		{name: "leading ** matches zero segments", pattern: "**/a.go", path: "a.go", want: true},
		{name: "leading ** matches one segment", pattern: "**/a.go", path: "x/a.go", want: true},
		{name: "leading ** matches multiple segments", pattern: "**/a.go", path: "x/y/a.go", want: true},
		{name: "trailing ** matches zero segments", pattern: "docs/**", path: "docs", want: true},
		{name: "trailing ** matches one segment", pattern: "docs/**", path: "docs/a.md", want: true},
		{name: "trailing ** matches multiple segments", pattern: "docs/**", path: "docs/a/b.md", want: true},
		{name: "mid ** matches zero segments between literals", pattern: "docs/**/a.md", path: "docs/a.md", want: true},
		{name: "mid ** matches multiple segments between literals", pattern: "docs/**/a.md", path: "docs/x/y/a.md", want: true},
		{name: "mid ** does not match a different leaf", pattern: "docs/**/a.md", path: "docs/x/b.md", want: false},
		{name: "non-** segment still requires an exact path", pattern: "go.mod", path: "go.sum", want: false},
		{name: "empty pattern only matches empty path", pattern: "", path: "", want: true},
		{name: "empty pattern does not match a non-empty path", pattern: "", path: "a", want: false},
		{name: "malformed segment mid-pattern reports path.ErrBadPattern", pattern: "docs/[/a.md", path: "docs/x/a.md", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchProtectedPath(tt.pattern, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("matchProtectedPath(%q, %q) error = nil, want an error", tt.pattern, tt.path)
				}
				return
			}
			if err != nil {
				t.Fatalf("matchProtectedPath(%q, %q) unexpected error: %v", tt.pattern, tt.path, err)
			}
			if got != tt.want {
				t.Errorf("matchProtectedPath(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
}

// expiredErrOnlyContext reports an expired deadline through Err() while
// leaving Done() un-closed. That isolates the ctx.Err() check inside
// CheckProtectedPaths' per-file scan loop: with an ordinarily cancelled
// ctx, exec.CommandContext would kill `git diff` first and the result
// would be StatusUnavailable for the diff failure instead, proving nothing
// about the scan loop. Here the diff runs to completion and the loop is
// the only thing that can observe the expiry.
type expiredErrOnlyContext struct{ context.Context }

func (expiredErrOnlyContext) Done() <-chan struct{} { return nil }

func (expiredErrOnlyContext) Err() error { return context.DeadlineExceeded }

// TestCheckProtectedPaths_ExpiredContextReportsUnavailable pins the
// fail-closed half of #181. Bounding the matcher stops a single pattern
// from hanging forever, but a review worker can still run out of deadline
// part-way through a large diff. When that happens the check must report
// StatusUnavailable, never StatusPass: a scan that examined 0 of N changed
// files has not cleared the protected-paths gate, and recording it as a
// pass would let a change to a protected path through on a timeout.
func TestCheckProtectedPaths_ExpiredContextReportsUnavailable(t *testing.T) {
	tests := []struct {
		name       string
		protected  []string
		wantInReas string
	}{
		{
			name:       "expiry during scan of a matching pattern",
			protected:  []string{"docs/**/*.md"},
			wantInReas: "protected-paths scan interrupted",
		},
		{
			// Even a pattern that could never match must not be allowed to
			// short-circuit to a pass: the loop is interrupted before any
			// matching happens, so the check genuinely does not know.
			name:       "expiry during scan of a non-matching pattern",
			protected:  []string{"no/such/path.txt"},
			wantInReas: "protected-paths scan interrupted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)
			commitAll(t, root, map[string]string{"docs/a.md": "base\n"}, "base")
			runGit(t, root, "branch", "base")
			commitAll(t, root, map[string]string{"docs/a.md": "head\n"}, "head")

			ctx := expiredErrOnlyContext{context.Background()}

			result := CheckProtectedPaths(ctx, root, "base", "HEAD", tt.protected)

			if result.Status != provenance.StatusUnavailable {
				t.Fatalf("Status = %q, want %q; an expired deadline must fail closed, not pass. Reason: %s", result.Status, provenance.StatusUnavailable, result.Reason)
			}
			if !strings.Contains(result.Reason, tt.wantInReas) {
				t.Errorf("Reason = %q, want it to contain %q so the operator can tell a timeout from a git failure", result.Reason, tt.wantInReas)
			}
			if !strings.Contains(result.Reason, context.DeadlineExceeded.Error()) {
				t.Errorf("Reason = %q, want it to name the underlying ctx error %q", result.Reason, context.DeadlineExceeded)
			}
		})
	}
}

// TestMatchProtectedPath_PathologicalGlobTerminates is the regression test
// for #181. The hand-rolled matcher this replaced recursed once per "**"
// split point without memoising, re-exploring the same (pattern, name)
// suffix pairs repeatedly, so it cost O(n^k) for k "**" segments — roughly
// 8x per added "**". Measured against the 40-segment probe path below:
// 11.6ms at k=4, 107ms at k=5, 890ms at k=6, 5.96s at k=7, which puts the
// k=8 row near a minute and the k=10 row near an hour. Because prreview
// tenants control both protected_paths and — through the PR diff — the
// paths matched against them, that was a remotely triggerable hang of the
// review worker.
//
// Every row uses a leaf that appears nowhere in the probe path, the worst
// case: the matcher can only answer "no" after exhausting every split
// point. The budget is deliberately loose relative to the linear matcher's
// actual cost (microseconds) so the test is not flaky on a loaded CI box,
// while still being thousands of times tighter than the pre-fix runtimes
// it is guarding against.
func TestMatchProtectedPath_PathologicalGlobTerminates(t *testing.T) {
	const budget = 5 * time.Second

	tests := []struct {
		name         string
		doubleStars  int
		pathSegments int
	}{
		{name: "8 ** segments (~48s before the fix)", doubleStars: 8, pathSegments: 40},
		{name: "10 ** segments (~50min before the fix)", doubleStars: 10, pathSegments: 40},
		{name: "24 ** segments against a 64-segment path", doubleStars: 24, pathSegments: 64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pattern := strings.Repeat("**/", tt.doubleStars) + "never-present.md"
			path := strings.Repeat("a/", tt.pathSegments) + "b.go"

			type outcome struct {
				matched bool
				err     error
			}
			// Run the match on its own goroutine: if the matcher ever
			// regresses to exponential backtracking it will not return at
			// all, and the test has to fail on the budget rather than hang
			// the whole package the way the original bug hung the worker.
			done := make(chan outcome, 1)
			start := time.Now()
			go func() {
				matched, err := matchProtectedPath(pattern, path)
				done <- outcome{matched: matched, err: err}
			}()

			select {
			case got := <-done:
				elapsed := time.Since(start)
				if got.err != nil {
					t.Fatalf("matchProtectedPath(%d x **, %d path segments) unexpected error: %v", tt.doubleStars, tt.pathSegments, got.err)
				}
				if got.matched {
					t.Errorf("matchProtectedPath(%d x **, %d path segments) = true, want false: the leaf %q appears nowhere in the probe path", tt.doubleStars, tt.pathSegments, "never-present.md")
				}
				t.Logf("returned in %v (budget %v)", elapsed, budget)
			case <-time.After(budget):
				t.Fatalf("matchProtectedPath did not return within %v for a pattern with %d \"**\" segments against a %d-segment path: the matcher is backtracking exponentially again (#181)", budget, tt.doubleStars, tt.pathSegments)
			}
		})
	}
}

// TestLoadProtectedPathsAtRef_H2Regression is the core regression test for
// H2: the contract must be read from ref (baseRef, in every real caller),
// never from the working tree/HEAD, so a change that edits or deletes
// modulex.agent.yaml cannot disarm the very check meant to catch that
// change.
func TestLoadProtectedPathsAtRef_H2Regression(t *testing.T) {
	tests := []struct {
		name          string
		protectedPath string
		baseContract  string
		headContract  string
	}{
		{
			name:          "defanging commit does not disarm the base-ref contract",
			protectedPath: "SECURITY.md",
			baseContract:  "protected_paths:\n  - SECURITY.md\n",
			headContract:  "protected_paths: []\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)

			writeFile(t, root, "modulex.agent.yaml", tt.baseContract)
			runGit(t, root, "add", "modulex.agent.yaml")
			runGit(t, root, "commit", "--quiet", "-m", "declare "+tt.protectedPath+" as protected")
			runGit(t, root, "branch", "base")

			// The working tree (and HEAD) now removes the path from
			// protected_paths entirely.
			writeFile(t, root, "modulex.agent.yaml", tt.headContract)
			runGit(t, root, "commit", "--quiet", "-am", "defang the contract")

			got, err := LoadProtectedPathsAtRef(context.Background(), root, "base")
			if err != nil {
				t.Fatalf("LoadProtectedPathsAtRef() error = %v", err)
			}
			if !containsPath(got, tt.protectedPath) {
				t.Fatalf("LoadProtectedPathsAtRef(base) = %v, want it to still include %s (baseRef predates the defanging commit)", got, tt.protectedPath)
			}

			// Loading at HEAD (the defanged state) must reflect that state, proving
			// this isn't just always returning a fixed answer.
			gotHead, err := LoadProtectedPathsAtRef(context.Background(), root, "HEAD")
			if err != nil {
				t.Fatalf("LoadProtectedPathsAtRef(HEAD) error = %v", err)
			}
			if containsPath(gotHead, tt.protectedPath) {
				t.Fatalf("LoadProtectedPathsAtRef(HEAD) = %v, want %s absent (it really was dropped at HEAD)", gotHead, tt.protectedPath)
			}
		})
	}
}

func TestLoadProtectedPathsAtRef(t *testing.T) {
	tests := []struct {
		name         string
		files        map[string]string // committed at HEAD before loading; empty means no commit
		ref          string
		wantNil      bool
		wantContains []string
		wantErr      bool
		wantUnparse  bool // when wantErr, whether the error must wrap ErrContractUnparseable
	}{
		{
			name:    "no contract at ref returns nil, not an error",
			files:   map[string]string{"app.go": "package app\n"},
			ref:     "HEAD",
			wantNil: true,
		},
		{
			name:         "contract file is always included alongside declared paths",
			files:        map[string]string{"modulex.agent.yaml": "protected_paths:\n  - go.mod\n"},
			ref:          "HEAD",
			wantContains: []string{"go.mod", "modulex.agent.yaml"},
		},
		{
			name:        "unparseable contract at ref is a wrapped ErrContractUnparseable error",
			files:       map[string]string{"modulex.agent.yaml": "protected_paths: [oops\n"},
			ref:         "HEAD",
			wantErr:     true,
			wantUnparse: true,
		},
		{
			name:    "a ref that does not resolve is a plain (non-ErrContractUnparseable) error",
			ref:     "this-ref-does-not-exist",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRepo(t)
			if len(tt.files) > 0 {
				commitAll(t, root, tt.files, "base")
			}

			got, err := LoadProtectedPathsAtRef(context.Background(), root, tt.ref)

			if tt.wantErr {
				assertLoadError(t, err, tt.wantUnparse)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil && got != nil {
				t.Fatalf("got %v, want nil", got)
			}
			for _, want := range tt.wantContains {
				if !containsPath(got, want) {
					t.Fatalf("got %v, want it to include %q", got, want)
				}
			}
		})
	}
}

// assertLoadError checks err is non-nil and wraps ErrContractUnparseable
// exactly when wantUnparse says it should.
func assertLoadError(t *testing.T, err error, wantUnparse bool) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if gotUnparse := errors.Is(err, ErrContractUnparseable); gotUnparse != wantUnparse {
		t.Fatalf("error = %v, errors.Is(ErrContractUnparseable) = %v, want %v", err, gotUnparse, wantUnparse)
	}
}

func containsPath(paths []string, p string) bool {
	for _, got := range paths {
		if got == p {
			return true
		}
	}
	return false
}
