package modulex

import (
	"fmt"
	"log/slog"
	"reflect"
	"strings"
)

// RegisterModule registers a feature module in the manager.
// Modules should be registered before calling InitModules.
//
// Registration is rejected if the module is nil, its name is empty, another
// module with the same name is already registered, or initialization has
// already started. Independent modules preserve their registration order as
// the deterministic tie-break during topological sorting.
func (m *Manager) RegisterModule(mod Module) error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.state != StateConfiguring {
		return fmt.Errorf("%w: cannot register module while in %q state", ErrRegistryLocked, m.state)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if mod == nil {
		return ErrModuleNil
	}

	name := strings.TrimSpace(mod.Name())
	if name == "" {
		return ErrInvalidModuleName
	}
	if _, exists := m.modules[name]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateModule, name)
	}

	m.modules[name] = mod
	m.moduleOrder = append(m.moduleOrder, name)
	return nil
}

// isNilServiceValue reports whether svc is nil, either literally (the
// interface{} itself is nil) or because it wraps a typed-nil pointer,
// interface, map, slice, channel, or function value. A literal `svc == nil`
// comparison only catches the first case: a non-nil interface{} that wraps a
// nil concrete value (e.g. RegisterService("x", (*T)(nil))) compares != nil
// under Go's interface-equality rules, even though dereferencing the
// underlying value would panic exactly as a fully-nil svc would.
func isNilServiceValue(svc any) bool {
	if svc == nil {
		return true
	}
	v := reflect.ValueOf(svc)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return v.IsNil()
	default:
		return false
	}
}

// RegisterService implements Registry. It registers a service instance to the service locator.
// Registration is only permitted before InitModules has completed.
func (m *Manager) RegisterService(name string, svc any) error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.state != StateConfiguring && m.state != StateInitializing {
		return fmt.Errorf("%w: cannot register service while in %q state", ErrRegistryLocked, m.state)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	name = strings.TrimSpace(name)
	if name == "" {
		return ErrInvalidServiceName
	}
	if isNilServiceValue(svc) {
		return ErrServiceNil
	}
	if _, exists := m.services[name]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateService, name)
	}

	m.services[name] = svc
	m.recordProvider(name)
	m.loggerCtx.Info("registered service", slog.String(logKeyService, name))
	return nil
}

// ResolveService implements Registry. It retrieves a registered service by its identifier.
func (m *Manager) ResolveService(name string) (any, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrInvalidServiceName
	}

	m.mu.RLock()
	svc, ok := m.services[name]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrServiceNotFound, name)
	}
	m.recordResolve(name)
	return svc, nil
}
