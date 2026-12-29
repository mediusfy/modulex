package modulex

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// runAttributed runs runFn for mod with mod marked as the active module,
// clearing the mark even if runFn panics.
func (m *Manager) runAttributed(ctx context.Context, mod Module, runFn func(context.Context, Module) error) error {
	// RegisterModule stores modules under their trimmed name; match it.
	m.setActiveModule(strings.TrimSpace(mod.Name()))
	defer m.setActiveModule("")
	return runFn(ctx, mod)
}

// setActiveModule records which module's Init or Start is running, so
// RegisterService and ResolveService can attribute calls to it. runPhase
// runs modules one at a time, so a single field is enough.
func (m *Manager) setActiveModule(name string) {
	m.attribMu.Lock()
	m.activeModule = name
	m.attribMu.Unlock()
}

// recordProvider attributes a newly registered service to the active
// module. A service registered outside a module's Init (by the composition
// root during configuration) has no providing module and is not recorded.
func (m *Manager) recordProvider(service string) {
	m.attribMu.Lock()
	defer m.attribMu.Unlock()
	if m.activeModule == "" {
		return
	}
	m.serviceProviders[service] = m.activeModule
}

// recordResolve attributes a successful service resolution to the active
// module. Resolutions outside a module's Init or Start are not recorded.
func (m *Manager) recordResolve(service string) {
	m.attribMu.Lock()
	defer m.attribMu.Unlock()
	if m.activeModule == "" {
		return
	}
	set, ok := m.moduleResolves[m.activeModule]
	if !ok {
		set = make(map[string]struct{})
		m.moduleResolves[m.activeModule] = set
	}
	set[service] = struct{}{}
}

// serviceAttribution returns, per module name, the sorted services the
// module provided and the sorted services it resolved.
func (m *Manager) serviceAttribution() (provides, resolves map[string][]string) {
	m.attribMu.Lock()
	defer m.attribMu.Unlock()

	provides = make(map[string][]string)
	for service, module := range m.serviceProviders {
		provides[module] = append(provides[module], service)
	}
	for module := range provides {
		slices.Sort(provides[module])
	}

	resolves = make(map[string][]string, len(m.moduleResolves))
	for module, set := range m.moduleResolves {
		resolves[module] = slices.Sorted(maps.Keys(set))
	}
	return provides, resolves
}
