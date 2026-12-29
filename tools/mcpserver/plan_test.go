package mcpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/mediusfy/modulex/agentplan"
)

func TestInspectRepository(t *testing.T) {
	out, err := inspectRepository(context.Background(), "../..")
	if err != nil {
		t.Fatalf("inspectRepository() error = %v", err)
	}
	if !out.Report.ContractPresent || out.Report.ContractError != "" {
		t.Fatalf("contract state = %v %q, want this repository's valid contract", out.Report.ContractPresent, out.Report.ContractError)
	}
	if len(out.Report.FullGates) == 0 || len(out.Report.Boundaries) == 0 {
		t.Errorf("report = %+v, want declared full gates and boundaries", out.Report)
	}
	if _, err := inspectRepository(context.Background(), "/does/not/exist/at/all"); err == nil {
		t.Fatal("inspectRepository() on a nonexistent root error = nil")
	}
}

func TestPlanChange(t *testing.T) {
	out, err := planChange(context.Background(), PlanChangeIn{
		Root: "../..", Intent: "tweak lifecycle", Files: []string{"modulex.go", "CHANGELOG.md", "kafka/kafka.go"},
	})
	if err != nil {
		t.Fatalf("planChange() error = %v", err)
	}
	p := out.Plan
	if len(p.Files) != 3 || len(p.AffectedModules) != 2 {
		t.Fatalf("plan = %+v, want 3 files across the root and kafka modules", p)
	}
	if len(p.Approvals) != 1 || p.Approvals[0].Path != "CHANGELOG.md" {
		t.Errorf("Approvals = %+v, want CHANGELOG.md", p.Approvals)
	}
	if len(p.Boundaries) == 0 || p.Boundaries[0].Name != "core-no-adapter-deps" {
		t.Errorf("Boundaries = %+v, want core-no-adapter-deps for modulex.go", p.Boundaries)
	}

	_, err = planChange(context.Background(), PlanChangeIn{Root: "../..", Files: []string{"../outside"}})
	if !errors.Is(err, agentplan.ErrInvalidPlanPath) {
		t.Fatalf("planChange() with an escaping path error = %v, want ErrInvalidPlanPath", err)
	}
}
