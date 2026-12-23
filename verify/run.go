package verify

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mediusfy/modulex/discovery"
	"github.com/mediusfy/modulex/provenance"
)

// maxOutputBytes bounds how much of a check's combined stdout+stderr is
// retained in a provenance.VerificationResult.Message, so a runaway or
// verbose command (e.g. a failing `go test -v ./...`) cannot make Run's
// result set unboundedly large in memory. When output exceeds this bound,
// only the last maxOutputBytes bytes are kept (the tail is usually where the
// actual failure/panic is) prefixed with a truncation marker.
const maxOutputBytes = 4096

// Run executes every check in checks and returns exactly one
// provenance.VerificationResult per input CheckSpec, in the same order —
// this 1:1 correspondence is the core "does not silently treat missing
// tools as success" guarantee: nothing in checks
// can disappear from the result set, and every result's Status is one of
// the five explicit provenance.Status values, never inferred as success by
// omission.
//
// tools is the discovery.Discover output's Tools field (or an equivalent
// slice), used to gate any CheckSpec with a non-empty RequiredTool: if the
// named tool is not Present, Run reports StatusUnavailable with a Reason
// naming the missing tool and does NOT attempt to run the check's Command
// at all — no process is spawned, so a check requiring a missing tool can
// never accidentally "pass" by running something else on PATH with a
// similar name, and can never hang or error in a way that gets confused
// with an actual failure.
//
// allowNetwork gates any CheckSpec with Networked set: when false, such a
// check is reported as StatusSkipped with an explanatory Reason instead of
// being run. The ticket's sketch signature omitted this parameter ("accept
// an explicit allowNetwork bool parameter or a similar environment-
// capability flag the caller passes in"); it is added here as an explicit
// argument rather than folded into CheckSpec or inferred from the
// environment, since real network-reachability detection is out of scope
// and an explicit caller-supplied flag is what the ticket asked for.
//
// A "make <target>" check whose target cannot exist — no Makefile in the
// check's working directory, or make reports no rule for it — is reported
// as StatusUnavailable with a Reason, not run and not failed: a repository
// that never declared a gate hasn't failed it (see missingMakeTarget).
//
// Every other check is actually executed via "sh -c <Command>", with ctx
// honored for cancellation/timeout and CheckSpec.Dir (if set) as the
// spawned process's working directory. Exit code 0 maps to StatusPass; any
// other outcome (nonzero exit, or ctx cancellation) maps to StatusFail.
// Combined stdout+stderr is captured into Message, truncated per
// maxOutputBytes.
func Run(ctx context.Context, checks []CheckSpec, tools []discovery.ToolStatus, allowNetwork bool) []provenance.VerificationResult {
	present := toolPresence(tools)

	results := make([]provenance.VerificationResult, 0, len(checks))
	for _, c := range checks {
		results = append(results, runOne(ctx, &c, present, allowNetwork))
	}
	return results
}

// toolPresence indexes tools by name for O(1) lookup, so Run does not scan
// the full tools slice once per check.
func toolPresence(tools []discovery.ToolStatus) map[string]bool {
	present := make(map[string]bool, len(tools))
	for _, t := range tools {
		present[t.Name] = t.Present
	}
	return present
}

// runOne runs (or explicitly declines to run) one check, returning exactly
// one provenance.VerificationResult. See Run's doc comment for the
// tool-availability and network-capability gating rules this enforces.
func runOne(ctx context.Context, c *CheckSpec, present map[string]bool, allowNetwork bool) provenance.VerificationResult {
	if c.RequiredTool != "" && !present[c.RequiredTool] {
		return provenance.VerificationResult{
			Name:     c.Name,
			Category: c.Category,
			Status:   provenance.StatusUnavailable,
			Reason:   fmt.Sprintf("required tool %q is not present on PATH", c.RequiredTool),
		}
	}

	if c.Networked && !allowNetwork {
		return provenance.VerificationResult{
			Name:     c.Name,
			Category: c.Category,
			Status:   provenance.StatusSkipped,
			Reason:   "networked check skipped: no network access in this environment",
		}
	}

	if reason := missingMakeTarget(ctx, c); reason != "" {
		return provenance.VerificationResult{
			Name:     c.Name,
			Category: c.Category,
			Status:   provenance.StatusUnavailable,
			Reason:   reason,
		}
	}

	start := time.Now()
	output, err := runCommand(ctx, c.Command, c.Dir)
	duration := time.Since(start)

	status := provenance.StatusPass
	if err != nil {
		status = provenance.StatusFail
	}

	return provenance.VerificationResult{
		Name:     c.Name,
		Category: c.Category,
		Status:   status,
		Duration: duration,
		Message:  truncateOutput(output),
	}
}

// makeCommandRe matches the exact "make <target>" command shape the built-in
// CheckSpecs (FullGates, review.Checks) use. Commands with extra arguments or
// shell syntax deliberately don't match: the preflight below only reasons
// about the simple case it can reason about correctly.
var makeCommandRe = regexp.MustCompile(`^make ([A-Za-z0-9._-]+)$`)

// makefileNames are the file names GNU/BSD make looks for by default, in
// make's own search order.
var makefileNames = []string{"GNUmakefile", "makefile", "Makefile"}

// noRulePatterns are the messages GNU make ("No rule to make target") and
// BSD make ("don't know how to make") print when a requested target does not
// exist. Matched against `make -n <target>` output in missingMakeTarget.
var noRulePatterns = []string{"No rule to make target", "don't know how to make"}

// missingMakeTarget is runOne's preflight for "make <target>" commands: it
// returns a non-empty reason when the target cannot exist — no Makefile in
// the check's working directory, or make itself reports it has no rule for
// the target (probed via `make -n`, which expands the makefile without
// running recipes). A repository that never declared a gate is reported as
// StatusUnavailable ("this check does not exist here"), not StatusFail —
// the same absence-is-not-failure convention the protected-paths check
// follows — so `modulex agent review` can run against repositories that
// aren't modulex without every make-based check going red (the
// reusable workflow serves arbitrary callers). A Makefile that HAS the
// target but fails for any reason still runs and still fails: this
// preflight only ever converts "the target is not defined" into
// unavailable, never a real failure into anything softer.
func missingMakeTarget(ctx context.Context, c *CheckSpec) string {
	m := makeCommandRe.FindStringSubmatch(c.Command)
	if m == nil {
		return ""
	}
	target := m[1]

	dir := c.Dir
	if dir == "" {
		dir = "."
	}
	hasMakefile := false
	for _, name := range makefileNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			hasMakefile = true
			break
		}
	}
	if !hasMakefile {
		return fmt.Sprintf("make target %q is not defined: the repository has no Makefile", target)
	}

	makePath, err := exec.LookPath("make")
	if err != nil {
		// None of the built-in make-based CheckSpecs declare RequiredTool
		// "make" (they declare the underlying tool the target itself needs,
		// e.g. "go" or "golangci-lint"), so RequiredTool gating never
		// catches a missing make binary — this is the only place that
		// does. Without this, the real run below would shell out to
		// "make <target>", get a shell-level "command not found", and
		// report StatusFail: a false failure indistinguishable from the
		// target actually failing, which is exactly what this whole
		// preflight exists to prevent.
		return fmt.Sprintf("make target %q cannot be verified: \"make\" is not present on PATH", target)
	}
	probe := exec.CommandContext(ctx, makePath, "-n", target)
	probe.Dir = c.Dir
	out, err := probe.CombinedOutput()
	if err == nil {
		return ""
	}
	for _, pattern := range noRulePatterns {
		if strings.Contains(string(out), pattern) {
			return fmt.Sprintf("make target %q is not defined in the repository's Makefile", target)
		}
	}
	// -n failed for some other reason (broken Makefile, parse-time $(shell)
	// failure): run the check for real and let it report the actual failure.
	return ""
}

// runCommand actually executes command via the shell (so Command strings
// like "go test ./httpx/..." or a "make X" target work exactly as a human
// would type them, including any shell features they rely on), honoring ctx
// for cancellation. dir, if non-empty, becomes the spawned process's
// working directory (exec.Cmd.Dir); empty leaves it unset, so the process
// inherits Run's own current working directory exactly as before this
// field existed. It returns combined stdout+stderr and the command's error
// (nil on exit code 0).
func runCommand(ctx context.Context, command, dir string) (string, error) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, shPath, "-c", command)
	cmd.Dir = dir
	// On Unix, when ctx ends, kill the whole process group, not only sh:
	// the real work (make, go test and the test binaries) runs in
	// grandchildren that would otherwise keep running and keep the output
	// pipe open, so the call would block well past the deadline.
	killProcessGroupOnCancel(cmd)
	// Backstop: stop waiting for output this long after sh exits or the
	// context ends, even if some process escaped the group and still holds
	// the pipe.
	cmd.WaitDelay = commandWaitDelay
	// Keep only the tail that truncateOutput reports, instead of buffering
	// the whole (possibly very large) output of a full test run.
	out := &tailBuffer{limit: maxOutputBytes + 1}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	// exec stops watching ctx once sh itself exits, but a background
	// descendant can still hold the output pipe after that. Keep the
	// deadline in force until Wait returns, so such a descendant is killed
	// at the deadline instead of outliving the call.
	// waited stops a late deadline from signalling the group after Wait has
	// returned. Wait reaps sh slightly before waited is set, so this narrows
	// rather than closes the window; what remains is benign, because a
	// process group id is not reused while any member of the group is
	// alive, and signalling an empty group just fails with ESRCH.
	var (
		mu     sync.Mutex
		waited bool
		killed bool
	)
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !waited {
			killed, _ = killProcessGroup(cmd)
		}
	})
	err = cmd.Wait()
	mu.Lock()
	waited = true
	deadlineKill := killed
	mu.Unlock()
	stop()
	if err == nil && deadlineKill {
		// sh itself exited 0 before the deadline, so Wait reports success,
		// but the command's work was cut short: report the cancellation.
		err = fmt.Errorf("command killed when its context ended: %w", context.Cause(ctx))
	}
	if err != nil {
		// A descendant may still be running: one that held the pipe past
		// WaitDelay, or one left behind by a shell that failed (whose exit
		// status Wait reports instead of ErrWaitDelay). Don't leave it
		// running. Signalling an empty group just fails with ESRCH.
		_, _ = killProcessGroup(cmd)
	}
	return out.String(), err
}

// commandWaitDelay bounds how long runCommand waits for output after its
// context ends and the process tree has been killed.
const commandWaitDelay = 2 * time.Second

// tailBuffer is an io.Writer that keeps only the last limit bytes written.
// exec.Cmd serializes writes when Stdout and Stderr are the same writer.
type tailBuffer struct {
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.limit {
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		return n, nil
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return n, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

// truncateOutput bounds s to maxOutputBytes, keeping the tail (where a
// failure or panic is most often reported) and prefixing a marker when
// truncation occurred.
func truncateOutput(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	return "...[output truncated]...\n" + s[len(s)-maxOutputBytes:]
}
