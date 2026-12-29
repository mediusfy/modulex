package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReleaseFromEnvAndVersion(t *testing.T) {
	t.Setenv("RELEASE_VERSION", "2026.12.29-abc1234")
	t.Setenv("RELEASE_SHA", "abc1234def")
	t.Setenv("RELEASE_VARIANT", "")
	rel := ReleaseFromEnv("worker")
	want := Release{Service: "worker", Version: "2026.12.29-abc1234", SHA: "abc1234def"}
	if rel != want {
		t.Fatalf("ReleaseFromEnv() = %+v, want %+v", rel, want)
	}

	mux := http.NewServeMux()
	AddVersion(mux, rel)
	tests := []struct {
		method string
		status int
	}{
		{http.MethodGet, http.StatusOK},
		{http.MethodPost, http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tt.method, "/version", nil))
			if rec.Code != tt.status {
				t.Fatalf("%s /version = %d, want %d", tt.method, rec.Code, tt.status)
			}
			if tt.status != http.StatusOK {
				return
			}
			var got Release
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got != rel {
				t.Errorf("body = %s (%v), want %+v", rec.Body.String(), err, rel)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
		})
	}
}

func TestWithRelease(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	tests := []struct {
		name, version, want string
	}{
		{"version set", "2026.12.29-abc1234", "2026.12.29-abc1234"},
		{"no version, no header", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WithRelease(ok, Release{Version: tt.version}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
			if got := rec.Header().Get("X-Release"); got != tt.want {
				t.Errorf("X-Release = %q, want %q", got, tt.want)
			}
			if rec.Code != http.StatusNoContent {
				t.Errorf("status = %d, inner handler not called", rec.Code)
			}
		})
	}
}

func TestHealthMuxServesVersion(t *testing.T) {
	current = Release{Service: "receiver", Version: "v"}
	t.Cleanup(func() { current = Release{} })
	rec := httptest.NewRecorder()
	HealthMux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"service":"receiver","version":"v","sha":"","variant":""}` {
		t.Errorf("GET /version = %d %s", rec.Code, rec.Body.String())
	}
}
