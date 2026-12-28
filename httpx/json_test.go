package httpx_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex/httpx"
)

type decodePayload struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func TestWriteJSON(t *testing.T) {
	t.Run("writes status, content type, and JSON body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/items", nil)

		httpx.WriteJSON(rec, req, nil, http.StatusCreated, map[string]string{"id": "123"})

		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var got map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, map[string]string{"id": "123"}, got)
	})

	t.Run("logs warning on encode failure with nil request", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		rec := httptest.NewRecorder()

		// Channels cannot be JSON-encoded.
		httpx.WriteJSON(rec, nil, logger, http.StatusOK, make(chan int))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, logBuf.String(), "writing json response failed")
	})
}

func TestDecodeJSON(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		nilReq   bool
		maxBytes int64
		want     decodePayload
		wantErr  error
	}{
		{
			name:     "valid single JSON object",
			body:     `{"name":"alpha","count":3}`,
			maxBytes: 1024,
			want:     decodePayload{Name: "alpha", Count: 3},
		},
		{
			name:     "valid JSON with trailing whitespace",
			body:     "  {\"name\":\"alpha\",\"count\":3} \n\t ",
			maxBytes: 1024,
			want:     decodePayload{Name: "alpha", Count: 3},
		},
		{
			name:     "nil request returns ErrEmptyBody",
			nilReq:   true,
			maxBytes: 1024,
			wantErr:  httpx.ErrEmptyBody,
		},
		{
			name:     "empty body returns ErrEmptyBody",
			body:     "",
			maxBytes: 1024,
			wantErr:  httpx.ErrEmptyBody,
		},
		{
			name:     "unknown field rejected",
			body:     `{"name":"alpha","extra":true}`,
			maxBytes: 1024,
			wantErr:  httpx.ErrInvalidJSON,
		},
		{
			name:     "malformed JSON rejected",
			body:     `{"name":`,
			maxBytes: 1024,
			wantErr:  httpx.ErrInvalidJSON,
		},
		{
			name:     "trailing second JSON object rejected",
			body:     `{"name":"alpha"}{"name":"beta"}`,
			maxBytes: 1024,
			wantErr:  httpx.ErrTrailingData,
		},
		{
			name:     "trailing garbage after valid JSON rejected",
			body:     `{"name":"alpha"} invalid`,
			maxBytes: 1024,
			wantErr:  httpx.ErrInvalidJSON,
		},
		{
			name:     "body exceeding maxBytes returns ErrBodyTooLarge",
			body:     `{"name":"` + strings.Repeat("x", 64) + `"}`,
			maxBytes: 16,
			wantErr:  httpx.ErrBodyTooLarge,
		},
		{
			name:     "zero maxBytes allows arbitrarily sized body",
			body:     `{"name":"` + strings.Repeat("x", 128) + `"}`,
			maxBytes: 0,
			want:     decodePayload{Name: strings.Repeat("x", 128)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req *http.Request
			if !tt.nilReq {
				req = httptest.NewRequest(http.MethodPost, "/decode", strings.NewReader(tt.body))
			}

			got, err := httpx.DecodeJSON[decodePayload](req, tt.maxBytes)
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDefaultErrorMapping(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode int
	}{
		{
			name:     "context canceled",
			err:      fmt.Errorf("wrapped: %w", context.Canceled),
			wantCode: 499,
		},
		{
			name:     "context deadline exceeded",
			err:      fmt.Errorf("wrapped: %w", context.DeadlineExceeded),
			wantCode: http.StatusGatewayTimeout,
		},
		{
			name:     "unknown error defaults to 500",
			err:      errors.New("db connection failed: postgres://user:secret@host/db"),
			wantCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantCode, httpx.DefaultErrorMapping(tt.err))
		})
	}
}

func TestWriteError(t *testing.T) {
	errNotFound := errors.New("item not found")

	customMapping := func(err error) int {
		if errors.Is(err, errNotFound) {
			return http.StatusNotFound
		}
		return httpx.DefaultErrorMapping(err)
	}

	t.Run("nil error is a no-op", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/items/1", nil)
		httpx.WriteError(rec, req, nil, customMapping, nil)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Body.Bytes())
	})

	t.Run("4xx error exposes message and does not log at error level", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/items/1", nil)

		httpx.WriteError(rec, req, logger, customMapping, errNotFound)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Empty(t, logBuf.String())

		var got map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, map[string]string{"error": "item not found"}, got)
	})

	t.Run("5xx error hides internal details by default and logs error", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/items", nil)

		secretErr := errors.New("pq: password authentication failed for user secret")
		httpx.WriteError(rec, req, logger, nil, secretErr)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, logBuf.String(), "pq: password authentication failed for user secret")
		assert.Contains(t, logBuf.String(), "status=500")

		var got map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, map[string]string{"error": "internal error"}, got)
	})

	t.Run("WithExposeInternalErrors reveals 5xx error text", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/items", nil)

		secretErr := errors.New("detailed internal failure")
		httpx.WriteError(rec, req, logger, nil, secretErr, httpx.WithExposeInternalErrors())

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var got map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, map[string]string{"error": "detailed internal failure"}, got)
	})

	t.Run("out-of-range status code from mapping falls back to 500", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/items", nil)
		badMapping := func(error) int { return 0 }

		httpx.WriteError(rec, req, slog.New(slog.DiscardHandler), badMapping, errors.New("boom"))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}
