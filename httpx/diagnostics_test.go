package httpx_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/httpx"
	"github.com/mediusfy/modulex/workerpool"
)

type diagnosticsBody struct {
	State        string                      `json:"state"`
	HealthStatus []modulex.CheckResult       `json:"health_status"`
	Readiness    []modulex.CheckResult       `json:"readiness_status"`
	WorkerPools  []workerpool.ProcessorStats `json:"worker_pools"`
}

func TestDiagnosticsHandler(t *testing.T) {
	tests := []struct {
		name      string
		opts      func(*workerpool.Monitor) []httpx.DiagnosticsOption
		wantError string
		wantPools int
	}{
		{
			name:      "defaults redact errors and omit pools",
			opts:      func(*workerpool.Monitor) []httpx.DiagnosticsOption { return nil },
			wantError: "",
		},
		{
			name: "check errors and pools on request",
			opts: func(m *workerpool.Monitor) []httpx.DiagnosticsOption {
				return []httpx.DiagnosticsOption{
					httpx.WithDiagnosticsCheckErrors(),
					httpx.WithDiagnosticsCheckTimeout(time.Second),
					httpx.WithWorkerPools(m),
					httpx.WithDiagnosticsLogger(nil),
				}
			},
			wantError: "db down",
			wantPools: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := newTestManager(t)
			require.NoError(t, mgr.RegisterHealthCheck("db", func(context.Context) error { return errors.New("db down") }))
			require.NoError(t, mgr.RegisterReadinessCheck("ready", func(context.Context) error { return nil }))

			mon := workerpool.NewMonitor()
			pool, err := workerpool.New(workerpool.Options{Workers: 1, Name: "orders", Monitor: mon})
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close(context.Background()) })

			rec := httptest.NewRecorder()
			httpx.DiagnosticsHandler(mgr, tt.opts(mon)...).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/modulex", nil))

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			var body diagnosticsBody
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, "configuring", body.State)
			require.Len(t, body.HealthStatus, 1)
			assert.Equal(t, modulex.CheckStatusFail, body.HealthStatus[0].Status)
			assert.Equal(t, tt.wantError, body.HealthStatus[0].Error)
			require.Len(t, body.Readiness, 1)
			assert.Equal(t, modulex.CheckStatusPass, body.Readiness[0].Status)
			assert.Len(t, body.WorkerPools, tt.wantPools)
		})
	}
}

func TestDiagnosticsHandlerNilProvider(t *testing.T) {
	rec := httptest.NewRecorder()
	httpx.DiagnosticsHandler(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/modulex", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
