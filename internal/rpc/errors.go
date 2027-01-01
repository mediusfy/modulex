package rpc

import (
	"context"
	"errors"
	"log/slog"
)

// InternalErrorMessage is the generic error message sent to untrusted callers
// when a handler error maps to a non-client-safe status code.
const InternalErrorMessage = "internal error"

// Shared structured-logging keys for RPC server error interceptors.
const (
	LogKeyCode  = "code"
	LogKeyError = "error"
)

// ServerErrorConfig holds shared configuration for RPC server error
// interceptors.
type ServerErrorConfig struct {
	ExposeInternal bool
	Logger         *slog.Logger
}

// NewServerErrorConfig applies opts and fills in a default logger if none was
// provided.
func NewServerErrorConfig(opts ...func(*ServerErrorConfig)) ServerErrorConfig {
	var cfg ServerErrorConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return cfg
}

// DefaultCode maps context cancellation and deadline errors to their RPC
// equivalents and everything else to internal.
func DefaultCode[C any](err error, canceled, deadline, internal C) C {
	switch {
	case errors.Is(err, context.Canceled):
		return canceled
	case errors.Is(err, context.DeadlineExceeded):
		return deadline
	default:
		return internal
	}
}

// LogHiddenError records the real error server-side when an interceptor
// replaces its text with InternalErrorMessage.
func LogHiddenError(ctx context.Context, logger *slog.Logger, msg, targetKey, target, code string, err error) {
	if logger == nil {
		logger = slog.Default()
	}
	logger.ErrorContext(ctx, msg,
		slog.String(targetKey, target),
		slog.String(LogKeyCode, code),
		slog.Any(LogKeyError, err))
}
