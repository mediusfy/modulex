package connect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	connectrpc "connectrpc.com/connect"

	"github.com/mediusfy/modulex/apperrors"
)

// Sentinel errors a client can compare against with errors.Is after
// TranslateError (or ClientErrorInterceptor) has handled an error returned by
// a Connect call. Each corresponds to a commonly used code; see
// TranslateError for the full table.
const (
	// ErrInvalidInput corresponds to connect.CodeInvalidArgument.
	ErrInvalidInput apperrors.Error = "connect: invalid input"
	// ErrNotFound corresponds to connect.CodeNotFound.
	ErrNotFound apperrors.Error = "connect: not found"
	// ErrAlreadyExists corresponds to connect.CodeAlreadyExists.
	ErrAlreadyExists apperrors.Error = "connect: already exists"
	// ErrPermissionDenied corresponds to connect.CodePermissionDenied.
	ErrPermissionDenied apperrors.Error = "connect: permission denied"
	// ErrUnauthenticated corresponds to connect.CodeUnauthenticated.
	ErrUnauthenticated apperrors.Error = "connect: unauthenticated"
	// ErrUnavailable corresponds to connect.CodeUnavailable.
	ErrUnavailable apperrors.Error = "connect: unavailable"
	// ErrDeadlineExceeded corresponds to connect.CodeDeadlineExceeded.
	ErrDeadlineExceeded apperrors.Error = "connect: deadline exceeded"
	// ErrCanceled corresponds to connect.CodeCanceled.
	ErrCanceled apperrors.Error = "connect: canceled"
	// ErrInternal is returned for every other code, including
	// connect.CodeInternal and connect.CodeUnknown.
	ErrInternal apperrors.Error = "connect: internal error"
)

// codeSentinels maps a code to the sentinel TranslateError returns for it.
// Codes not listed fall back to ErrInternal.
var codeSentinels = map[connectrpc.Code]error{
	connectrpc.CodeInvalidArgument:  ErrInvalidInput,
	connectrpc.CodeNotFound:         ErrNotFound,
	connectrpc.CodeAlreadyExists:    ErrAlreadyExists,
	connectrpc.CodePermissionDenied: ErrPermissionDenied,
	connectrpc.CodeUnauthenticated:  ErrUnauthenticated,
	connectrpc.CodeUnavailable:      ErrUnavailable,
	connectrpc.CodeDeadlineExceeded: ErrDeadlineExceeded,
	connectrpc.CodeCanceled:         ErrCanceled,
}

// clientSafeCodes are the codes whose handler error text is sent to the
// caller verbatim: they describe caller-actionable conditions a service's
// ErrorMapping chose on purpose. Every other code, the catch-all
// CodeInternal and CodeUnknown above all, is where wrapped driver and
// library errors (DSNs, hostnames, file paths, SQL) end up, so their text is
// replaced by errHidden.
var clientSafeCodes = map[connectrpc.Code]bool{
	connectrpc.CodeInvalidArgument:  true,
	connectrpc.CodeNotFound:         true,
	connectrpc.CodeAlreadyExists:    true,
	connectrpc.CodePermissionDenied: true,
	connectrpc.CodeUnauthenticated:  true,
	connectrpc.CodeUnavailable:      true,
	connectrpc.CodeDeadlineExceeded: true,
	connectrpc.CodeCanceled:         true,
}

// errHidden is the error ServerErrorInterceptor sends in place of one that
// maps to a code outside clientSafeCodes; callers see its text, "internal
// error".
const errHidden apperrors.Error = "internal error"

// Log attribute keys used by ServerErrorInterceptor.
const (
	logKeyProcedure = "procedure"
	logKeyCode      = "code"
	logKeyError     = "error"
)

// ErrorMapping maps a domain error to the Connect code that best describes
// it. A service implements one, checking its own sentinel errors with
// errors.Is or errors.As and falling back to DefaultErrorMapping, and passes
// it to ServerErrorInterceptor or HandlerOptions.
type ErrorMapping func(err error) connectrpc.Code

// DefaultErrorMapping maps context cancellation and deadline errors to their
// Connect codes and everything else to connect.CodeInternal. This package
// cannot see a service's domain errors, so a service should check its own
// first and fall back to this.
func DefaultErrorMapping(err error) connectrpc.Code {
	switch {
	case errors.Is(err, context.Canceled):
		return connectrpc.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return connectrpc.CodeDeadlineExceeded
	default:
		return connectrpc.CodeInternal
	}
}

// serverErrorConfig holds ServerErrorInterceptor's options.
type serverErrorConfig struct {
	exposeInternal bool
	logger         *slog.Logger
}

// ServerErrorOption configures ServerErrorInterceptor.
type ServerErrorOption func(*serverErrorConfig)

// WithExposeInternalErrors makes ServerErrorInterceptor send a handler
// error's real text even when it maps to a code outside the client-safe set
// (CodeInternal, CodeUnknown and the rest). Do not use it for a service
// reachable by untrusted callers.
func WithExposeInternalErrors() ServerErrorOption {
	return func(c *serverErrorConfig) { c.exposeInternal = true }
}

// WithServerErrorLogger sets the logger ServerErrorInterceptor uses to record
// the real text of an error it hides from the caller. If not provided, or
// nil, slog.Default() is used.
func WithServerErrorLogger(logger *slog.Logger) ServerErrorOption {
	return func(c *serverErrorConfig) { c.logger = logger }
}

// serverErrorInterceptor implements connect.Interceptor for
// ServerErrorInterceptor.
type serverErrorInterceptor struct {
	mapping ErrorMapping
	cfg     serverErrorConfig
}

// ServerErrorInterceptor returns a handler interceptor that converts the
// error every unary and streaming handler returns into a *connect.Error using
// mapping, so every procedure on the server reports errors the same way. If
// mapping is nil, DefaultErrorMapping is used.
//
// An error that already is or wraps a *connect.Error (a handler's own
// connect.NewError, or an error from a downstream Connect call passed
// straight through) is returned unchanged, keeping its code, metadata and
// details.
//
// The caller sees a handler error's real text only for client-safe codes
// (CodeInvalidArgument, CodeNotFound, CodeAlreadyExists,
// CodePermissionDenied, CodeUnauthenticated, CodeUnavailable,
// CodeDeadlineExceeded and CodeCanceled). For any other code the error is
// logged with its procedure and code, and the caller gets "internal error";
// WithExposeInternalErrors turns that off. Without this interceptor Connect
// sends the text of a plain handler error to the caller as CodeUnknown.
//
// The interceptor does nothing on the client side, so it is safe in an
// option list shared by handlers and clients.
func ServerErrorInterceptor(mapping ErrorMapping, opts ...ServerErrorOption) connectrpc.Interceptor {
	if mapping == nil {
		mapping = DefaultErrorMapping
	}
	cfg := serverErrorConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	return &serverErrorInterceptor{mapping: mapping, cfg: cfg}
}

func (i *serverErrorInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, req connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		resp, err := next(ctx, req)
		if req.Spec().IsClient {
			return resp, err
		}
		return resp, i.mapError(ctx, req.Spec().Procedure, err)
	}
}

func (i *serverErrorInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return next
}

func (i *serverErrorInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return func(ctx context.Context, conn connectrpc.StreamingHandlerConn) error {
		return i.mapError(ctx, conn.Spec().Procedure, next(ctx, conn))
	}
}

func (i *serverErrorInterceptor) mapError(ctx context.Context, procedure string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connectrpc.Error](err); ok {
		return err
	}
	code := i.mapping(err)
	if i.cfg.exposeInternal || clientSafeCodes[code] {
		return connectrpc.NewError(code, err)
	}
	i.cfg.logger.ErrorContext(ctx, "connect: handler returned an internal error",
		slog.String(logKeyProcedure, procedure),
		slog.String(logKeyCode, code.String()),
		slog.Any(logKeyError, err))
	return connectrpc.NewError(code, errHidden)
}

// translatedError is what TranslateError returns for a *connect.Error. It
// unwraps to both the original *connect.Error and the matched sentinel, so
// errors.Is(err, ErrNotFound) and connect.CodeOf(err) both work on it.
type translatedError struct {
	connectErr *connectrpc.Error
	sentinel   error
}

func (e *translatedError) Error() string {
	return fmt.Sprintf("%s: %s", e.connectErr.Message(), e.sentinel)
}

func (e *translatedError) Unwrap() []error {
	return []error{e.connectErr, e.sentinel}
}

// TranslateError converts an error returned by a Connect client call into
// one of this package's sentinel errors, so a caller can write
// errors.Is(err, connect.ErrNotFound) instead of inspecting the code. The
// result still unwraps to the original *connect.Error, so connect.CodeOf,
// errors.As and the error's metadata and details keep working.
//
// Code table:
//
//	CodeInvalidArgument  -> ErrInvalidInput
//	CodeNotFound         -> ErrNotFound
//	CodeAlreadyExists    -> ErrAlreadyExists
//	CodePermissionDenied -> ErrPermissionDenied
//	CodeUnauthenticated  -> ErrUnauthenticated
//	CodeUnavailable      -> ErrUnavailable
//	CodeDeadlineExceeded -> ErrDeadlineExceeded
//	CodeCanceled         -> ErrCanceled
//	anything else        -> ErrInternal
//
// TranslateError returns nil for nil, and returns an error that is not a
// *connect.Error (io.EOF at the end of a stream, for example) unchanged.
func TranslateError(err error) error {
	if err == nil {
		return nil
	}
	connectErr, ok := errors.AsType[*connectrpc.Error](err)
	if !ok {
		return err
	}
	// Already translated: the *connect.Error found above is this
	// translatedError's own. A translatedError deeper in the chain, under a
	// newer *connect.Error, does not count; the outer code is mapped.
	if te, done := errors.AsType[*translatedError](err); done && te.connectErr == connectErr {
		return err
	}
	sentinel, known := codeSentinels[connectErr.Code()]
	if !known {
		sentinel = ErrInternal
	}
	return &translatedError{connectErr: connectErr, sentinel: sentinel}
}

// clientErrorInterceptor implements connect.Interceptor for
// ClientErrorInterceptor.
type clientErrorInterceptor struct{}

// ClientErrorInterceptor returns a client interceptor that applies
// TranslateError to the error of every unary call and to every error a
// streaming call reports from Send, Receive, CloseRequest and CloseResponse.
// io.EOF is returned unchanged. It does nothing on the handler side.
func ClientErrorInterceptor() connectrpc.Interceptor {
	return clientErrorInterceptor{}
}

func (clientErrorInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, req connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		resp, err := next(ctx, req)
		if !req.Spec().IsClient {
			return resp, err
		}
		return resp, TranslateError(err)
	}
}

func (clientErrorInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
		return &translatingClientConn{StreamingClientConn: next(ctx, spec)}
	}
}

func (clientErrorInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return next
}

// translatingClientConn passes every error a streaming client connection
// reports through TranslateError.
type translatingClientConn struct {
	connectrpc.StreamingClientConn
}

func (c *translatingClientConn) Send(msg any) error {
	return TranslateError(c.StreamingClientConn.Send(msg))
}

func (c *translatingClientConn) Receive(msg any) error {
	return TranslateError(c.StreamingClientConn.Receive(msg))
}

func (c *translatingClientConn) CloseRequest() error {
	return TranslateError(c.StreamingClientConn.CloseRequest())
}

func (c *translatingClientConn) CloseResponse() error {
	return TranslateError(c.StreamingClientConn.CloseResponse())
}
