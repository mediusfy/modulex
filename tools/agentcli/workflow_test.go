package agentcli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const workflowContract = `schema_version: "1.0.0"
projects:
  - name: demo
    path: .
    module_path: example.com/demo
boundaries:
  - name: core
    description: core must stay small
    paths:
      - core
    rule: enforced by make check-core
commands:
  - name: go-test
    command: go test ./...
    class: safe
verification:
  focused:
    - name: fmt
      command: gofmt -l .
      required_tool: gofmt
  full:
    - name: build
      command: make build
      required_tool: go
protected_paths:
  - go.mod
  - docs/**/*.md
generated_paths:
  - gen/**
required_tools:
  - go
  - definitely-not-a-real-tool
`

// writeWorkflowFixture builds a small repository: a root module with a
// core/ boundary, a nested module under plugins/, a contract, and a few
// existing files.
func writeWorkflowFixture(t *testing.T, contractYAML string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":              "module example.com/demo\n\ngo 1.26\n",
		"core/core.go":        "package core\n",
		"plugins/go.mod":      "module example.com/demo/plugins\n\ngo 1.26\n",
		"plugins/p.go":        "package plugins\n",
		"docs/guide/intro.md": "# intro\n",
		"gen/out.go":          "package gen\n",
	}
	if contractYAML != "" {
		files["modulex.agent.yaml"] = contractYAML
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

func TestPlan_RecordsModulesBoundariesApprovalsAndRollback(t *testing.T) {
	root := writeWorkflowFixture(t, workflowContract)
	fixed := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	prev := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = prev })

	rec, err := Plan(context.Background(), root, "add a plugin hook", []string{
		"core/core.go", "plugins/p.go", "./core/core.go", "go.mod", "docs/guide/intro.md", "gen/out.go", "core/new.go", " ",
	})
	if err != nil {
		t.Fatal(err)
	}

	if rec.SchemaVersion != PlanSchemaVersion || !rec.CreatedAt.Equal(fixed) || rec.Intent != "add a plugin hook" {
		t.Fatalf("header = %q %v %q", rec.SchemaVersion, rec.CreatedAt, rec.Intent)
	}

	byPath := map[string]PlannedFile{}
	var order []string
	for _, f := range rec.Files {
		byPath[f.Path] = f
		order = append(order, f.Path)
	}
	wantOrder := []string{"core/core.go", "core/new.go", "docs/guide/intro.md", "gen/out.go", "go.mod", "plugins/p.go"}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("files = %v, want %v (cleaned, de-duplicated, sorted)", order, wantOrder)
	}

	if f := byPath["core/core.go"]; !f.Exists || f.Module != "." || len(f.Boundaries) != 1 || f.Boundaries[0] != "core" {
		t.Errorf("core/core.go = %+v, want existing, root module, core boundary", f)
	}
	if f := byPath["core/new.go"]; f.Exists {
		t.Errorf("core/new.go = %+v, want a new file", f)
	}
	if f := byPath["plugins/p.go"]; f.Module != "plugins" || len(f.Boundaries) != 0 {
		t.Errorf("plugins/p.go = %+v, want nested module plugins, no boundary", f)
	}
	if f := byPath["docs/guide/intro.md"]; f.ProtectedBy != "docs/**/*.md" {
		t.Errorf("docs/guide/intro.md ProtectedBy = %q, want docs/**/*.md", f.ProtectedBy)
	}
	if f := byPath["gen/out.go"]; f.GeneratedBy != "gen/**" {
		t.Errorf("gen/out.go GeneratedBy = %q, want gen/**", f.GeneratedBy)
	}

	if strings.Join(rec.AffectedModules, ",") != ".,plugins" {
		t.Errorf("AffectedModules = %v, want [. plugins]", rec.AffectedModules)
	}
	if len(rec.Boundaries) != 1 || rec.Boundaries[0].Name != "core" || rec.Boundaries[0].Rule == "" ||
		strings.Join(rec.Boundaries[0].Files, ",") != "core/core.go,core/new.go" {
		t.Errorf("Boundaries = %+v", rec.Boundaries)
	}

	approved := map[string]string{}
	for _, a := range rec.Approvals {
		if a.Kind != "protected_path" {
			t.Errorf("approval kind = %q", a.Kind)
		}
		approved[a.Path] = a.Reason
	}
	if len(approved) != 2 || approved["go.mod"] == "" || approved["docs/guide/intro.md"] == "" {
		t.Errorf("Approvals = %+v, want go.mod and docs/guide/intro.md", rec.Approvals)
	}

	if len(rec.FullGates) == 0 {
		t.Error("FullGates is empty; the plan must always carry the full gates")
	}
	var sawPluginTest bool
	for _, c := range rec.FocusedChecks {
		if strings.Contains(c.Command, "-C plugins") {
			sawPluginTest = true
		}
	}
	if !sawPluginTest {
		t.Errorf("FocusedChecks = %+v, want a check run from the plugins module", rec.FocusedChecks)
	}

	// The fixture is not a git repository, so rollback goes through the
	// patchapply journal.
	if rec.Rollback.Strategy != "journal" || len(rec.Rollback.Steps) == 0 {
		t.Errorf("Rollback = %+v, want journal strategy", rec.Rollback)
	}

	if _, err := json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
}

func TestPlan_ProtectsContractWithoutDeclaringIt(t *testing.T) {
	root := writeWorkflowFixture(t, "schema_version: \"1.0.0\"\nprojects:\n  - name: demo\n    path: .\n")
	rec, err := Plan(context.Background(), root, "", []string{"modulex.agent.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Approvals) != 1 || rec.Files[0].ProtectedBy != "modulex.agent.yaml" {
		t.Fatalf("plan for the contract file = %+v, want it protected", rec)
	}
}

func TestPlan_WithoutContract(t *testing.T) {
	root := writeWorkflowFixture(t, "")
	rec, err := Plan(context.Background(), root, "", []string{"go.mod"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Approvals) != 0 || len(rec.Boundaries) != 0 {
		t.Fatalf("plan without a contract = %+v, want no approvals or boundaries", rec)
	}
}

func TestPlan_RejectsBadPaths(t *testing.T) {
	root := writeWorkflowFixture(t, workflowContract)
	tests := []struct {
		name  string
		files []string
		want  error
	}{
		{name: "no files", files: nil, want: ErrNoPlannedFiles},
		{name: "only blanks", files: []string{"", "  "}, want: ErrNoPlannedFiles},
		{name: "absolute", files: []string{"/etc/passwd"}, want: ErrInvalidPlanPath},
		{name: "escapes root", files: []string{"core/../../x"}, want: ErrInvalidPlanPath},
		{name: "root itself", files: []string{"."}, want: ErrInvalidPlanPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Plan(context.Background(), root, "", tt.files); !errors.Is(err, tt.want) {
				t.Fatalf("Plan(%v) error = %v, want %v", tt.files, err, tt.want)
			}
		})
	}
}

func TestInspect_JoinsDiscoveryAndContract(t *testing.T) {
	root := writeWorkflowFixture(t, workflowContract)
	rep, err := Inspect(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ContractPresent || rep.ContractError != "" {
		t.Fatalf("contract state = %v %q", rep.ContractPresent, rep.ContractError)
	}
	if len(rep.Modules) != 2 {
		t.Errorf("Modules = %+v, want root and plugins", rep.Modules)
	}
	if len(rep.Projects) != 1 || rep.Projects[0].ModulePath != "example.com/demo" {
		t.Errorf("Projects = %+v", rep.Projects)
	}
	if len(rep.Boundaries) != 1 || rep.Boundaries[0].Paths[0] != "core" {
		t.Errorf("Boundaries = %+v", rep.Boundaries)
	}
	if len(rep.Commands) != 1 || rep.Commands[0].Class != "safe" {
		t.Errorf("Commands = %+v", rep.Commands)
	}
	if len(rep.FocusedChecks) != 1 || len(rep.FullGates) != 1 || rep.FullGates[0].RequiredTool != "go" {
		t.Errorf("checks = %+v / %+v", rep.FocusedChecks, rep.FullGates)
	}
	if strings.Join(rep.ProtectedPaths, ",") != "go.mod,docs/**/*.md,modulex.agent.yaml" {
		t.Errorf("ProtectedPaths = %v, want the declared ones plus the contract", rep.ProtectedPaths)
	}
	if strings.Join(rep.GeneratedPaths, ",") != "gen/**" {
		t.Errorf("GeneratedPaths = %v", rep.GeneratedPaths)
	}
	// definitely-not-a-real-tool is not one discovery probes, so it is not
	// reported missing; only probed tools are.
	for _, m := range rep.MissingTools {
		if m == "definitely-not-a-real-tool" {
			t.Errorf("MissingTools = %v reports a tool discovery never probed", rep.MissingTools)
		}
	}
}

func TestInspect_ContractStates(t *testing.T) {
	tests := []struct {
		name        string
		contract    string
		wantPresent bool
		wantErrPfx  string
	}{
		{name: "absent", contract: "", wantPresent: false},
		{name: "unparseable", contract: "projects: [", wantPresent: true, wantErrPfx: "parse:"},
		{name: "invalid", contract: "schema_version: \"1.0.0\"\n", wantPresent: true, wantErrPfx: "validation:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep, err := Inspect(context.Background(), writeWorkflowFixture(t, tt.contract))
			if err != nil {
				t.Fatal(err)
			}
			if rep.ContractPresent != tt.wantPresent || !strings.HasPrefix(rep.ContractError, tt.wantErrPfx) {
				t.Fatalf("ContractPresent=%v ContractError=%q, want %v and prefix %q",
					rep.ContractPresent, rep.ContractError, tt.wantPresent, tt.wantErrPfx)
			}
			if rep.Boundaries == nil || rep.ProtectedPaths == nil || rep.MissingTools == nil {
				t.Fatal("list fields must be non-nil so they marshal as [] rather than null")
			}
		})
	}
}

func TestDiscover_ReportsModules(t *testing.T) {
	repo, err := Discover(context.Background(), writeWorkflowFixture(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Modules) != 2 {
		t.Fatalf("Modules = %+v, want 2", repo.Modules)
	}
}
