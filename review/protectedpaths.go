package review

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/contract"
	"github.com/mediusfy/modulex/provenance"
)

// errInvalidRef is returned when a git ref argument is empty or starts with
// '-', which would be misinterpreted by git as a command-line option.
const errInvalidRef apperrors.Error = "git ref must not be empty or start with '-'"

// validateRef returns errInvalidRef if ref is empty or starts with a '-'
// character, preventing a malicious or malformed ref from being parsed by git
// as a command-line option.
func validateRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return errInvalidRef
	}
	return nil
}

// gitOutput resolves git via exec.LookPath (rather than an unqualified
// "git", which SonarQube's go:S4036/CWE-427 flags as a PATH-search risk)
// and runs `git [-C dir] args...`, returning stdout. Shared by every git
// invocation in this package, including secrets.go's gitDiff.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}

	fullArgs := make([]string, 0, len(args)+2)
	if dir != "" {
		fullArgs = append(fullArgs, "-C", dir)
	}
	fullArgs = append(fullArgs, args...)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, gitPath, fullArgs...)
	// Pin git's locale: callers (LoadProtectedPathsAtRef) match substrings
	// of git's English stderr text, which a translated git would change.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return string(out), nil
}

// ChangedFiles returns the file paths changed between baseRef and headRef
// (`git diff --name-only`). Exported so other packages (CheckProtectedPaths
// below, find_affected_modules) can reuse it.
//
// Rename detection is disabled, which is load-bearing rather than cosmetic:
// with git's default rename detection a renamed file is reported as a single
// entry naming only its new path, so moving a protected file to an
// unprotected path (and editing its contents in the same commit) would hide
// the protected path from CheckProtectedPaths entirely. With --no-renames a
// rename is reported as a delete of the old path plus an add of the new one,
// so both sides are checked against the protected-path list. `-c
// diff.renames=false` pins the same behaviour against a repository or global
// config that re-enables renames (including diff.renames=copies).
func ChangedFiles(ctx context.Context, dir, baseRef, headRef string) ([]string, error) {
	if err := validateRef(baseRef); err != nil {
		return nil, err
	}
	if err := validateRef(headRef); err != nil {
		return nil, err
	}
	out, err := gitOutput(ctx, dir, "-c", "diff.renames=false", "diff", "--name-only", "--no-renames", "--no-color", fmt.Sprintf("%s...%s", baseRef, headRef))
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

// contractMissingAtRefSubstrings are the exact substrings `git show
// <ref>:<path>` reports on stderr when ref itself resolves but path does
// not exist in it — "fatal: path '<path>' does not exist in '<ref>'" when
// path never existed in ref's tree, or "fatal: path '<path>' exists on
// disk, but not in '<ref>'" when path exists in the working
// tree/index but not in that specific ref — as opposed to a ref that does
// not resolve at all ("fatal: invalid object name '<ref>'."). gitOutput
// folds stderr into the returned error's message, so these substrings are
// how LoadProtectedPathsAtRef distinguishes "no contract at this ref yet"
// (a normal outcome) from a real git failure such as an unresolvable
// baseRef, which must fail closed instead.
var contractMissingAtRefSubstrings = []string{
	"does not exist in",
	"exists on disk, but not in",
}

// ErrContractUnparseable wraps any error LoadProtectedPathsAtRef returns
// because modulex.agent.yaml exists at ref but failed to parse as YAML, as
// opposed to a git failure (e.g. ref does not resolve). A caller that
// treats a bad ref as a non-fatal StatusUnavailable result, but a broken
// contract as a hard error, can distinguish the two with errors.Is(err,
// ErrContractUnparseable).
const ErrContractUnparseable apperrors.Error = "contract is present but unparseable"

// LoadProtectedPathsAtRef returns the protected_paths modulex.agent.yaml
// declares as of ref — NOT the checked-out working tree — via `git show
// ref:modulex.agent.yaml`, with contract.FileName itself always appended
// so the contract can never omit its own path from the set it declares.
//
// Reading the contract at ref rather than at the checkout under review
// fixes a real gap: a caller that instead read modulex.agent.yaml from
// the PR head being reviewed let a PR remove an offending path from
// protected_paths (or delete the contract outright) in the same commit
// that touches it, and the check would still pass. Callers of this
// function should always pass baseRef (the pre-PR state), which the PR
// branch cannot have altered, then pass the result to CheckProtectedPaths
// alongside headRef.
//
// A missing contract at ref (a new repository, or a contract first added
// by the very change under review) is a normal "none declared yet"
// outcome: err is nil and a nil slice comes back (nothing is declared, and
// there is no existing policy yet for contract.FileName to self-protect). Any
// other git failure (ref does not resolve, dir is not a repository, ...)
// is a real error that the caller must surface as StatusUnavailable, not
// silently treat as "nothing protected".
func LoadProtectedPathsAtRef(ctx context.Context, dir, ref string) ([]string, error) {
	data, err := gitShow(ctx, dir, ref, contract.FileName)
	if err != nil {
		for _, substr := range contractMissingAtRefSubstrings {
			if strings.Contains(err.Error(), substr) {
				// No contract at ref at all: nothing declared, and nothing
				// to self-protect yet (a change that introduces
				// modulex.agent.yaml for the first time is not "disarming"
				// an existing policy).
				return nil, nil
			}
		}
		return nil, fmt.Errorf("loading %s at %s: %w", contract.FileName, ref, err)
	}

	c, parseErr := contract.Unmarshal([]byte(data))
	if parseErr != nil {
		return nil, fmt.Errorf("loading %s at %s: %w: %w", contract.FileName, ref, ErrContractUnparseable, parseErr)
	}

	for _, p := range c.ProtectedPaths {
		if p == contract.FileName {
			return c.ProtectedPaths, nil
		}
	}
	return append(append([]string{}, c.ProtectedPaths...), contract.FileName), nil
}

// CheckProtectedPaths reports whether any file changed between baseRef and
// headRef matches one of protectedPaths (contract.Contract.ProtectedPaths),
// returning one provenance.VerificationResult with Category
// VerificationProtectedPaths.
//
// Patterns are matched against "/"-separated paths by doublestar: each
// non-"**" segment gets "*" single-segment glob semantics, while a "**"
// segment matches zero or more path segments —
// so "docs/**/*.md" protects every Markdown file anywhere under docs/, not
// just docs/*.md. CHANGELOG.md and go.mod get a file-scoped exception
// matching docs/planning/agent-safety-policy.md:
// adding to CHANGELOG.md's "## [Unreleased]" section is allowed, and only
// go.mod's `retract` directives are protected — see
// changelogEditIsWithinUnreleased and goModEditTouchesOnlyNonRetractLines.
// Every other path keeps plain "any change is a hit" matching.
//
// A pattern that fails to compile as a doublestar glob (an unmatched "[")
// cannot protect anything, so it is reported as a StatusFail naming the
// pattern rather than silently treated as "never matches" — the remaining
// valid patterns are still enforced in the same pass.
//
// Empty protectedPaths passes trivially (no contract, or none declared). A
// `git diff` failure reports StatusUnavailable, not a pass or fail. A
// cancelled or expired ctx likewise reports StatusUnavailable rather than a
// pass: a worker whose deadline expires part-way through the scan has not
// cleared the gate, and must not be recorded as having done so.
func CheckProtectedPaths(ctx context.Context, dir, baseRef, headRef string, protectedPaths []string) provenance.VerificationResult {
	const name = "check-protected-paths"

	if len(protectedPaths) == 0 {
		return provenance.VerificationResult{
			Name:     name,
			Category: provenance.VerificationProtectedPaths,
			Status:   provenance.StatusPass,
			Reason:   "no protected_paths declared in modulex.agent.yaml",
		}
	}

	validPatterns, invalidPatterns := partitionGlobs(protectedPaths)
	problems := make([]string, 0, len(invalidPatterns))
	for _, pattern := range invalidPatterns {
		problems = append(problems, fmt.Sprintf("protected path %q is not a valid glob pattern and cannot be enforced (fix modulex.agent.yaml)", pattern))
	}

	changed, err := ChangedFiles(ctx, dir, baseRef, headRef)
	if err != nil {
		// A diff failure must not swallow the malformed-glob diagnostic —
		// broken git state and a broken contract can coincide, and the
		// caller needs to see both.
		reason := fmt.Sprintf("could not compute diff %s...%s: %v", baseRef, headRef, err)
		if len(problems) > 0 {
			reason += "; " + strings.Join(problems, "; ")
		}
		return provenance.VerificationResult{
			Name:     name,
			Category: provenance.VerificationProtectedPaths,
			Status:   provenance.StatusUnavailable,
			Reason:   reason,
		}
	}

	hits, interrupted := scanProtectedFiles(ctx, name, dir, baseRef, headRef, changed, validPatterns)
	if interrupted != nil {
		return *interrupted
	}

	// changed is already git-sorted, and at most one hit is appended per
	// file, so hits needs no separate sort.
	problems = append(problems, hits...)

	if len(problems) == 0 {
		return provenance.VerificationResult{
			Name:     name,
			Category: provenance.VerificationProtectedPaths,
			Status:   provenance.StatusPass,
		}
	}

	return provenance.VerificationResult{
		Name:     name,
		Category: provenance.VerificationProtectedPaths,
		Status:   provenance.StatusFail,
		Message: fmt.Sprintf("%d protected-paths problem(s) (a protected-path change requires explicit human approval, see docs/planning/agent-safety-policy.md):\n%s",
			len(problems), strings.Join(problems, "\n")),
	}
}

func scanProtectedFiles(ctx context.Context, checkName, dir, baseRef, headRef string, changed, validPatterns []string) ([]string, *provenance.VerificationResult) {
	var hits []string
	for i, file := range changed {
		// Fail closed on cancellation rather than reporting a pass derived
		// from a partially scanned diff.
		if err := ctx.Err(); err != nil {
			return nil, &provenance.VerificationResult{
				Name:     checkName,
				Category: provenance.VerificationProtectedPaths,
				Status:   provenance.StatusUnavailable,
				Reason:   fmt.Sprintf("protected-paths scan interrupted after %d of %d changed files: %v", i, len(changed), err),
			}
		}
		if hit := firstProtectedMatch(ctx, dir, baseRef, headRef, validPatterns, file); hit != "" {
			hits = append(hits, hit)
		}
	}
	return hits, nil
}

func firstProtectedMatch(ctx context.Context, dir, baseRef, headRef string, validPatterns []string, file string) string {
	for _, pattern := range validPatterns {
		if matched, _ := matchProtectedPath(pattern, file); !matched {
			continue
		}
		if file == "CHANGELOG.md" && changelogEditIsWithinUnreleased(ctx, dir, baseRef, headRef) {
			return ""
		}
		if file == "go.mod" && goModEditTouchesOnlyNonRetractLines(ctx, dir, baseRef, headRef) {
			return ""
		}
		return fmt.Sprintf("%s matches protected path %q", file, pattern)
	}
	return ""
}

// partitionGlobs splits patterns into those that compile as matchProtectedPath
// globs and those that don't (path.ErrBadPattern, e.g. an unmatched "[").
// doublestar.ValidatePattern checks the whole pattern in one pass, so unlike
// the per-segment path.Match probe it replaced, it needs no special case for
// "**" segments.
func partitionGlobs(patterns []string) (valid, invalid []string) {
	for _, p := range patterns {
		if doublestar.ValidatePattern(p) {
			valid = append(valid, p)
		} else {
			invalid = append(invalid, p)
		}
	}
	return valid, invalid
}

// matchProtectedPath reports whether name matches pattern, treating both as
// "/"-separated paths. A "**" segment matches zero or more segments of name
// (so it can sit alongside further literal/glob segments, e.g.
// "docs/**/*.md"); every other segment gets "*" single-segment glob
// semantics. Returns path.ErrBadPattern if the pattern is malformed.
//
// Matching is delegated to doublestar, whose matcher is linear in the
// input. The hand-rolled matcher it replaced cost O(n^k) for k "**"
// segments (about 6s at k=7 on a 40-segment path, an hour near k=10).
// Tenants control both the patterns and, through the PR diff, the paths,
// so that was a remotely triggerable DoS (#181; see
// TestMatchProtectedPath_PathologicalGlobTerminates).
func matchProtectedPath(pattern, name string) (bool, error) {
	return doublestar.Match(pattern, name)
}

// gitShow returns file's content as of ref.
func gitShow(ctx context.Context, dir, ref, file string) (string, error) {
	if err := validateRef(ref); err != nil {
		return "", err
	}
	return gitOutput(ctx, dir, "show", ref+":"+file)
}

// singleFileDiff returns the --unified=0 diff for exactly file between
// baseRef and headRef.
func singleFileDiff(ctx context.Context, dir, baseRef, headRef, file string) (string, error) {
	if err := validateRef(baseRef); err != nil {
		return "", err
	}
	if err := validateRef(headRef); err != nil {
		return "", err
	}
	return gitOutput(ctx, dir, "diff", "--unified=0", "--no-color", fmt.Sprintf("%s...%s", baseRef, headRef), "--", file)
}

// diffHunk is one @@ ... @@ hunk: the 1-indexed starting line and line
// count on each side. Count 0 means that side contributes no lines.
type diffHunk struct {
	oldStart, oldCount int
	newStart, newCount int
}

// fullHunkHeaderPattern matches @@ -oldStart[,oldCount] +newStart[,newCount] @@.
var fullHunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// parseHunks extracts every hunk header from a --unified=0 diff.
func parseHunks(diff string) []diffHunk {
	var hunks []diffHunk
	for _, line := range strings.Split(diff, "\n") {
		if !strings.HasPrefix(line, "@@ ") {
			continue
		}
		m := fullHunkHeaderPattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		oldStart, _ := strconv.Atoi(m[1])
		oldCount := 1
		if m[2] != "" {
			oldCount, _ = strconv.Atoi(m[2])
		}
		newStart, _ := strconv.Atoi(m[3])
		newCount := 1
		if m[4] != "" {
			newCount, _ = strconv.Atoi(m[4])
		}
		hunks = append(hunks, diffHunk{oldStart, oldCount, newStart, newCount})
	}
	return hunks
}

// splitLines splits content into 1-indexed lines, dropping the trailing
// empty element a trailing "\n" produces so len(lines) matches git's own
// line count.
func splitLines(content string) []string {
	lines := strings.Split(content, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// versionSectionHeaderPattern matches a Keep a Changelog version header,
// e.g. "## [Unreleased]" or "## [1.2.0] - 2026-01-01".
var versionSectionHeaderPattern = regexp.MustCompile(`^## \[`)

// unreleasedSectionRange returns the 1-indexed [start,end] line range of
// content's "## [Unreleased]" section, or the zero value if not found.
func unreleasedSectionRange(content string) [2]int {
	lines := splitLines(content)
	for i, line := range lines {
		if !strings.HasPrefix(line, "## [Unreleased]") {
			continue
		}
		start := i + 1
		for j := i + 1; j < len(lines); j++ {
			if versionSectionHeaderPattern.MatchString(lines[j]) {
				return [2]int{start, j}
			}
		}
		return [2]int{start, len(lines)}
	}
	return [2]int{}
}

// rangeWithin reports whether [start, start+count-1] is entirely inside r.
// count 0 is vacuously within any range; a non-empty span is never within
// the zero range.
func rangeWithin(start, count int, r [2]int) bool {
	if count == 0 {
		return true
	}
	if r == ([2]int{}) {
		return false
	}
	end := start + count - 1
	return start >= r[0] && end <= r[1]
}

// fileExceptionApplies fetches file's content at baseRef and headRef and
// their diff, then reports whether hunkIsSafe holds for every hunk. Returns
// false (fail-safe) if file can't be read at either ref or the diff fails.
// Shared by changelogEditIsWithinUnreleased and
// goModEditTouchesOnlyNonRetractLines.
func fileExceptionApplies(ctx context.Context, dir, baseRef, headRef, file string, hunkIsSafe func(h diffHunk, baseContent, headContent string) bool) bool {
	baseContent, err := gitShow(ctx, dir, baseRef, file)
	if err != nil {
		return false
	}
	headContent, err := gitShow(ctx, dir, headRef, file)
	if err != nil {
		return false
	}
	diff, err := singleFileDiff(ctx, dir, baseRef, headRef, file)
	if err != nil {
		return false
	}

	for _, h := range parseHunks(diff) {
		if !hunkIsSafe(h, baseContent, headContent) {
			return false
		}
	}
	return true
}

// changelogEditIsWithinUnreleased reports whether every hunk in
// CHANGELOG.md's diff stays within the "## [Unreleased]" section on both
// sides — docs/planning/agent-safety-policy.md's exception for CHANGELOG.md.
func changelogEditIsWithinUnreleased(ctx context.Context, dir, baseRef, headRef string) bool {
	return fileExceptionApplies(ctx, dir, baseRef, headRef, "CHANGELOG.md", func(h diffHunk, baseContent, headContent string) bool {
		return rangeWithin(h.oldStart, h.oldCount, unreleasedSectionRange(baseContent)) &&
			rangeWithin(h.newStart, h.newCount, unreleasedSectionRange(headContent))
	})
}

// retractLineRanges returns the 1-indexed [start,end] ranges in go.mod
// content belonging to a `retract` directive — a single line, or a
// `retract ( ... )` block.
func retractLineRanges(content string) [][2]int {
	var ranges [][2]int
	lines := splitLines(content)

	inBlock := false
	blockStart := 0
	for i, raw := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)
		if inBlock {
			if isRetractBlockClose(trimmed) {
				ranges = append(ranges, [2]int{blockStart, lineNo})
				inBlock = false
			}
			continue
		}
		rest, isRetract := cutRetractKeyword(trimmed)
		if !isRetract {
			continue
		}
		if isRetractBlockOpen(rest) {
			inBlock = true
			blockStart = lineNo
			continue
		}
		ranges = append(ranges, [2]int{lineNo, lineNo})
	}
	return ranges
}

// cutRetractKeyword reports whether a trimmed line is a `retract`
// directive — the keyword alone or followed by whitespace or "(" (the
// modfile lexer treats "(" as punctuation, so `retract(` is also a block
// open) — returning what follows the keyword with surrounding whitespace
// removed. Identifiers merely sharing the prefix ("retracted") don't count.
func cutRetractKeyword(trimmed string) (rest string, ok bool) {
	rest, ok = strings.CutPrefix(trimmed, "retract")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '(') {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// isRetractBlockOpen reports whether rest (what follows the `retract`
// keyword) opens a `retract ( ... )` block: a "(" alone or followed only
// by a trailing line comment, e.g. `retract ( // pre-1.0 was broken`.
func isRetractBlockOpen(rest string) bool {
	after, ok := strings.CutPrefix(rest, "(")
	if !ok {
		return false
	}
	after = strings.TrimSpace(after)
	return after == "" || strings.HasPrefix(after, "//")
}

// isRetractBlockClose reports whether a trimmed line closes a `retract (
// ... )` block: a bare ")" or a ")" followed only by a trailing line
// comment, e.g. `) // pre-1.0 releases had a critical bug`.
func isRetractBlockClose(trimmed string) bool {
	if !strings.HasPrefix(trimmed, ")") {
		return false
	}
	rest := strings.TrimSpace(trimmed[1:])
	return rest == "" || strings.HasPrefix(rest, "//")
}

// rangeIntersectsAny reports whether [start, start+count-1] overlaps any
// range in ranges. count 0 never overlaps.
func rangeIntersectsAny(start, count int, ranges [][2]int) bool {
	if count == 0 {
		return false
	}
	end := start + count - 1
	for _, r := range ranges {
		if start <= r[1] && end >= r[0] {
			return true
		}
	}
	return false
}

// goModEditTouchesOnlyNonRetractLines reports whether every hunk in
// go.mod's diff avoids every `retract` directive line on both sides —
// docs/planning/agent-safety-policy.md's exception for go.mod.
func goModEditTouchesOnlyNonRetractLines(ctx context.Context, dir, baseRef, headRef string) bool {
	return fileExceptionApplies(ctx, dir, baseRef, headRef, "go.mod", func(h diffHunk, baseContent, headContent string) bool {
		return !rangeIntersectsAny(h.oldStart, h.oldCount, retractLineRanges(baseContent)) &&
			!rangeIntersectsAny(h.newStart, h.newCount, retractLineRanges(headContent))
	})
}

// FirstProtectedMatch returns the first of patterns (contract.Contract
// ProtectedPaths globs, matched as CheckProtectedPaths matches them) that
// file matches, and whether any did. It looks only at the path, not at a
// diff, so the CHANGELOG.md [Unreleased] and go.mod non-retract exceptions
// CheckProtectedPaths applies to an actual change do not apply here: a
// caller planning an edit learns that the path is protected, and the diff
// review later decides whether the concrete edit is exempt. Malformed
// patterns never match.
func FirstProtectedMatch(patterns []string, file string) (string, bool) {
	valid, _ := partitionGlobs(patterns)
	for _, p := range valid {
		if ok, err := matchProtectedPath(p, file); err == nil && ok {
			return p, true
		}
	}
	return "", false
}
