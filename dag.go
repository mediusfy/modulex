package modulex

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// mermaidSafeIDPattern matches a module name that is safe to use verbatim
// as both a Mermaid node ID and an unquoted label, which covers the usual
// kebab-case names; their output is unchanged by the escaping. Any other
// name gets a synthetic ID and a quoted, escaped label (see mermaidNodeIDs
// and mermaidEscapeLabel).
var mermaidSafeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// isMermaidSafeBareID reports whether name can be used verbatim as an
// unquoted Mermaid node ID and label. In addition to matching
// mermaidSafeIDPattern, it excludes the Mermaid reserved keyword "end"
// (case-insensitively), which otherwise terminates a subgraph/flowchart block
// and produces invalid Mermaid syntax.
func isMermaidSafeBareID(name string) bool {
	return mermaidSafeIDPattern.MatchString(name) && !strings.EqualFold(name, "end")
}

// mermaidNodeIDs assigns a Mermaid node ID to every distinct name in names,
// which should hold every registered module name and every name in any
// DependsOn, dangling ones included. A safe name (see isMermaidSafeBareID)
// is its own ID. Any other name gets a synthetic "n<counter>" ID from one
// shared counter, so no two unsafe names collide, and the counter skips
// values taken by a safe name (a module named "n0"), so no two nodes
// merge. Do not derive synthetic IDs per name (a sort index, a fixed
// sentinel for dangling names): two unsafe dangling names would collide.
// Module names are arbitrary text, so an unsafe name is never used as a
// raw ID: Mermaid syntax in it ("]", "-->", a newline, HTML) would corrupt
// the diagram.
func mermaidNodeIDs(names []string) map[string]string {
	reservedSafeIDs := make(map[string]bool, len(names))
	for _, name := range names {
		if isMermaidSafeBareID(name) {
			reservedSafeIDs[name] = true
		}
	}

	ids := make(map[string]string, len(names))
	counter := 0
	for _, name := range names {
		if _, exists := ids[name]; exists {
			continue
		}
		if isMermaidSafeBareID(name) {
			ids[name] = name
			continue
		}
		candidate := fmt.Sprintf("n%d", counter)
		for reservedSafeIDs[candidate] {
			counter++
			candidate = fmt.Sprintf("n%d", counter)
		}
		ids[name] = candidate
		counter++
	}
	return ids
}

// mermaidEscapeLabel escapes name for use inside a double-quoted Mermaid
// label. Mermaid decodes entity codes such as "#quot;" and "#lt;" in quoted
// labels, so the characters show as text rather than as Mermaid syntax,
// or as HTML/script where a renderer allows HTML in labels. Newlines become spaces because Mermaid's grammar is line-based.
func mermaidEscapeLabel(name string) string {
	replacer := strings.NewReplacer(
		`"`, "#quot;",
		"<", "#lt;",
		">", "#gt;",
		"\n", " ",
		"\r", " ",
	)
	return replacer.Replace(name)
}

// mermaidNode renders one module name as a Mermaid flowchart node
// declaration: "id[label]" for a safe name, or "id[\"escaped label\"]" for
// a name containing Mermaid-significant characters.
func mermaidNode(id, name string) string {
	if isMermaidSafeBareID(name) {
		return fmt.Sprintf("%s[%s]", id, name)
	}
	return fmt.Sprintf("%s[%q]", id, mermaidEscapeLabel(name))
}

// ExportDAG returns a Mermaid-compatible DAG visualization of the registered modules.
func (m *Manager) ExportDAG() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.modules))
	for name := range m.modules {
		names = append(names, name)
	}
	sort.Strings(names)

	// Collect each module's sorted dependency names (dangling ones too)
	// first, so mermaidNodeIDs sees every name before any line is written.
	allDeps := make(map[string][]string, len(names))
	idInputs := append([]string(nil), names...)
	for _, name := range names {
		deps := append([]string(nil), m.modules[name].DependsOn()...)
		sort.Strings(deps)
		var trimmed []string
		for _, dep := range deps {
			depName := strings.TrimSpace(dep)
			if depName == "" {
				continue
			}
			trimmed = append(trimmed, depName)
			idInputs = append(idInputs, depName)
		}
		allDeps[name] = trimmed
	}
	ids := mermaidNodeIDs(idInputs)

	var sb strings.Builder
	sb.WriteString("graph TD\n")
	for _, name := range names {
		fmt.Fprintf(&sb, "    %s\n", mermaidNode(ids[name], name))
		for _, depName := range allDeps[name] {
			fmt.Fprintf(&sb, "    %s --> %s\n", ids[name], ids[depName])
		}
	}
	return sb.String()
}

// sortModules performs a topological sort on registered modules.
// It returns an ordered slice of modules or an error if a circular dependency,
// missing dependency, or self-dependency is detected.
//
// Independent modules are processed in registration order, which provides a
// deterministic tie-break when multiple valid orderings exist.
func (m *Manager) sortModules() ([]Module, error) {
	ts := &topoSorter{
		modules: m.modules,
		state:   make(map[string]visitState),
	}
	for _, name := range m.moduleOrder {
		if ts.state[name] == stateUnvisited {
			if err := ts.visit(name); err != nil {
				return nil, err
			}
		}
	}
	return ts.order, nil
}

// visitState tracks a module's progress through the depth-first traversal
// performed by topoSorter.
type visitState int

const (
	stateUnvisited visitState = iota
	stateVisiting
	stateVisited
)

// topoSorter is the depth-first traversal state for Manager.sortModules.
type topoSorter struct {
	modules map[string]Module
	state   map[string]visitState
	order   []Module
	path    []string
}

// cycleError builds the circular-dependency error for name, which is already
// on the current path.
func (ts *topoSorter) cycleError(name string) error {
	cycleStart := 0
	for i, n := range ts.path {
		if n == name {
			cycleStart = i
			break
		}
	}
	cycle := append(append([]string(nil), ts.path[cycleStart:]...), name)
	return fmt.Errorf("%w: %s", ErrCircularDependency, strings.Join(cycle, " -> "))
}

// visit emits name's dependencies and then name itself into ts.order.
func (ts *topoSorter) visit(name string) error {
	switch ts.state[name] {
	case stateVisiting:
		return ts.cycleError(name)
	case stateVisited:
		return nil
	default:
		// stateUnvisited proceeds to traverse dependencies below.
	}

	mod, exists := ts.modules[name]
	if !exists {
		return fmt.Errorf("%w: %q", ErrDependencyNotFound, name)
	}

	ts.state[name] = stateVisiting
	ts.path = append(ts.path, name)
	defer func() {
		ts.path = ts.path[:len(ts.path)-1]
		ts.state[name] = stateVisited
	}()

	for _, depName := range mod.DependsOn() {
		if err := ts.visitDependency(name, strings.TrimSpace(depName)); err != nil {
			return err
		}
	}

	ts.order = append(ts.order, mod)
	return nil
}

// visitDependency validates one declared dependency of name and visits it.
func (ts *topoSorter) visitDependency(name, depName string) error {
	switch depName {
	case "":
		return fmt.Errorf("%w: module %q has an empty dependency name", ErrInvalidDependencyName, name)
	case name:
		return fmt.Errorf("%w: %q", ErrSelfDependency, name)
	}
	return ts.visit(depName)
}
