package modulex_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
)

// TestModuleContractServiceAttribution asserts ModuleContract reports, per
// module, the services it registered and resolved during Init (including
// through the typed Provide/Resolve helpers), and leaves services registered
// by the composition root unattributed.
func TestModuleContractServiceAttribution(t *testing.T) {
	t.Parallel()

	storeKey := modulex.NewKey[string]("store")
	clockKey := modulex.NewKey[int]("clock")

	manager := newTestManager(nil)
	require.NoError(t, manager.RegisterService("config", "root-provided"))
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{
		name: "storage",
		onInit: func(reg modulex.Registry) {
			require.NoError(t, modulex.Provide(reg, storeKey, "db"))
			require.NoError(t, modulex.Provide(reg, clockKey, 1))
			_, err := reg.ResolveService("config")
			require.NoError(t, err)
		},
	})))
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{
		name: "billing",
		deps: []string{"storage"},
		onInit: func(reg modulex.Registry) {
			_, err := modulex.Resolve(reg, storeKey)
			require.NoError(t, err)
			_, err = reg.ResolveService("config")
			require.NoError(t, err)
			// A failed lookup is not a resolution.
			_, err = reg.ResolveService("missing")
			require.ErrorIs(t, err, modulex.ErrServiceNotFound)
		},
	})))
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{name: "idle"})))

	before, err := json.Marshal(manager.ModuleContract())
	require.NoError(t, err)
	assert.NotContains(t, string(before), "provides", "nothing is attributed before InitModules")
	assert.NotContains(t, string(before), "resolves")

	require.NoError(t, manager.InitModules(context.Background()))

	// A lookup outside any module's Init or Start is not attributed.
	_, err = manager.ResolveService("store")
	require.NoError(t, err)

	contract := manager.ModuleContract()
	require.Len(t, contract.Modules, 3)

	byName := map[string]modulex.ModuleContractEntry{}
	for _, e := range contract.Modules {
		byName[e.Name] = e
	}
	assert.Equal(t, []string{"clock", "store"}, byName["storage"].Provides)
	assert.Equal(t, []string{"config"}, byName["storage"].Resolves)
	assert.Empty(t, byName["billing"].Provides)
	assert.Equal(t, []string{"config", "store"}, byName["billing"].Resolves)
	assert.Empty(t, byName["idle"].Provides)
	assert.Empty(t, byName["idle"].Resolves)

	first, err := json.Marshal(contract)
	require.NoError(t, err)
	again, err := json.Marshal(manager.ModuleContract())
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Contains(t, string(first), `{"name":"idle","depends_on":[]}`, "empty attribution is omitted")
}

// TestModuleContractAttributesStartResolves asserts a lookup made during a
// module's Start is attributed to that module.
func TestModuleContractAttributesStartResolves(t *testing.T) {
	t.Parallel()

	manager := newTestManager(nil)
	require.NoError(t, manager.RegisterService("clock", "root"))
	var reg modulex.Registry
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{
		name:   "worker",
		onInit: func(r modulex.Registry) { reg = r },
		onStart: func() {
			_, err := reg.ResolveService("clock")
			require.NoError(t, err)
		},
	})))

	require.NoError(t, manager.InitModules(context.Background()))
	assert.Empty(t, manager.ModuleContract().Modules[0].Resolves)
	require.NoError(t, manager.StartModules(context.Background()))
	t.Cleanup(func() { _ = manager.StopModules(context.Background()) })

	assert.Equal(t, []string{"clock"}, manager.ModuleContract().Modules[0].Resolves)
}

// TestModuleContractAttributionClearedAfterInitPanic asserts a panicking
// Init does not leave its module marked active, so a later lookup is not
// attributed to it.
func TestModuleContractAttributionClearedAfterInitPanic(t *testing.T) {
	t.Parallel()

	manager := newTestManager(nil)
	require.NoError(t, manager.RegisterService("clock", "root"))
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{
		name:   "boom",
		onInit: func(modulex.Registry) { panic("init exploded") },
	})))

	require.Panics(t, func() { _ = manager.InitModules(context.Background()) })

	_, err := manager.ResolveService("clock")
	require.NoError(t, err)
	assert.Empty(t, manager.ModuleContract().Modules[0].Resolves)
}

// TestDiagnosticsWithChecks covers every CheckResult status, the default
// redaction of error text, IncludeErrors, and that plain Diagnostics never
// runs checks.
func TestDiagnosticsWithChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		includeErrors bool
		wantErrors    map[string]string
	}{
		{
			name:       "errors redacted by default",
			wantErrors: map[string]string{"db": "", "boom": "", "slow": "", "ok": ""},
		},
		{
			name:          "errors included on request",
			includeErrors: true,
			wantErrors: map[string]string{
				"db":   "dial tcp 10.0.0.1:5432: refused",
				"boom": "panic: kaboom",
				"ok":   "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(nil)
			ran := false
			require.NoError(t, manager.RegisterHealthCheck("ok", func(context.Context) error {
				ran = true
				return nil
			}))
			require.NoError(t, manager.RegisterHealthCheck("db", func(context.Context) error {
				return errors.New("dial tcp 10.0.0.1:5432: refused")
			}))
			require.NoError(t, manager.RegisterHealthCheck("boom", func(context.Context) error {
				panic("kaboom")
			}))
			require.NoError(t, manager.RegisterReadinessCheck("slow", func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}))

			plain := manager.Diagnostics()
			assert.False(t, ran, "Diagnostics must not run checks")
			assert.Nil(t, plain.HealthStatus)
			assert.Nil(t, plain.ReadinessStatus)
			b, err := json.Marshal(plain)
			require.NoError(t, err)
			assert.NotContains(t, string(b), "health_status")

			d := manager.DiagnosticsWithChecks(context.Background(), modulex.CheckDiagnosticsOptions{
				Timeout:       50 * time.Millisecond,
				IncludeErrors: tt.includeErrors,
			})
			assert.True(t, ran)

			require.Len(t, d.HealthStatus, 3)
			assert.Equal(t, "boom", d.HealthStatus[0].Name)
			assert.Equal(t, modulex.CheckStatusPanic, d.HealthStatus[0].Status)
			assert.Equal(t, "db", d.HealthStatus[1].Name)
			assert.Equal(t, modulex.CheckStatusFail, d.HealthStatus[1].Status)
			assert.Equal(t, "ok", d.HealthStatus[2].Name)
			assert.Equal(t, modulex.CheckStatusPass, d.HealthStatus[2].Status)

			require.Len(t, d.ReadinessStatus, 1)
			assert.Equal(t, modulex.CheckStatusTimeout, d.ReadinessStatus[0].Status)
			assert.GreaterOrEqual(t, d.ReadinessStatus[0].DurationNs, 50*time.Millisecond)

			for _, r := range append(d.HealthStatus, d.ReadinessStatus...) {
				want, ok := tt.wantErrors[r.Name]
				if !ok {
					assert.NotEmpty(t, r.Error, "check %q", r.Name)
					continue
				}
				assert.Equal(t, want, r.Error, "check %q", r.Name)
			}
		})
	}
}

// TestDiagnosticsWithChecksNoChecks asserts an empty manager reports empty,
// non-nil status lists.
func TestDiagnosticsWithChecksNoChecks(t *testing.T) {
	t.Parallel()

	d := newTestManager(nil).DiagnosticsWithChecks(context.Background(), modulex.CheckDiagnosticsOptions{})
	assert.Equal(t, []modulex.CheckResult{}, d.HealthStatus)
	assert.Equal(t, []modulex.CheckResult{}, d.ReadinessStatus)
}

// TestDiagnosticsWithChecksSeparatesHealthAndReadiness asserts a readiness
// check is never answered by a still-running health check of the same name.
func TestDiagnosticsWithChecksSeparatesHealthAndReadiness(t *testing.T) {
	t.Parallel()

	manager := newTestManager(nil)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	require.NoError(t, manager.RegisterHealthCheck("db", func(context.Context) error {
		<-release // ignores its context, so it is still running after its timeout
		return nil
	}))
	require.NoError(t, manager.RegisterReadinessCheck("db", func(context.Context) error { return nil }))

	d := manager.DiagnosticsWithChecks(context.Background(), modulex.CheckDiagnosticsOptions{Timeout: 20 * time.Millisecond})
	require.Len(t, d.HealthStatus, 1)
	assert.Equal(t, modulex.CheckStatusTimeout, d.HealthStatus[0].Status)
	require.Len(t, d.ReadinessStatus, 1)
	assert.Equal(t, modulex.CheckStatusPass, d.ReadinessStatus[0].Status, "readiness must run its own check, not join the health one")
}

func TestDiagnosticsWithChecksRunsHealthAndReadinessConcurrently(t *testing.T) {
	t.Parallel()

	manager := newTestManager(nil)
	require.NoError(t, manager.RegisterHealthCheck("slow", func(ctx context.Context) error {
		<-ctx.Done() // uses up the caller's whole deadline
		return ctx.Err()
	}))
	require.NoError(t, manager.RegisterReadinessCheck("ready", func(ctx context.Context) error {
		return ctx.Err() // passes only if started before the deadline
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	d := manager.DiagnosticsWithChecks(ctx, modulex.CheckDiagnosticsOptions{Timeout: 5 * time.Second})
	require.Len(t, d.ReadinessStatus, 1)
	assert.Equal(t, modulex.CheckStatusPass, d.ReadinessStatus[0].Status,
		"readiness must not wait for a slow health check to use up the deadline")
	require.Len(t, d.HealthStatus, 1)
	assert.NotEqual(t, modulex.CheckStatusPass, d.HealthStatus[0].Status)
}

// TestModuleContractAttributionTrimsModuleName asserts a module whose Name
// has surrounding spaces is attributed under the trimmed name it is
// registered with.
func TestModuleContractAttributionTrimsModuleName(t *testing.T) {
	t.Parallel()

	manager := newTestManager(nil)
	require.NoError(t, manager.RegisterModule(newMockModule(t, mockModuleConfig{
		name: " billing ",
		onInit: func(reg modulex.Registry) {
			require.NoError(t, reg.RegisterService("ledger", 1))
		},
	})))
	require.NoError(t, manager.InitModules(context.Background()))

	contract := manager.ModuleContract()
	require.Len(t, contract.Modules, 1)
	assert.Equal(t, "billing", contract.Modules[0].Name)
	assert.Equal(t, []string{"ledger"}, contract.Modules[0].Provides)
}
