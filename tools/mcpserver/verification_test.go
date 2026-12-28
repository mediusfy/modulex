package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mediusfy/modulex/approval"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/verify"
)

func TestRecommendVerification(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "empty changed files still returns full gates",
			run: func(t *testing.T) {
				out, err := recommendVerification(context.Background(), "", nil)
				if err != nil {
					t.Fatalf("recommendVerification() error = %v", err)
				}
				if len(out.Plan.FocusedChecks) != 0 {
					t.Errorf("FocusedChecks = %v, want empty for no changed files", out.Plan.FocusedChecks)
				}
				if len(out.Plan.FullGates) != len(verify.FullGates()) {
					t.Errorf("len(FullGates) = %d, want %d", len(out.Plan.FullGates), len(verify.FullGates()))
				}
			},
		},
		{
			name: "a changed go file recommends a focused check",
			run: func(t *testing.T) {
				out, err := recommendVerification(context.Background(), "", []string{"httpx/httpx.go"})
				if err != nil {
					t.Fatalf("recommendVerification() error = %v", err)
				}
				if len(out.Plan.FocusedChecks) == 0 {
					t.Error("FocusedChecks is empty, want at least a test/vet check for httpx/httpx.go")
				}
			},
		},
		{
			name: "root discovers custom nested modules for PlanForModules",
			run: func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/root\n\ngo 1.26.0\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				pluginDir := filepath.Join(root, "plugins", "alpha")
				if err := os.MkdirAll(pluginDir, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pluginDir, "go.mod"), []byte("module example.com/alpha\n\ngo 1.26.0\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				out, err := recommendVerification(context.Background(), root, []string{"plugins/alpha/alpha.go"})
				if err != nil {
					t.Fatalf("recommendVerification() error = %v", err)
				}
				var found bool
				for _, c := range out.Plan.FocusedChecks {
					if c.Command == "go -C plugins/alpha test ./..." {
						found = true
					}
				}
				if !found {
					t.Errorf("FocusedChecks = %+v, want go -C plugins/alpha test ./...", out.Plan.FocusedChecks)
				}
			},
		},
		{
			name: "missing root returns an error",
			run: func(t *testing.T) {
				missing := filepath.Join(t.TempDir(), "does-not-exist")
				_, err := recommendVerification(context.Background(), missing, []string{"httpx/httpx.go"})
				if err == nil {
					t.Fatal("recommendVerification() error = nil, want non-nil for missing root")
				}
				if !strings.Contains(err.Error(), "recommend_verification:") {
					t.Errorf("error = %q, want recommend_verification: prefix", err.Error())
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// mustRunVerification calls runVerification and fails the test immediately
// on a non-nil error, returning the result otherwise — shared by every
// subtest below that expects a successful call.
func mustRunVerification(t *testing.T, root string, checks []CheckSpecIn, allowNetwork bool) RunVerificationOut {
	t.Helper()
	out, err := runVerification(context.Background(), root, checks, allowNetwork)
	if err != nil {
		t.Fatalf("runVerification() error = %v", err)
	}
	return out
}

// Test commands below use "go vet ./..." (matches discovery.
// ClassifyCommand's `^go (build|vet|test)\b` rule, classified Safe) rather
// than a trivial "true"/"go version": since runVerification now classifies
// every Command before running it (see TestRunVerification's classification
// gate cases below), an unrecognized command like "true" would itself be
// blocked as ClassApprovalRequired (the fail-safe default) before ever
// reaching verify.Run — these tests need a Command that clears the gate to
// exercise verify.Run's own tool-availability/network/pass-fail behavior.
//
// These subtests all use "../.." (this repository's own root) since none
// of them grant an approval — runVerification loads
// approval.DefaultStorePath("../..") on every call, but a repository with
// no .modulex/approvals.json (the normal case) just yields an empty
// Broker, identical to before FileStore existed. A test that actually
// grants something uses an isolated t.TempDir() instead (see
// TestRunVerification_ApprovalStatusReflectsFileStoreGrant), so it never
// writes into this repository's real working tree.
func TestRunVerification(t *testing.T) {
	const repoRoot = "../.."
	pass, blocked := provenance.StatusPass, provenance.StatusApprovalRequired
	tests := []struct {
		name         string
		root         string // defaults to repoRoot
		checks       []CheckSpecIn
		allowNetwork bool
		wantErr      bool
		wantNames    []string // when set, Results names must match in order
		wantStatuses []provenance.Status
		wantReason   bool // blocked Results[0] must carry ClassifyCommand's explanation
	}{
		{
			name: "missing required tool is reported unavailable, never run",
			checks: []CheckSpecIn{{
				Name: "fake-check", Command: "go vet ./...", Category: provenance.VerificationFull,
				RequiredTool: "definitely-not-a-real-tool-xyz",
			}},
			wantStatuses: []provenance.Status{provenance.StatusUnavailable},
		},
		{
			name: "networked check skipped without allow_network",
			checks: []CheckSpecIn{
				{Name: "networked", Command: "go vet ./...", Category: provenance.VerificationFull, Networked: true},
			},
			wantStatuses: []provenance.Status{provenance.StatusSkipped},
		},
		{
			name: "a trivial passing command",
			checks: []CheckSpecIn{
				{Name: "trivial", Command: "go vet ./...", Category: provenance.VerificationFocused},
			},
			wantStatuses: []provenance.Status{pass},
		},
		{
			name:    "invalid root returns an error",
			root:    "/does/not/exist/at/all",
			wantErr: true,
		},
		{
			name: "destructive command is blocked without running",
			checks: []CheckSpecIn{
				{Name: "danger", Command: "git reset --hard", Category: provenance.VerificationFull},
			},
			wantStatuses: []provenance.Status{blocked},
			wantReason:   true,
		},
		{
			// A read-only tool must never run a mutating command, not just
			// destructive/approval-required ones.
			name: "mutating command is blocked without running, not just destructive",
			checks: []CheckSpecIn{
				{Name: "would-mutate", Command: "make fmt", Category: provenance.VerificationFull},
			},
			wantStatuses: []provenance.Status{blocked},
		},
		{
			// Unrecognized commands must fail safe, never silently pass.
			name: "unrecognized command defaults to approval-required, fail-safe",
			checks: []CheckSpecIn{
				{Name: "mystery", Command: "some-arbitrary-unrecognized-command", Category: provenance.VerificationFull},
			},
			wantStatuses: []provenance.Status{blocked},
		},
		{
			name: "a mix of blocked and runnable checks preserves order and count",
			checks: []CheckSpecIn{
				{Name: "first-blocked", Command: "git push origin main", Category: provenance.VerificationFull},
				{Name: "second-runs", Command: "go vet ./...", Category: provenance.VerificationFull},
				{Name: "third-blocked", Command: "git reset --hard", Category: provenance.VerificationFull},
			},
			wantNames:    []string{"first-blocked", "second-runs", "third-blocked"},
			wantStatuses: []provenance.Status{blocked, pass, blocked},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := tt.root
			if root == "" {
				root = repoRoot
			}
			if tt.wantErr {
				if _, err := runVerification(context.Background(), root, tt.checks, tt.allowNetwork); err == nil {
					t.Fatal("runVerification() error = nil, want an error")
				}
				return
			}
			out := mustRunVerification(t, root, tt.checks, tt.allowNetwork)
			if len(out.Results) != len(tt.wantStatuses) {
				t.Fatalf("len(Results) = %d, want %d", len(out.Results), len(tt.wantStatuses))
			}
			for i, r := range out.Results {
				if r.Status != tt.wantStatuses[i] {
					t.Errorf("Results[%d].Status = %q, want %q; Message: %s", i, r.Status, tt.wantStatuses[i], r.Message)
				}
				if tt.wantNames != nil && r.Name != tt.wantNames[i] {
					t.Errorf("Results[%d].Name = %q, want %q (order must match input)", i, r.Name, tt.wantNames[i])
				}
			}
			if tt.wantReason && out.Results[0].Reason == "" {
				t.Error("Reason is empty, want ClassifyCommand's explanation")
			}
		})
	}
}

// writeTinyGoModule writes a minimal go.mod plus one .go file (whatever
// content the caller supplies, valid or not) into dir, so "go vet ./..."
// run with dir as its working directory has something real to vet.
func writeTinyGoModule(t *testing.T, dir, goFileContent string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/tmp\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("WriteFile go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(goFileContent), 0o644); err != nil {
		t.Fatalf("WriteFile main.go: %v", err)
	}
}

// TestRunVerification_ApprovalStatusReflectsFileStoreGrant is a decisive
// end-to-end test for the file-backed bridge: a grant written via
// approval.FileStore — simulating a separate `modulex agent approve`
// process, not anything runVerification itself constructs — is visible to
// a completely independent runVerification call against the same root. A
// blocked check with a matching grant reports ApprovalStatus StatusPass, a
// blocked check without one reports StatusApprovalRequired, a check that
// runs gets no ApprovalStatus entry at all, and — since runVerification
// must use DryRunCheck, never Check — the grant still shows StatusPass on
// a second call, proving it was never consumed. Uses an isolated
// t.TempDir(), never this repository's own root, so it never writes a
// real .modulex/approvals.json into the working tree.
func TestRunVerification_ApprovalStatusReflectsFileStoreGrant(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "grant is visible and never consumed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeTinyGoModule(t, root, "package tmp\n")

			store := approval.NewFileStore(approval.DefaultStorePath(root))
			writer, err := store.Load()
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			grant, err := writer.Grant(approval.Scope{Action: "would-approve"}, "tester", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(writer); err != nil {
				t.Fatalf("Save() error = %v", err)
			}
			t.Logf("granted: %s", grant)

			var checks []CheckSpecIn
			checks = append(checks, CheckSpecIn{Name: "would-approve", Command: "git clean -f", Category: provenance.VerificationSecurity})
			checks = append(checks, CheckSpecIn{Name: "would-deny", Command: "git branch -D stale-branch", Category: provenance.VerificationSecurity})
			checks = append(checks, CheckSpecIn{Name: "clean-check", Command: "go vet ./...", Category: provenance.VerificationFocused})

			for attempt := 1; attempt <= 2; attempt++ {
				out := mustRunVerification(t, root, checks, false)
				if got := out.ApprovalStatus["would-approve"]; got != provenance.StatusPass {
					t.Errorf("attempt %d: ApprovalStatus[would-approve] = %q, want %q (DryRunCheck must not consume the grant)", attempt, got, provenance.StatusPass)
				}
				if got := out.ApprovalStatus["would-deny"]; got != provenance.StatusApprovalRequired {
					t.Errorf("attempt %d: ApprovalStatus[would-deny] = %q, want %q", attempt, got, provenance.StatusApprovalRequired)
				}
				if _, ok := out.ApprovalStatus["clean-check"]; ok {
					t.Errorf("attempt %d: ApprovalStatus has an entry for a check that ran, want none", attempt)
				}
			}
		})
	}
}

// TestRunVerification_NoApprovalsFileIsNotAnError is a differential
// companion to the grant test above: a root with no .modulex/approvals.json
// at all (the common case for a repository nobody has ever run `modulex
// agent approve` in) must behave exactly like an empty grant store — every
// blocked check reports StatusApprovalRequired, not a handler error.
func TestRunVerification_NoApprovalsFileIsNotAnError(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "missing approvals file behaves like empty store"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()

			out := mustRunVerification(t, root, []CheckSpecIn{
				{Name: "would-deny", Command: "git branch -D stale-branch", Category: provenance.VerificationSecurity},
			}, false)
			if got := out.ApprovalStatus["would-deny"]; got != provenance.StatusApprovalRequired {
				t.Errorf("ApprovalStatus[would-deny] = %q, want %q (no approvals file at all)", got, provenance.StatusApprovalRequired)
			}
		})
	}
}

// TestRunVerification_UsesRootAsWorkingDirectory is a decisive differential
// regression test for root actually becoming Command's working directory
// (via verify.CheckSpec.Dir): two separate temp Go modules, one that vets
// cleanly and one with a syntax error. If root were not threaded through
// (the bug this guards against), "go vet ./..." would run against
// tools/mcpserver's own directory in both calls — which itself vets
// cleanly — so both would report StatusPass regardless of which root was
// given; only correctly honoring root as the working directory makes the
// second call fail.
func TestRunVerification_UsesRootAsWorkingDirectory(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "root is honored as working directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirGood := t.TempDir()
			writeTinyGoModule(t, dirGood, "package tmp\n")

			dirBad := t.TempDir()
			writeTinyGoModule(t, dirBad, "package tmp\n\nfunc broken( {\n")

			check := []CheckSpecIn{{Name: "vet", Command: "go vet ./...", Category: provenance.VerificationFull}}

			goodOut := mustRunVerification(t, dirGood, check, false)
			if goodOut.Results[0].Status != provenance.StatusPass {
				t.Errorf("dirGood: Status = %q, want %q; Message: %s", goodOut.Results[0].Status, provenance.StatusPass, goodOut.Results[0].Message)
			}

			badOut := mustRunVerification(t, dirBad, check, false)
			if badOut.Results[0].Status != provenance.StatusFail {
				t.Errorf("dirBad: Status = %q, want %q (root must be honored as the working directory, not silently ignored); Message: %s", badOut.Results[0].Status, provenance.StatusFail, badOut.Results[0].Message)
			}
		})
	}
}
