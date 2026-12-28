package modulex

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/mediusfy/modulex/apperrors"
)

func registerNamedCheck(
	name string,
	check func(context.Context) error,
	mu *sync.RWMutex,
	checks map[string]func(context.Context) error,
	errInvalidName, errNil, errDuplicate apperrors.Error,
) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errInvalidName
	}
	if check == nil {
		return errNil
	}

	mu.Lock()
	defer mu.Unlock()
	if _, exists := checks[name]; exists {
		return fmt.Errorf("%w: %q", errDuplicate, name)
	}
	checks[name] = check
	return nil
}

// RegisterHealthCheck registers a health (liveness) check function under a
// unique name. check must not be nil.
func (m *Manager) RegisterHealthCheck(name string, check func(context.Context) error) error {
	return registerNamedCheck(
		name,
		check,
		&m.healthMu,
		m.healthChecks,
		ErrInvalidHealthCheckName,
		ErrHealthCheckNil,
		ErrDuplicateHealthCheck,
	)
}

// HealthChecks returns all registered health (liveness) checks.
func (m *Manager) HealthChecks() map[string]func(context.Context) error {
	m.healthMu.RLock()
	defer m.healthMu.RUnlock()
	return maps.Clone(m.healthChecks)
}

// RegisterReadinessCheck registers a readiness check function under a unique
// name. check must not be nil.
func (m *Manager) RegisterReadinessCheck(name string, check func(context.Context) error) error {
	return registerNamedCheck(
		name,
		check,
		&m.readinessMu,
		m.readinessChecks,
		ErrInvalidReadinessCheckName,
		ErrReadinessCheckNil,
		ErrDuplicateReadinessCheck,
	)
}

// ReadinessChecks returns all registered readiness checks.
func (m *Manager) ReadinessChecks() map[string]func(context.Context) error {
	m.readinessMu.RLock()
	defer m.readinessMu.RUnlock()
	return maps.Clone(m.readinessChecks)
}
