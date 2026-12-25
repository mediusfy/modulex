package modulex

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// mermaidSafeIDPattern matches a module name that is already safe to use
// verbatim as both a Mermaid node ID and an unquoted label — this is every
// name RegisterModule accepts in practice (module names are conventionally
// kebab-case or similar). Any name outside this pattern is rendered via a
// synthetic ID plus a quoted, escaped label instead (see mermaidNodeID and
// mermaidEscapeLabel), so ExportDAG's output for every already-well-formed
// module name this repository (or any known consumer) has ever used is
// byte-identical to before this safety check was added.
var mermaidSafeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// isMermaidSafeBareID reports whether name can be used verbatim as an
// unquoted Mermaid node ID and label. In addition to matching
// mermaidSafeIDPattern, it excludes the Mermaid reserved keyword "end"
// (case-insensitively), which otherwise terminates a subgraph/flowchart block
// and produces invalid Mermaid syntax.
func isMermaidSafeBareID(name string) bool {
	return mermaidSafeIDPattern.MatchString(name) && !strings.EqualFold(name, "end")
}

// mermaidNodeIDs assigns every distinct name in names a Mermaid node
// identifier, in a single pass so it can safely be called once with the
// union of every registered module's own name and every name any module's
// DependsOn references — including a dangling dependency name that does
// not correspond to a registered module. A name matching
// mermaidSafeIDPattern keeps itself as its ID; any other name gets a
// synthetic "n<counter>" identifier from a single shared, monotonically
// increasing counter, so two different unsafe names (whether both are
// registered modules, both are dangling dependency references, or one of
// each) can never collide on the same synthetic ID — unlike assigning
// synthetic IDs from each name's own, independently-scoped position (e.g.
// a sorted-module-list index for registered names and a constant sentinel
// for dangling ones), which would let two unsafe dangling names collide on
// one shared ID. The synthetic counter also skips any "n<counter>" value
// that coincides with another name's own literal safe ID (e.g. a module
// actually named "n0"): without that check, a safe literal ID and a
// synthetic ID could land on the same string and silently merge two
// distinct nodes in the rendered diagram. A module name is arbitrary,
// caller-supplied text — RegisterModule only requires it to be non-empty —
// so a name containing Mermaid syntax (e.g. "]", "-->", a newline, or an
// HTML-like sequence) must never be used as a raw node ID: doing so can
// produce malformed or misleading diagrams, or, if the resulting Mermaid
// source is ever rendered in a context that permits inline HTML/script in
// labels, worse.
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

// mermaidEscapeLabel escapes name for safe use inside a double-quoted
// Mermaid label. Mermaid decodes "#quot;"/"#lt;"/"#gt;"-style numeric/named
// character references inside quoted label text, so using them here embeds
// the literal characters as visible text rather than as Mermaid or
// (in a permissive rendering configuration) HTML/script syntax. A literal
// newline is replaced with a space, since Mermaid's grammar is line-based
// and an embedded newline would otherwise split the label across two lines
// of source, corrupting the diagram.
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
// declaration: "id[label]" for an already-safe name (byte-identical to
// ExportDAG's behavior before Mermaid-safety escaping was added), or
// "id[\"escaped label\"]" for a name containing Mermaid-significant
// characters.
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

	// allDeps collects every dependency name (registered or dangling) each
	// module declares, per module, in the same sorted order rendered below
	// — computed once here so mermaidNodeIDs can assign IDs for the full
	// set of names this call will ever reference (registered modules AND
	// any dangling dependency names) before any node/edge line is written.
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
