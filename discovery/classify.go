package discovery

import (
	"regexp"
	"slices"
	"strings"

	"github.com/mediusfy/modulex/provenance"
)

// ClassificationRule maps a command pattern to a provenance.CommandClass
// and a human-readable reason. Pattern is matched against the trimmed
// command string (e.g. "make release VERSION=v0.2.0", "git push origin
// main"); Reason should be specific enough that a human reviewing an agent
// transcript understands why the command was classified the way it was
// without re-deriving it themselves.
//
// RejectArgs, if non-nil, is an extra guard for a Pattern that is
// deliberately not fully anchored at "$" because the command legitimately
// takes further arguments (e.g. "git diff --stat", "git log -5"). It
// receives the command's whitespace-split argument tokens (everything
// after the matched command word(s)) and returns true if any of them
// makes the command unsafe to classify under this rule — for example, an
// option that writes to a file (git diff/log --output) or hands control to
// another configured program (--ext-diff). When RejectArgs returns true,
// ClassifyCommand treats this as a non-match and falls through to the
// next rule (and ultimately the fail-safe default) rather than
// classifying the command safe just because its first token matched.
type ClassificationRule struct {
	Pattern    *regexp.Regexp
	RejectArgs func(args []string) bool
	Class      provenance.CommandClass
	Reason     string
}

// unsafeGitReadOnlyArg reports whether arg is an option that would make an
// otherwise read-only `git status|diff|log` invocation unsafe: one that
// writes output to an arbitrary file (-o/--output[=...]) or hands control
// to another configured program (--ext-diff, which invokes diff.external;
// -c, which can set diff.external or core.pager for this invocation).
// Option arguments pass straight through a plain prefix match (see H3 in
// an external review: "git diff --output=README.md" and "git log
// --output=go.sum" both classified safe and then overwrote a tracked
// file), so every argument token must be checked explicitly rather than
// relying on the command prefix alone.
func unsafeGitReadOnlyArg(arg string) bool {
	switch {
	case arg == "-o" || arg == "-O" || arg == "-c":
		return true
	case strings.HasPrefix(arg, "--output") || strings.HasPrefix(arg, "--output-directory"):
		return true
	case strings.HasPrefix(arg, "--ext-diff"):
		return true
	default:
		return false
	}
}

// rejectUnsafeGitReadOnlyArgs is the RejectArgs for the `git
// status|diff|log` safe rule below.
func rejectUnsafeGitReadOnlyArgs(args []string) bool {
	for _, arg := range args {
		if unsafeGitReadOnlyArg(arg) {
			return true
		}
	}
	return false
}

// classificationRules is the ordered, first-match-wins rule table
// ClassifyCommand consults, built from
// docs/planning/agent-safety-policy.md's command-classification table for
// the agent requirements. It reuses provenance.CommandClass rather than
// a parallel enum, per that package's whole reason for existing as a
// separate, composable leaf package.
//
// Rules are grouped by command family and ordered from narrower/more
// consequential to broader/safer within each family; add new rules where
// they logically belong rather than only appending, so an unusual future
// pattern overlap stays easy to spot by reading the table top to bottom.
var classificationRules = []ClassificationRule{
	// --- git: safe / read-only ---
	{
		Pattern:    regexp.MustCompile(`^git (status|diff|log)\b`),
		RejectArgs: rejectUnsafeGitReadOnlyArgs,
		Class:      provenance.ClassSafe,
		Reason:     "read-only git inspection command; always allowed per agent-safety-policy.md",
	},

	// --- git: destructive / history-rewriting ---
	{
		Pattern: regexp.MustCompile(`^git (reset --hard|clean -f|branch -D)\b`),
		Class:   provenance.ClassDestructive,
		Reason:  "discards uncommitted work or deletes a branch irreversibly; requires explicit human approval before running per agent-safety-policy.md",
	},

	// --- git: external mutation, approval-required ---
	{
		Pattern: regexp.MustCompile(`^git (push|tag)\b`),
		Class:   provenance.ClassApprovalRequired,
		Reason:  "pushes to a remote or creates a tag; external mutation requires explicit, current-session human approval per agent-safety-policy.md",
	},

	// --- git: local mutating ---
	{
		Pattern: regexp.MustCompile(`^git (add|commit)\b`),
		Class:   provenance.ClassMutating,
		Reason:  "writes to the local git index/history on the current branch; allowed on a feature branch, never directly on main",
	},

	// --- go: safe / read-only ---
	{
		// Fully anchored: the whole command line must be `go`, an optional
		// `-C <dir>`, the verb, and plain argument tokens. The `-C` directory
		// is stricter than verify's isPathSafeForCommand (which also rejects
		// ".."): each segment must start with an alphanumeric/underscore, so
		// `..` traversal segments and absolute (`/`-leading) paths can never
		// ride this rule and a classified-safe command stays inside the
		// repository. Argument tokens may not start with `-` or `/`, so go
		// flags with side effects (e.g. `-exec`, `-toolexec`) and trailing
		// shell syntax (`;`, `&&`, `|`) all fall through to the fail-closed
		// default instead of classifying safe.
		Pattern: regexp.MustCompile(`^go (-C [A-Za-z0-9_][A-Za-z0-9_-]*(/[A-Za-z0-9_][A-Za-z0-9_-]*)* )?(build|vet|test)( [A-Za-z0-9_.][A-Za-z0-9_./-]*)*$`),
		Class:   provenance.ClassSafe,
		Reason:  "compiles or statically checks code with no side effects; always allowed per agent-safety-policy.md",
	},
	{
		Pattern: regexp.MustCompile(`^go mod verify$`),
		Class:   provenance.ClassSafe,
		Reason:  "verifies downloaded modules against go.sum checksums; read-only, no network or mutation",
	},

	// --- go: networked ---
	{
		Pattern: regexp.MustCompile(`^go mod download\b`),
		Class:   provenance.ClassNetworked,
		Reason:  "fetches module content from the configured module proxy",
	},

	// --- repository check scripts: safe (read-only verification) ---
	{
		// verify.PlanFor recommends running a changed scripts/check-*.sh
		// directly (isCheckScript); those scripts are the read-only checks
		// the `make check-*` safe rule below already wraps. No `/` in the
		// name segment, so a `..` can never traverse out of scripts/.
		Pattern: regexp.MustCompile(`^\./scripts/check-[A-Za-z0-9_.-]+\.sh$`),
		Class:   provenance.ClassSafe,
		Reason:  "runs a repository check script (scripts/check-*.sh), the same read-only verification the make check-* targets wrap",
	},

	// --- make targets: local mutating ---
	{
		Pattern: regexp.MustCompile(`^make fmt\b`),
		Class:   provenance.ClassMutating,
		Reason:  "rewrites source files in place (gofmt -s -w .)",
	},

	// --- make targets: networked ---
	{
		Pattern: regexp.MustCompile(`^make deps\b`),
		Class:   provenance.ClassNetworked,
		Reason:  "downloads Go module dependencies (go mod download)",
	},
	{
		Pattern: regexp.MustCompile(`^make vuln\b`),
		Class:   provenance.ClassNetworked,
		Reason:  "fetches the govulncheck vulnerability database over the network",
	},

	// --- make targets: approval-required ---
	{
		Pattern: regexp.MustCompile(`^make release\b`),
		Class:   provenance.ClassApprovalRequired,
		Reason:  "tags and pushes a release (git tag + git push origin); tagging/publishing a release always requires explicit human approval per agent-safety-policy.md, regardless of any standing autonomy instruction",
	},
	// make publish-godev is genuinely both ClassNetworked (it curls
	// proxy.golang.org to trigger indexing) and externally visible: asking
	// the public module proxy/pkg.go.dev to (re-)index a version is itself
	// a publishing action with an outward effect, not a private read.
	//
	// Tie-breaking rule: when a command is both ClassNetworked and would
	// trigger an externally-visible or approval-gated action,
	// ClassApprovalRequired wins. Reason: collapsing an ambiguous command
	// to the weaker "networked" classification would let it run
	// unattended on the theory that mere network I/O is always fine, which
	// defeats the purpose of having an approval-required class at all — an
	// approval gate must never be satisfiable just because the command
	// also happens to match a broader, cheaper class. Any future rule that
	// is genuinely both networked and approval-required should follow this
	// same precedence.
	{
		Pattern: regexp.MustCompile(`^make publish-godev\b`),
		Class:   provenance.ClassApprovalRequired,
		Reason:  "networked AND externally visible (asks proxy.golang.org/pkg.go.dev to index a release); approval_required takes precedence over networked per this rule table's documented tie-break",
	},

	// --- make targets: safe (read-only builds/tests/verification) ---
	{
		// Fully anchored at "$": none of these targets take further
		// arguments in this repository's Makefile (see the command
		// matrix in AGENTS.md/modulex.agent.yaml), so any trailing text
		// is unexpected rather than a legitimate argument. Anchoring at
		// "\b" alone let "make build -f evil.mk" and "make check-x -C
		// /tmp/attacker" classify safe and run an arbitrary makefile or
		// recipe (H3 in an external review); requiring an exact match
		// closes that off without an arg-level allowlist.
		Pattern: regexp.MustCompile(`^make (build|test|test-arch|lint|help|check-[a-z-]+)$`),
		Class:   provenance.ClassSafe,
		Reason:  "runs a read-only build, test, or verification target (wraps go build/test/vet, golangci-lint run, or a read-only check script) with no network or mutating side effects",
	},
}

// DefaultClassificationRules returns a copy of the rule table ClassifyCommand
// consults, in match order. Changing the copy does not change how
// ClassifyCommand classifies anything.
func DefaultClassificationRules() []ClassificationRule {
	return slices.Clone(classificationRules)
}

// ClassificationRules is a copy of the rule table ClassifyCommand consults.
//
// Deprecated: Use DefaultClassificationRules. ClassifyCommand does not read
// this variable, so changing it has no effect. It will be removed in a
// future breaking release.
var ClassificationRules = DefaultClassificationRules()

// shellMetacharacters matches the characters a POSIX shell gives special
// meaning to for chaining, backgrounding, substituting, or redirecting
// commands: ; & | ` $ < > and newlines. verify.Run executes every
// classified command via "sh -c <Command>" (see verify/run.go), so a
// command string containing any of these can smuggle an additional
// shell-level action past a rule whose Pattern only matches a safe-looking
// prefix (only the go-family rule above is fully anchored at $; every other
// rule is anchored at ^ alone). Rejecting these up front keeps every rule
// honest without having to re-anchor each one at $, which would also break
// legitimate multi-token commands like "git push origin main".
var shellMetacharacters = regexp.MustCompile("[;&|`$<>\n\r]")

// ClassifyCommand classifies cmd (a full command line, e.g. "make release
// VERSION=v0.2.0" or "git push origin main") by matching it against
// the rule table (see DefaultClassificationRules) in order and returning the first match's class and
// reason.
//
// Fail-safe default: if no rule matches, ClassifyCommand returns
// provenance.ClassApprovalRequired rather than defaulting to safe. An
// unrecognized command must never silently pass through as though it had
// been vetted; per agent-safety-policy.md, "when in doubt about whether an
// action is safe, an agent must treat it as requiring approval rather than
// assuming permission".
func ClassifyCommand(cmd string) (provenance.CommandClass, string) {
	trimmed := strings.TrimSpace(cmd)
	if shellMetacharacters.MatchString(trimmed) {
		return provenance.ClassApprovalRequired, "command contains a shell metacharacter (;, &, |, `, $, <, >, or a newline) that could chain, substitute, or redirect beyond the matched command; fail-safe default treats this as approval-required rather than classifying by prefix alone"
	}
	for _, rule := range classificationRules {
		if !rule.Pattern.MatchString(trimmed) {
			continue
		}
		if rule.RejectArgs != nil && rule.RejectArgs(strings.Fields(trimmed)) {
			continue
		}
		return rule.Class, rule.Reason
	}
	return provenance.ClassApprovalRequired, "no classification rule matched this command; fail-safe default treats any unrecognized command as approval-required rather than assuming it is safe"
}
