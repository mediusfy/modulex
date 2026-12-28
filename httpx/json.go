package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/mediusfy/modulex/apperrors"
)

// JSON decoding sentinel errors.
const (
	ErrEmptyBody    apperrors.Error = "httpx: request body is empty"
	ErrBodyTooLarge apperrors.Error = "httpx: request body too large"
	ErrInvalidJSON  apperrors.Error = "httpx: invalid JSON"
	ErrTrailingData apperrors.Error = "httpx: unexpected trailing data after JSON value"
)

const (
	// statusClientClosedRequest is the non-standard 499 status code used by
	// proxies and Go services when the client cancels the request context.
	statusClientClosedRequest = 499

	// genericInternalErrorMessage is the error message returned to callers
	// for 5xx responses when WithExposeInternalErrors is not set.
	genericInternalErrorMessage = "internal error"
)

const (
	logKeyStatus = "status"
	logKeyMethod = "method"
	logKeyPath   = "path"
)

type errorResponse struct {
	Error string `json:"error"`
}

// WriteJSON writes v as a JSON response with the given HTTP status code. If
// logger is nil, slog.Default() is used. If encoding fails after the status
// line has been sent, the failure is logged as a warning.
func WriteJSON(w http.ResponseWriter, r *http.Request, logger *slog.Logger, status int, v any) {
	if logger == nil {
		logger = slog.Default()
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}

	w.Header().Set(contentTypeHeader, contentTypeJSON)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.WarnContext(ctx, "writing json response failed", slog.Any(logKeyError, err))
	}
}

const defaultMaxJSONBytes int64 = 1 << 20

// DecodeJSON decodes a single JSON object from r.Body into T, enforcing a
// maximum body size of maxBytes (defaulting to 1 MiB when maxBytes <= 0),
// rejecting unknown fields, and rejecting empty bodies or trailing data after
// the first JSON value.
func DecodeJSON[T any](r *http.Request, maxBytes int64) (T, error) {
	var zero T
	if r == nil || r.Body == nil {
		return zero, ErrEmptyBody
	}

	if maxBytes <= 0 {
		maxBytes = defaultMaxJSONBytes
	}
	body := http.MaxBytesReader(nil, r.Body, maxBytes)

	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()

	var v T
	if err := dec.Decode(&v); err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.Is(err, io.EOF):
			return zero, fmt.Errorf("%w: %w", ErrEmptyBody, err)
		case errors.As(err, &maxErr):
			return zero, fmt.Errorf("%w: %w", ErrBodyTooLarge, err)
		default:
			return zero, fmt.Errorf("%w: %w", ErrInvalidJSON, err)
		}
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return zero, ErrTrailingData
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return zero, fmt.Errorf("%w: %w", ErrBodyTooLarge, err)
		}
		return zero, fmt.Errorf("%w: %w", ErrInvalidJSON, err)
	}

	return v, nil
}

// ErrorMapping maps a domain error to the HTTP status code that best
// describes it. Callers typically check their own sentinel errors with
// errors.Is or errors.As and fall back to DefaultErrorMapping.
type ErrorMapping func(err error) int

// DefaultErrorMapping maps context.Canceled to 499 (Client Closed Request),
// context.DeadlineExceeded to http.StatusGatewayTimeout (504), and all other
// errors to http.StatusInternalServerError (500).
func DefaultErrorMapping(err error) int {
	switch {
	case errors.Is(err, context.Canceled):
		return statusClientClosedRequest
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

type errorConfig struct {
	exposeInternal bool
}

// ErrorOption configures WriteError.
type ErrorOption func(*errorConfig)

// WithExposeInternalErrors makes WriteError send err.Error() even when the
// mapped status code is 5xx, instead of the generic "internal error" message.
// Do not enable this on endpoints reachable by untrusted callers.
func WithExposeInternalErrors() ErrorOption {
	return func(c *errorConfig) { c.exposeInternal = true }
}

// WriteError maps err to an HTTP status code using mapping (defaulting to
// DefaultErrorMapping when nil) and writes a JSON error response {"error": ...}.
// When the mapped status is 5xx, the real error is logged at Error level and
// replaced with "internal error" in the response body unless
// WithExposeInternalErrors is passed. If err is nil, WriteError is a no-op.
func WriteError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, mapping ErrorMapping, err error, opts ...ErrorOption) {
	if err == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	if mapping == nil {
		mapping = DefaultErrorMapping
	}

	var cfg errorConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	status := mapping(err)
	if status < 100 || status > 599 {
		status = http.StatusInternalServerError
	}

	ctx := context.Background()
	method := ""
	path := ""
	if r != nil {
		ctx = r.Context()
		method = r.Method
		if r.URL != nil {
			path = r.URL.Path
		}
	}

	msg := err.Error()
	if status >= http.StatusInternalServerError {
		logger.ErrorContext(ctx, "http request failed",
			slog.Int(logKeyStatus, status),
			slog.String(logKeyMethod, method),
			slog.String(logKeyPath, path),
			slog.Any(logKeyError, err),
		)
		if !cfg.exposeInternal {
			msg = genericInternalErrorMessage
		}
	}

	WriteJSON(w, r, logger, status, errorResponse{Error: msg})
}
