package httpx_test

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/httpx"
)

func TestNewServerModule(t *testing.T) {
	t.Run("builds handler from manager and serves requests", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())

		mgr := newTestManager(t)
		require.NoError(t, mgr.RegisterHealthCheck("self", func(context.Context) error { return nil }))

		var capturedReadHeaderTimeout time.Duration
		mod := httpx.NewServerModule(
			"http-api",
			addr,
			func(m *modulex.Manager) http.Handler {
				mux := http.NewServeMux()
				mux.Handle("/healthz", httpx.HealthHandler(m))
				return mux
			},
			2*time.Second,
			httpx.WithDependsOn("dep-a"),
			httpx.WithReadHeaderTimeout(3*time.Second),
			httpx.WithServerConfig(func(s *http.Server) {
				capturedReadHeaderTimeout = s.ReadHeaderTimeout
			}),
		)

		assert.Equal(t, "http-api", mod.Name())
		assert.Equal(t, []string{"dep-a"}, mod.DependsOn())

		dep := modulex.StartFunc("dep-a", func(context.Context) error { return nil })
		require.NoError(t, mgr.RegisterModule(dep))
		require.NoError(t, mgr.RegisterModule(mod))

		require.NoError(t, mgr.InitModules(context.Background()))
		require.NoError(t, mgr.StartModules(context.Background()))
		assert.Equal(t, 3*time.Second, capturedReadHeaderTimeout)

		client := &http.Client{Timeout: time.Second}
		require.Eventually(t, func() bool {
			resp, reqErr := client.Get("http://" + addr + "/healthz")
			if reqErr != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			return resp.StatusCode == http.StatusOK
		}, 2*time.Second, 10*time.Millisecond)
		client.CloseIdleConnections()

		require.NoError(t, mgr.StopModules(context.Background()))
	})

	t.Run("nil buildHandler fails Init", func(t *testing.T) {
		mgr := newTestManager(t)
		mod := httpx.NewServerModule("http-api", "127.0.0.1:0", nil, time.Second)
		require.NoError(t, mgr.RegisterModule(mod))

		err := mgr.InitModules(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, httpx.ErrNilHandlerBuilder)
	})
}
