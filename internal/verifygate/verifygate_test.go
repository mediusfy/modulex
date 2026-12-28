package verifygate

import (
	"context"
	"testing"
	"time"

	"github.com/mediusfy/modulex/approval"
	"github.com/mediusfy/modulex/discovery"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/verify"
)

func TestRun(t *testing.T) {
	t.Run("gates mutating checks and runs safe checks", func(t *testing.T) {
		root := t.TempDir()
		store := approval.NewFileStore(approval.DefaultStorePath(root))
		broker := approval.NewBroker()
		if _, err := broker.Grant(approval.Scope{Action: "fmt-write"}, "tester", time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(broker); err != nil {
			t.Fatal(err)
		}

		specs := []verify.CheckSpec{
			{Name: "fmt-write", Command: "gofmt -s -w .", Category: provenance.VerificationFocused},
			{Name: "vet-check", Command: "go vet ./...", Category: provenance.VerificationFocused, RequiredTool: "go"},
		}
		results, approvalStatus := Run(context.Background(), root, specs, nil, false)
		if len(results) != 2 {
			t.Fatalf("len(results) = %d, want 2", len(results))
		}
		if results[0].Status != provenance.StatusApprovalRequired {
			t.Fatalf("results[0].Status = %q, want %q", results[0].Status, provenance.StatusApprovalRequired)
		}
		if approvalStatus["fmt-write"] != provenance.StatusPass {
			t.Fatalf("approvalStatus[fmt-write] = %q, want %q", approvalStatus["fmt-write"], provenance.StatusPass)
		}
		if results[1].Status != provenance.StatusUnavailable {
			t.Fatalf("results[1].Status = %q, want %q", results[1].Status, provenance.StatusUnavailable)
		}
	})

	t.Run("returns nil approvalStatus when no checks are gated", func(t *testing.T) {
		root := t.TempDir()
		specs := []verify.CheckSpec{
			{Name: "vet-check", Command: "go vet ./...", Category: provenance.VerificationFocused, RequiredTool: "go"},
		}
		results, approvalStatus := Run(context.Background(), root, specs, []discovery.ToolStatus(nil), false)
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		if results[0].Status != provenance.StatusUnavailable {
			t.Fatalf("results[0].Status = %q, want %q", results[0].Status, provenance.StatusUnavailable)
		}
		if approvalStatus != nil {
			t.Fatalf("approvalStatus = %v, want nil", approvalStatus)
		}
	})
}
