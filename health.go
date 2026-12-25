package modulex

import (
	"context"
	"fmt"
	"strings"
)

// RegisterHealthCheck registers a health (liveness) check function under a
// unique name. check must not be nil.
func (m *Manager) RegisterHealthCheck(name string, check func(context.Context) error) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrInvalidHealthCheckName
	}
	if check == nil {
		return ErrHealthCheckNil
	}

	m.healthMu.Lock()
	defer m.healthMu.Unlock()
	if _, exists := m.healthChecks[name]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateHealthCheck, name)
	}
	m.healthChecks[name] = check
	return nil
}

// HealthChecks returns all registered health (liveness) checks.
func (m *Manager) HealthChecks() map[string]func(context.Context) error {
	m.healthMu.RLock()
	defer m.healthMu.RUnlock()
	checks := make(map[string]func(context.Context) error, len(m.healthChecks))
	for k, v := range m.healthChecks {
		checks[k] = v
	}
	return checks
}

// RegisterReadinessCheck registers a readiness check function under a unique
// name. check must not be nil.
func (m *Manager) RegisterReadinessCheck(name string, check func(context.Context) error) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrInvalidReadinessCheckName
	}
	if check == nil {
		return ErrReadinessCheckNil
	}

	m.readinessMu.Lock()
	defer m.readinessMu.Unlock()
	if _, exists := m.readinessChecks[name]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateReadinessCheck, name)
	}
	m.readinessChecks[name] = check
	return nil
}

// ReadinessChecks returns all registered readiness checks.
func (m *Manager) ReadinessChecks() map[string]func(context.Context) error {
	m.readinessMu.RLock()
	defer m.readinessMu.RUnlock()
	checks := make(map[string]func(context.Context) error, len(m.readinessChecks))
	for k, v := range m.readinessChecks {
		checks[k] = v
	}
	return checks
}
