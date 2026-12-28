package modulex_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
)

type customBaseModule struct {
	modulex.BaseModule
	inited bool
}

func (m *customBaseModule) Init(context.Context, modulex.Registry) error {
	m.inited = true
	return nil
}

func TestBaseModule(t *testing.T) {
	t.Run("satisfies Module, Starter, and Stopper with no-op defaults", func(t *testing.T) {
		var mod modulex.BaseModule
		mod.ModuleName = "base-mod"
		mod.Deps = []string{"dep-a", "dep-b"}

		var m modulex.Module = mod
		var starter modulex.Starter = mod
		var stopper modulex.Stopper = mod

		assert.Equal(t, "base-mod", m.Name())
		assert.Equal(t, []string{"dep-a", "dep-b"}, m.DependsOn())
		assert.NoError(t, m.Init(context.Background(), nil))
		assert.NoError(t, starter.Start(context.Background()))
		assert.NoError(t, stopper.Stop(context.Background()))
	})

	t.Run("embedded struct works with Manager lifecycle", func(t *testing.T) {
		mgr, err := modulex.NewManager(modulex.WithLogger(slog.New(slog.DiscardHandler)))
		require.NoError(t, err)

		mod := &customBaseModule{
			BaseModule: modulex.BaseModule{ModuleName: "custom"},
		}
		require.NoError(t, mgr.RegisterModule(mod))
		require.NoError(t, mgr.InitModules(context.Background()))
		require.NoError(t, mgr.StartModules(context.Background()))
		require.NoError(t, mgr.StopModules(context.Background()))

		assert.True(t, mod.inited)
	})
}

func TestStartFunc(t *testing.T) {
	tests := []struct {
		name    string
		deps    []string
		fnErr   error
		nilFn   bool
		wantErr bool
	}{
		{
			name: "runs start function after dependency",
			deps: []string{"dep-a"},
		},
		{
			name:    "propagates start error",
			fnErr:   errors.New("boom"),
			wantErr: true,
		},
		{
			name:  "nil function is a no-op",
			nilFn: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr, err := modulex.NewManager(modulex.WithLogger(slog.New(slog.DiscardHandler)))
			require.NoError(t, err)

			var order []string
			if len(tt.deps) > 0 {
				dep := modulex.StartFunc(tt.deps[0], func(context.Context) error {
					order = append(order, tt.deps[0])
					return nil
				})
				require.NoError(t, mgr.RegisterModule(dep))
			}

			var fn func(context.Context) error
			if !tt.nilFn {
				fn = func(context.Context) error {
					order = append(order, "target")
					return tt.fnErr
				}
			}

			mod := modulex.StartFunc("target", fn, tt.deps...)
			assert.Equal(t, "target", mod.Name())
			assert.Equal(t, tt.deps, mod.DependsOn())

			require.NoError(t, mgr.RegisterModule(mod))
			require.NoError(t, mgr.InitModules(context.Background()))

			startErr := mgr.StartModules(context.Background())
			if tt.wantErr {
				require.Error(t, startErr)
				assert.ErrorIs(t, startErr, tt.fnErr)
			} else {
				require.NoError(t, startErr)
			}
			require.NoError(t, mgr.StopModules(context.Background()))

			if len(tt.deps) > 0 && !tt.nilFn {
				assert.Equal(t, []string{tt.deps[0], "target"}, order)
			}
		})
	}
}
