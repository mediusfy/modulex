package disposition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteHTTPResponse(t *testing.T) {
	errBase := errors.New("db password=hunter2 unreachable")
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantBody   string
		wantLevel  string
	}{
		{name: "unmarked error is a retryable 500", err: errBase, wantStatus: http.StatusInternalServerError, wantBody: "Internal Server Error", wantLevel: "ERROR"},
		{name: "reject is 400 with its message", err: Mark(errors.New("malformed task"), Reject), wantStatus: http.StatusBadRequest, wantBody: "malformed task", wantLevel: "DEBUG"},
		{name: "unauthenticated is 401", err: Mark(errors.New("bad signature"), Unauthenticated), wantStatus: http.StatusUnauthorized, wantBody: "bad signature", wantLevel: "DEBUG"},
		{name: "method not allowed is 405", err: Mark(errors.New("method not allowed"), MethodNotAllowed), wantStatus: http.StatusMethodNotAllowed, wantBody: "method not allowed", wantLevel: "DEBUG"},
		{name: "mark survives wrapping", err: fmt.Errorf("parsing: %w", Mark(errors.New("bad json"), Reject)), wantStatus: http.StatusBadRequest, wantBody: "parsing: bad json", wantLevel: "DEBUG"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			rec := httptest.NewRecorder()

			WriteHTTPResponse(context.Background(), rec, log, tt.err, "delivery", "d-1")

			if rec.Code != tt.wantStatus {
				t.Fatalf("status %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tt.wantBody {
				t.Fatalf("body %q, want %q", got, tt.wantBody)
			}
			if !strings.Contains(logs.String(), "level="+tt.wantLevel) || !strings.Contains(logs.String(), "delivery=d-1") {
				t.Fatalf("log %q missing level=%s or the extra attribute", logs.String(), tt.wantLevel)
			}
		})
	}
}

func TestMark(t *testing.T) {
	if Mark(nil, Reject) != nil {
		t.Fatal("Mark(nil) must stay nil")
	}
	sentinel := errors.New("sentinel")
	err := Mark(sentinel, Reject)
	if !errors.Is(err, sentinel) {
		t.Fatal("marked error must still match its cause with errors.Is")
	}
	if err.Error() != sentinel.Error() {
		t.Fatalf("message %q, want %q", err.Error(), sentinel.Error())
	}
	if got := Of(Mark(err, Unauthenticated)); got != Unauthenticated {
		t.Fatalf("outermost mark should win, got %v", got)
	}
}
