package agentplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// fixturePlan plans a fixed set of edits against writeWorkflowFixture.
func fixturePlan(t *testing.T) PlanRecord {
	t.Helper()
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
	if _, err := json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestPlan_CleansAndSortsFiles(t *testing.T) {
	rec := fixturePlan(t)
	var order []string
	for _, f := range rec.Files {
		order = append(order, f.Path)
	}
	want := "core/core.go,core/new.go,docs/guide/intro.md,gen/out.go,go.mod,plugins/p.go"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("files = %s, want %s (cleaned, de-duplicated, sorted)", got, want)
	}
}

func TestPlan_ClassifiesEachFile(t *testing.T) {
	rec := fixturePlan(t)
	byPath := map[string]PlannedFile{}
	for _, f := range rec.Files {
		byPath[f.Path] = f
	}
	tests := []struct {
		path string
		want PlannedFile
	}{
		{path: "core/core.go", want: PlannedFile{Path: "core/core.go", Exists: true, Module: ".", Boundaries: []string{"core"}}},
		{path: "core/new.go", want: PlannedFile{Path: "core/new.go", Module: ".", Boundaries: []string{"core"}}},
		{path: "plugins/p.go", want: PlannedFile{Path: "plugins/p.go", Exists: true, Module: "plugins"}},
		{path: "docs/guide/intro.md", want: PlannedFile{Path: "docs/guide/intro.md", Exists: true, Module: ".", ProtectedBy: "docs/**/*.md"}},
		{path: "gen/out.go", want: PlannedFile{Path: "gen/out.go", Exists: true, Module: ".", GeneratedBy: "gen/**"}},
		{path: "go.mod", want: PlannedFile{Path: "go.mod", Exists: true, Module: ".", ProtectedBy: "go.mod"}},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, _ := json.Marshal(byPath[tt.path])
			want, _ := json.Marshal(tt.want)
			if string(got) != string(want) {
				t.Fatalf("file = %s, want %s", got, want)
			}
		})
	}
}

func TestPlan_AggregatesModulesBoundariesAndApprovals(t *testing.T) {
	rec := fixturePlan(t)
	if got := strings.Join(rec.AffectedModules, ","); got != ".,plugins" {
		t.Errorf("AffectedModules = %s, want .,plugins", got)
	}
	gotB, _ := json.Marshal(rec.Boundaries)
	wantB := `[{"name":"core","rule":"enforced by make check-core","files":["core/core.go","core/new.go"]}]`
	if string(gotB) != wantB {
		t.Errorf("Boundaries = %s, want %s", gotB, wantB)
	}
	var approved []string
	for _, a := range rec.Approvals {
		approved = append(approved, a.Kind+":"+a.Path)
	}
	if got := strings.Join(approved, ","); got != "protected_path:docs/guide/intro.md,protected_path:go.mod" {
		t.Errorf("Approvals = %s", got)
	}
}

func TestPlan_ChecksAndRollback(t *testing.T) {
	rec := fixturePlan(t)
	if len(rec.FullGates) == 0 {
		t.Error("FullGates is empty; the plan must always carry the full gates")
	}
	if !slices.ContainsFunc(rec.FocusedChecks, func(c CheckView) bool { return strings.Contains(c.Command, "-C plugins") }) {
		t.Errorf("FocusedChecks = %+v, want a check run from the plugins module", rec.FocusedChecks)
	}
	// The fixture is not a git repository, so rollback goes through the
	// patchapply journal.
	if rec.Rollback.Strategy != "journal" || len(rec.Rollback.Steps) == 0 {
		t.Errorf("Rollback = %+v, want journal strategy", rec.Rollback)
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
	got := map[string]any{
		"modules":         len(rep.Modules),
		"projects":        rep.Projects,
		"boundaries":      rep.Boundaries,
		"commands":        rep.Commands,
		"focused_checks":  rep.FocusedChecks,
		"full_gates":      rep.FullGates,
		"protected_paths": rep.ProtectedPaths,
		"generated_paths": rep.GeneratedPaths,
	}
	want := map[string]any{
		"modules":         2,
		"projects":        []ProjectView{{Name: "demo", Path: ".", ModulePath: "example.com/demo"}},
		"boundaries":      []BoundaryView{{Name: "core", Description: "core must stay small", Paths: []string{"core"}, Rule: "enforced by make check-core"}},
		"commands":        []CommandView{{Name: "go-test", Command: "go test ./...", Class: "safe"}},
		"focused_checks":  []CheckView{{Name: "fmt", Command: "gofmt -l .", RequiredTool: "gofmt"}},
		"full_gates":      []CheckView{{Name: "build", Command: "make build", RequiredTool: "go"}},
		"protected_paths": []string{"go.mod", "docs/**/*.md", "modulex.agent.yaml"},
		"generated_paths": []string{"gen/**"},
	}
	for key := range want {
		g, _ := json.Marshal(got[key])
		w, _ := json.Marshal(want[key])
		if string(g) != string(w) {
			t.Errorf("%s = %s, want %s", key, g, w)
		}
	}
	// definitely-not-a-real-tool is not one discovery probes, so it is
	// looked up on PATH directly, and reported missing.
	if !slices.Contains(rep.MissingTools, "definitely-not-a-real-tool") {
		t.Errorf("MissingTools = %v, want it to include a required tool that is not on PATH", rep.MissingTools)
	}
	if slices.Contains(rep.MissingTools, "go") {
		t.Errorf("MissingTools = %v reports go, which discovery found", rep.MissingTools)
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

func TestPlan_RejectsInvalidContract(t *testing.T) {
	for name, body := range map[string]string{
		"unparseable": "projects: [",
		"invalid":     "schema_version: \"1.0.0\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Plan(context.Background(), writeWorkflowFixture(t, body), "edit", []string{"go.mod"})
			if !errors.Is(err, ErrInvalidContract) {
				t.Fatalf("Plan error = %v, want ErrInvalidContract", err)
			}
		})
	}
}

func TestInspect_HidesDeclarationsWithSecrets(t *testing.T) {
	// Built at runtime so the test source holds no secret-shaped literal.
	secret := strings.Repeat("q7", 6)
	body := strings.Replace(workflowContract, "description: core must stay small", fmt.Sprintf("description: api_%s=%s", "key", secret), 1)
	rep, err := Inspect(context.Background(), writeWorkflowFixture(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rep.ContractError, "validation:") || len(rep.Boundaries) != 0 {
		t.Fatalf("ContractError=%q Boundaries=%+v, want a validation error and no declarations", rep.ContractError, rep.Boundaries)
	}
	out, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), secret) {
		t.Fatalf("report leaks the secret value: %s", out)
	}
	if !slices.Equal(rep.ProtectedPaths, []string{"modulex.agent.yaml"}) {
		t.Fatalf("ProtectedPaths = %v, want the contract file", rep.ProtectedPaths)
	}
}

func TestInspect_UnparseableContractStaysProtected(t *testing.T) {
	rep, err := Inspect(context.Background(), writeWorkflowFixture(t, "projects: ["))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.ProtectedPaths, []string{"modulex.agent.yaml"}) {
		t.Fatalf("ProtectedPaths = %v, want the contract file", rep.ProtectedPaths)
	}
}

func TestPlan_RejectsSymlinkEscape(t *testing.T) {
	root := writeWorkflowFixture(t, workflowContract)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "file.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, f := range []string{"link/file.go", "link/new.go", "link"} {
		if _, err := Plan(context.Background(), root, "", []string{f}); !errors.Is(err, ErrInvalidPlanPath) {
			t.Errorf("Plan(%q) error = %v, want ErrInvalidPlanPath", f, err)
		}
	}
	if _, err := Plan(context.Background(), root, "", []string{"brand/new/dir/x.go"}); err != nil {
		t.Errorf("a new file in a new directory inside the repository must plan: %v", err)
	}
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"core/a.go", "a b.go", "it's.go", "planned*.go", "-rf.go"})
	want := `core/a.go 'a b.go' 'it'\''s.go' 'planned*.go' ./-rf.go`
	if got != want {
		t.Fatalf("shellJoin = %s, want %s", got, want)
	}
}

func TestInspect_WithholdsOtherValidationMessagesWithSecrets(t *testing.T) {
	// A project whose name is secret-shaped and whose path is missing: the
	// missing-path message would quote the name.
	secret := strings.Repeat("z9", 6)
	body := fmt.Sprintf("schema_version: \"1.0.0\"\nprojects:\n  - name: tok%s=%s\n", "en", secret)
	rep, err := Inspect(context.Background(), writeWorkflowFixture(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if rep.ContractError == "" || strings.Contains(rep.ContractError, secret) {
		t.Fatalf("ContractError = %q, want a redacted validation error", rep.ContractError)
	}
}
