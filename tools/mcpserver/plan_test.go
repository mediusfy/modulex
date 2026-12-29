package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mediusfy/modulex/agentplan"
)

// writePlanFixture builds a small repository in a temp dir: a root module
// with a core/ boundary, a nested plugins module, and a contract that
// protects go.mod. The tests do not depend on this repository's own
// contract or layout.
func writePlanFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.com/demo\n\ngo 1.26\n",
		"core/core.go":   "package core\n",
		"plugins/go.mod": "module example.com/demo/plugins\n\ngo 1.26\n",
		"plugins/p.go":   "package plugins\n",
		"modulex.agent.yaml": `schema_version: "1.0.0"
projects:
  - name: demo
    path: .
boundaries:
  - name: core
    paths: [core]
    rule: enforced by make check-core
verification:
  full:
    - name: build
      command: make build
protected_paths:
  - go.mod
`,
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestInspectRepository(t *testing.T) {
	out, err := inspectRepository(context.Background(), writePlanFixture(t))
	if err != nil {
		t.Fatalf("inspectRepository() error = %v", err)
	}
	r := out.Report
	if !r.ContractPresent || r.ContractError != "" {
		t.Fatalf("contract state = %v %q, want a valid contract", r.ContractPresent, r.ContractError)
	}
	if len(r.FullGates) != 1 || len(r.Boundaries) != 1 || len(r.Modules) != 2 {
		t.Errorf("report = %+v, want 1 full gate, 1 boundary, 2 modules", r)
	}
	if _, err := inspectRepository(context.Background(), "/does/not/exist/at/all"); err == nil {
		t.Fatal("inspectRepository() on a nonexistent root error = nil")
	}
}

func TestPlanChange(t *testing.T) {
	root := writePlanFixture(t)
	out, err := planChange(context.Background(), PlanChangeIn{
		Root: root, Intent: "add a hook", Files: []string{"core/core.go", "go.mod", "plugins/p.go"},
	})
	if err != nil {
		t.Fatalf("planChange() error = %v", err)
	}
	p := out.Plan
	if len(p.Files) != 3 || len(p.AffectedModules) != 2 {
		t.Fatalf("plan = %+v, want 3 files across the root and plugins modules", p)
	}
	if len(p.Approvals) != 1 || p.Approvals[0].Path != "go.mod" {
		t.Errorf("Approvals = %+v, want go.mod", p.Approvals)
	}
	if len(p.Boundaries) != 1 || p.Boundaries[0].Name != "core" {
		t.Errorf("Boundaries = %+v, want core", p.Boundaries)
	}

	_, err = planChange(context.Background(), PlanChangeIn{Root: root, Files: []string{"../outside"}})
	if !errors.Is(err, agentplan.ErrInvalidPlanPath) {
		t.Fatalf("planChange() with an escaping path error = %v, want ErrInvalidPlanPath", err)
	}
}
