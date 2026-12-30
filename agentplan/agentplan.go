// Package agentplan implements the read-only "inspect" and "plan" steps of
// ADR-0032's standard agent workflow: Inspect joins what discovery finds on
// disk with what the repository contract declares, and Plan records, before
// any edit, the intended files, affected modules, boundary implications,
// required checks, approval requirements and a rollback strategy.
//
// It lives in the root module so the `modulex agent` CLI (tools/agentcli)
// and the MCP server (tools/mcpserver) call the same implementation, as
// ADR-0032's MCP boundary requires. Nothing in this package writes to the
// repository.
package agentplan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/contract"
	"github.com/mediusfy/modulex/discovery"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/review"
	"github.com/mediusfy/modulex/verify"
)

// PlanSchemaVersion is the version of the PlanRecord JSON shape.
const PlanSchemaVersion = "1.0.0"

// ErrInvalidPlanPath is returned by Plan for an intended file that is
// absolute or escapes the repository root.
const ErrInvalidPlanPath apperrors.Error = "intended file must be a path relative to the repository root"

// ErrNoPlannedFiles is returned by Plan when no intended file is given.
const ErrNoPlannedFiles apperrors.Error = "plan needs at least one intended file"

// ErrInvalidContract is returned by Plan when modulex.agent.yaml is present
// but cannot be parsed or fails validation. Planning against it would drop
// its boundaries and protected paths and report no approvals, so Plan
// refuses instead.
const ErrInvalidContract apperrors.Error = "modulex.agent.yaml is present but invalid"

// BoundaryView is the JSON view of a contract.Boundary.
type BoundaryView struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Paths       []string `json:"paths"`
	Rule        string   `json:"rule,omitempty"`
}

// CommandView is the JSON view of a contract.CommandDecl.
type CommandView struct {
	Name    string                  `json:"name"`
	Command string                  `json:"command"`
	Class   provenance.CommandClass `json:"class"`
	Reason  string                  `json:"reason,omitempty"`
}

// CheckView is the JSON view of a declared or planned verification check.
type CheckView struct {
	Name         string `json:"name"`
	Command      string `json:"command"`
	Category     string `json:"category,omitempty"`
	Reason       string `json:"reason,omitempty"`
	RequiredTool string `json:"required_tool,omitempty"`
	Networked    bool   `json:"networked,omitempty"`
	// Dir is the directory, relative to the repository root, the check runs
	// from; empty means the root.
	Dir string `json:"dir,omitempty"`
}

// ProjectView is the JSON view of a contract.Project.
type ProjectView struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	ModulePath string `json:"module_path,omitempty"`
}

// InspectReport is `modulex agent inspect`'s output: step 2 of ADR-0032's
// workflow. It joins what discovery found on disk with what the contract
// declares, so an agent has the rules, module graph, boundaries, required
// checks and environment requirements before editing anything.
type InspectReport struct {
	Root             string                      `json:"root"`
	IsGitRepo        bool                        `json:"is_git_repo"`
	Dirty            bool                        `json:"dirty"`
	Modules          []discovery.GoModule        `json:"modules"`
	CompositionRoots []discovery.CompositionRoot `json:"composition_roots"`
	InstructionFiles []discovery.InstructionFile `json:"instruction_files"`
	Tools            []discovery.ToolStatus      `json:"tools"`
	ContractPresent  bool                        `json:"contract_present"`
	ContractError    string                      `json:"contract_error,omitempty"`
	Projects         []ProjectView               `json:"projects"`
	Boundaries       []BoundaryView              `json:"boundaries"`
	Commands         []CommandView               `json:"commands"`
	FocusedChecks    []CheckView                 `json:"focused_checks"`
	FullGates        []CheckView                 `json:"full_gates"`
	ProtectedPaths   []string                    `json:"protected_paths"`
	GeneratedPaths   []string                    `json:"generated_paths"`
	RequiredTools    []string                    `json:"required_tools"`
	// MissingTools lists required tools not found on PATH.
	MissingTools     []string                     `json:"missing_tools"`
	OptionalServices []contractOptionalServiceRef `json:"optional_services"`
}

type contractOptionalServiceRef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Inspect builds an InspectReport for root. A missing contract is normal
// (ContractPresent false, declared lists empty); a broken one is reported in
// ContractError rather than failing, like Doctor. ProtectedPaths always
// includes the contract file itself once a contract is present, matching
// how the diff review protects it.
func Inspect(ctx context.Context, root string) (InspectReport, error) {
	repo, err := discovery.DiscoverContext(ctx, root)
	if err != nil {
		return InspectReport{}, fmt.Errorf("discovering %q: %w", root, err)
	}
	rep := InspectReport{
		Root:             repo.Root,
		IsGitRepo:        repo.IsGitRepo,
		Dirty:            repo.Dirty,
		Modules:          repo.Modules,
		CompositionRoots: repo.CompositionRoots,
		InstructionFiles: repo.InstructionFiles,
		Tools:            repo.Tools,
		Projects:         []ProjectView{},
		Boundaries:       []BoundaryView{},
		Commands:         []CommandView{},
		FocusedChecks:    []CheckView{},
		FullGates:        []CheckView{},
		ProtectedPaths:   []string{},
		GeneratedPaths:   []string{},
		RequiredTools:    []string{},
		MissingTools:     []string{},
		OptionalServices: []contractOptionalServiceRef{},
	}

	c, present, contractErr, err := inspectContract(root)
	if err != nil {
		return InspectReport{}, err
	}
	rep.ContractPresent = present
	rep.ContractError = contractErr
	if present {
		// The contract file is protected even when it cannot be read.
		rep.ProtectedPaths = protectedWithContract(nil)
	}
	if c == nil {
		return rep, nil
	}

	for _, p := range c.Projects {
		rep.Projects = append(rep.Projects, ProjectView{Name: p.Name, Path: p.Path, ModulePath: p.ModulePath})
	}
	for _, b := range c.Boundaries {
		rep.Boundaries = append(rep.Boundaries, BoundaryView{
			Name: b.Name, Description: b.Description, Paths: nonNil(b.Paths), Rule: b.Rule,
		})
	}
	for _, cmd := range c.Commands {
		rep.Commands = append(rep.Commands, CommandView{Name: cmd.Name, Command: cmd.Command, Class: cmd.Class, Reason: cmd.Reason})
	}
	rep.FocusedChecks = declaredChecks(c.Verification.Focused)
	rep.FullGates = declaredChecks(c.Verification.Full)
	rep.ProtectedPaths = protectedWithContract(c.ProtectedPaths)
	rep.GeneratedPaths = nonNil(c.GeneratedPaths)
	rep.RequiredTools = nonNil(c.RequiredTools)
	rep.MissingTools = missingTools(c.RequiredTools, repo.Tools)
	for _, s := range c.OptionalServices {
		rep.OptionalServices = append(rep.OptionalServices, contractOptionalServiceRef{Name: s.Name, Description: s.Description})
	}
	return rep, nil
}

// inspectContract loads root's contract. It returns the contract when it
// parsed (even if invalid, so its declarations can still be shown, unless
// validation found a secret-shaped value), whether
// one is present, a parse or validation problem as text, and only genuine
// I/O failures as an error.
func inspectContract(root string) (*contract.Contract, bool, string, error) {
	diag, err := contract.Inspect(root)
	if err != nil {
		return nil, false, "", err
	}
	switch {
	case !diag.Present:
		return nil, false, "", nil
	case diag.ParseError != nil:
		return nil, true, fmt.Sprintf("parse: %v", diag.ParseError), nil
	case diag.ValidationError != nil && errors.Is(diag.ValidationError, contract.ErrSecretValue):
		// The declarations may hold the secret, so none are shown, and
		// only the secret findings (field path and secret kind, never the
		// value) are reported: other validation messages can quote values.
		return nil, true, "validation: " + secretFindings(diag.ValidationError), nil
	case diag.ValidationError != nil:
		return diag.Contract, true, fmt.Sprintf("validation: %v", diag.ValidationError), nil
	default:
		return diag.Contract, true, "", nil
	}
}

// secretFindings returns the messages of err's contract.ErrSecretValue
// findings, one per line, withholding every other validation message.
func secretFindings(err error) string {
	var parts []error
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		parts = joined.Unwrap()
	} else {
		parts = []error{err}
	}
	var msgs []string
	for _, e := range parts {
		if errors.Is(e, contract.ErrSecretValue) {
			msgs = append(msgs, e.Error())
		}
	}
	return strings.Join(msgs, "\n") + "\n(other validation errors withheld while the contract holds a secret-shaped value)"
}

// PlannedFile is one intended file in a PlanRecord.
type PlannedFile struct {
	Path string `json:"path"`
	// Exists reports whether the file is already on disk (an edit) or not
	// (a new file).
	Exists bool `json:"exists"`
	// Module is the Path of the Go module the file belongs to ("." for the
	// root module), empty if no module encloses it.
	Module string `json:"module,omitempty"`
	// Boundaries names every contract boundary whose paths cover the file.
	Boundaries []string `json:"boundaries,omitempty"`
	// ProtectedBy is the protected-path pattern the file matches, if any.
	ProtectedBy string `json:"protected_by,omitempty"`
	// GeneratedBy is the generated-path pattern the file matches, if any:
	// regenerate it rather than editing it by hand.
	GeneratedBy string `json:"generated_by,omitempty"`
}

// BoundaryImpact lists the intended files one boundary covers, and the
// rule that enforces it.
type BoundaryImpact struct {
	Name  string   `json:"name"`
	Rule  string   `json:"rule,omitempty"`
	Files []string `json:"files"`
}

// ApprovalRequirement is one reason the planned change needs explicit
// human approval before it is made.
type ApprovalRequirement struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Rollback describes how to undo the planned change.
type Rollback struct {
	Strategy string   `json:"strategy"`
	Steps    []string `json:"steps"`
}

// PlanRecord is `modulex agent plan`'s output: step 3 of ADR-0032's
// workflow. It records the intended files, affected modules, the checks
// the change will need, boundary implications, approval requirements, and
// a rollback strategy, before any file is edited.
type PlanRecord struct {
	SchemaVersion   string                `json:"schema_version"`
	CreatedAt       time.Time             `json:"created_at"`
	Root            string                `json:"root"`
	Intent          string                `json:"intent,omitempty"`
	Files           []PlannedFile         `json:"files"`
	AffectedModules []string              `json:"affected_modules"`
	Boundaries      []BoundaryImpact      `json:"boundaries"`
	FocusedChecks   []CheckView           `json:"focused_checks"`
	FullGates       []CheckView           `json:"full_gates"`
	Approvals       []ApprovalRequirement `json:"approvals"`
	Rollback        Rollback              `json:"rollback"`
}

// now is replaced in tests.
var now = time.Now

// Plan builds a PlanRecord for editing files (paths relative to root) with
// the stated intent. It reads the repository and contract but changes
// nothing. Paths are cleaned and de-duplicated; an absolute path or one
// that escapes root returns ErrInvalidPlanPath. A present but unparseable
// or invalid contract returns ErrInvalidContract.
func Plan(ctx context.Context, root, intent string, files []string) (PlanRecord, error) {
	cleaned, err := cleanPlanPaths(files)
	if err != nil {
		return PlanRecord{}, err
	}
	repo, err := discovery.DiscoverContext(ctx, root)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("discovering %q: %w", root, err)
	}
	if err := checkWithinRoot(repo.Root, cleaned); err != nil {
		return PlanRecord{}, err
	}
	c, _, contractErr, err := inspectContract(root)
	if err != nil {
		return PlanRecord{}, err
	}
	if contractErr != "" {
		return PlanRecord{}, fmt.Errorf("%w: %s", ErrInvalidContract, contractErr)
	}
	rules := planRules{}
	if c != nil {
		rules.boundaries = c.Boundaries
		rules.protected = protectedWithContract(c.ProtectedPaths)
		rules.generated = c.GeneratedPaths
	}

	rec := PlanRecord{
		SchemaVersion:   PlanSchemaVersion,
		CreatedAt:       now().UTC(),
		Root:            repo.Root,
		Intent:          intent,
		Files:           make([]PlannedFile, 0, len(cleaned)),
		AffectedModules: []string{},
		Boundaries:      []BoundaryImpact{},
		Approvals:       []ApprovalRequirement{},
	}

	classifyPlannedFiles(&rec, repo, rules, cleaned)

	vp := verify.PlanForModules(cleaned, repo.Modules)
	rec.FocusedChecks = plannedChecks(vp.FocusedChecks, repo.Root)
	rec.FullGates = plannedChecks(vp.FullGates, repo.Root)
	rec.Rollback = rollbackFor(repo, rec.Files)
	return rec, nil
}

func classifyPlannedFiles(rec *PlanRecord, repo discovery.Repository, rules planRules, cleaned []string) {
	modules := map[string]bool{}
	impacts := map[string]*BoundaryImpact{}
	for _, f := range cleaned {
		pf := rules.classify(repo, f)
		if pf.Module != "" {
			modules[pf.Module] = true
		}
		for _, name := range pf.Boundaries {
			impacts[name] = addImpact(impacts[name], rules.boundary(name), f)
		}
		if pf.ProtectedBy != "" {
			rec.Approvals = append(rec.Approvals, ApprovalRequirement{
				Kind:   "protected_path",
				Path:   f,
				Reason: fmt.Sprintf("matches protected path %q; get explicit human approval before changing it (docs/planning/agent-safety-policy.md)", pf.ProtectedBy),
			})
		}
		rec.Files = append(rec.Files, pf)
	}

	rec.AffectedModules = sortedKeys(modules)
	for _, name := range sortedKeys(impacts) {
		rec.Boundaries = append(rec.Boundaries, *impacts[name])
	}
}

// planRules is the subset of the contract Plan applies to each file.
type planRules struct {
	boundaries []contract.Boundary
	protected  []string
	generated  []string
}

// classify describes one intended file: whether it exists, its module, the
// boundaries covering it, and the protected and generated patterns it
// matches.
func (r planRules) classify(repo discovery.Repository, f string) PlannedFile {
	pf := PlannedFile{Path: f, Module: enclosingModule(f, repo.Modules)}
	if _, err := os.Stat(filepath.Join(repo.Root, filepath.FromSlash(f))); err == nil {
		pf.Exists = true
	}
	for _, b := range r.boundaries {
		if pathCovered(f, b.Paths) {
			pf.Boundaries = append(pf.Boundaries, b.Name)
		}
	}
	pf.ProtectedBy, _ = review.FirstProtectedMatch(r.protected, f)
	pf.GeneratedBy, _ = review.FirstProtectedMatch(r.generated, f)
	return pf
}

// boundary returns the contract boundary named name.
func (r planRules) boundary(name string) contract.Boundary {
	for _, b := range r.boundaries {
		if b.Name == name {
			return b
		}
	}
	return contract.Boundary{Name: name}
}

// addImpact appends file to imp, creating imp for b if it is nil.
func addImpact(imp *BoundaryImpact, b contract.Boundary, file string) *BoundaryImpact {
	if imp == nil {
		imp = &BoundaryImpact{Name: b.Name, Rule: b.Rule}
	}
	imp.Files = append(imp.Files, file)
	return imp
}

func cleanPlanPaths(files []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(files))
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		slashed := filepath.ToSlash(f)
		if path.IsAbs(slashed) || filepath.IsAbs(f) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidPlanPath, f)
		}
		clean := path.Clean(slashed)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("%w: %q", ErrInvalidPlanPath, f)
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoPlannedFiles
	}
	slices.Sort(out)
	return out, nil
}

// checkWithinRoot returns ErrInvalidPlanPath for a file whose deepest
// existing ancestor (the file itself, if it exists) resolves through a
// symlink to a place outside root. Files that do not exist yet are allowed
// as long as the directory they would be created in is inside root.
func checkWithinRoot(root string, files []string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolving %q: %w", root, err)
	}
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		for {
			if _, err := os.Lstat(p); err == nil {
				break
			}
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			p = parent
		}
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			// A dangling link cannot be checked; refuse it.
			return fmt.Errorf("%w: %q: %w", ErrInvalidPlanPath, f, err)
		}
		rel, err := filepath.Rel(realRoot, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: %q resolves outside the repository", ErrInvalidPlanPath, f)
		}
	}
	return nil
}

// shellQuote quotes s for a POSIX shell unless it is made only of
// characters that need no quoting.
func shellQuote(s string) string {
	isSafe := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./-+=@%:,", r)
	}
	safe := s != "" && strings.IndexFunc(s, func(r rune) bool { return !isSafe(r) }) < 0
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin shell-quotes each of args (relative paths) and joins them with
// spaces. A path starting with "-" gets a "./" prefix so no command reads
// it as an option.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if strings.HasPrefix(a, "-") {
			a = "./" + a
		}
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// enclosingModule returns the Path of the deepest module containing file.
func enclosingModule(file string, modules []discovery.GoModule) string {
	best := ""
	bestLen := -1
	for _, m := range modules {
		p := path.Clean(filepath.ToSlash(m.Path))
		if p == "." {
			if bestLen < 0 {
				best, bestLen = ".", 0
			}
			continue
		}
		if (file == p || strings.HasPrefix(file, p+"/")) && len(p) > bestLen {
			best, bestLen = p, len(p)
		}
	}
	return best
}

// pathCovered reports whether file equals, or sits under, one of paths.
func pathCovered(file string, paths []string) bool {
	for _, p := range paths {
		p = strings.TrimSuffix(path.Clean(filepath.ToSlash(p)), "/")
		if p == "." || file == p || strings.HasPrefix(file, p+"/") {
			return true
		}
	}
	return false
}

func rollbackFor(repo discovery.Repository, files []PlannedFile) Rollback {
	var edited, created []string
	for _, f := range files {
		if f.Exists {
			edited = append(edited, f.Path)
		} else {
			created = append(created, f.Path)
		}
	}
	if !repo.IsGitRepo {
		return Rollback{
			Strategy: "journal",
			Steps: []string{
				"not a git repository: apply the change with patchapply.Apply so its journal can restore every file (patchapply.Rollback)",
			},
		}
	}
	steps := []string{}
	if repo.Dirty {
		steps = append(steps, "the working tree already has uncommitted changes: work in a separate git worktree (git worktree add) so rolling back cannot touch them")
	} else {
		steps = append(steps, "make the change in a separate git worktree or on its own branch")
	}
	if len(edited) > 0 {
		steps = append(steps, "restore edited files: git --literal-pathspecs restore --source=HEAD -- "+shellJoin(edited))
	}
	if len(created) > 0 {
		steps = append(steps, "remove new files (deleting needs approval if they were not created in this session): "+shellJoin(created))
	}
	steps = append(steps, "once committed, undo with git revert <commit> rather than rewriting history")
	return Rollback{Strategy: "git", Steps: steps}
}

func declaredChecks(decls []contract.CheckDecl) []CheckView {
	out := make([]CheckView, 0, len(decls))
	for _, d := range decls {
		out = append(out, CheckView{Name: d.Name, Command: d.Command, Reason: d.Reason, RequiredTool: d.RequiredTool, Networked: d.Networked})
	}
	return out
}

func plannedChecks(specs []verify.CheckSpec, root string) []CheckView {
	out := make([]CheckView, 0, len(specs))
	for _, s := range specs {
		dir := ""
		if s.Dir != "" {
			if rel, err := filepath.Rel(root, s.Dir); err == nil && rel != "." {
				dir = filepath.ToSlash(rel)
			} else if err != nil {
				dir = s.Dir
			}
		}
		out = append(out, CheckView{
			Name: s.Name, Command: s.Command, Category: string(s.Category), Reason: s.Reason,
			RequiredTool: s.RequiredTool, Networked: s.Networked, Dir: dir,
		})
	}
	return out
}

func protectedWithContract(paths []string) []string {
	out := append([]string{}, paths...)
	if !slices.Contains(out, contract.FileName) {
		out = append(out, contract.FileName)
	}
	return out
}

// missingTools returns the required tools that are not on PATH. A tool
// discovery already probed uses its result; any other required tool is
// looked up with exec.LookPath, which never runs it.
func missingTools(required []string, tools []discovery.ToolStatus) []string {
	present := map[string]bool{}
	known := map[string]bool{}
	for _, t := range tools {
		known[t.Name] = true
		present[t.Name] = t.Present
	}
	out := []string{}
	for _, r := range required {
		if known[r] {
			if !present[r] {
				out = append(out, r)
			}
			continue
		}
		if _, err := exec.LookPath(r); err != nil {
			out = append(out, r)
		}
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
