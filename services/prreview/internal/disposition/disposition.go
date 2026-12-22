// Package disposition decides, in one place, how a request-handling error
// is answered: which HTTP status the caller gets, what body it sees, and at
// which level the error is logged. Handlers mark an error with Mark where
// they know what kind of failure it is, and hand any error to
// WriteHTTPResponse instead of picking a status code and a log level at
// each call site.
package disposition

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
)

// Disposition classifies a failed request.
type Disposition int

const (
	// Retry is a transient server-side failure: answered 500, logged at
	// error. The zero value, so an unmarked error is treated as one;
	// GitHub and Cloud Tasks both redeliver on 5xx.
	Retry Disposition = iota
	// Reject is a request that will never succeed as sent (malformed or
	// unparseable): answered 400, logged at debug. Retrying it is
	// pointless, and on a public endpoint it is caller-controlled noise.
	Reject
	// Unauthenticated is a request whose credentials did not verify:
	// answered 401, logged at debug for the same reason as Reject.
	Unauthenticated
	// MethodNotAllowed is a request using the wrong HTTP method: answered
	// 405, logged at debug.
	MethodNotAllowed
)

// logKeyError is the structured-log attribute key for the error.
const logKeyError = "error"

// spec is the response and log level for one disposition.
type spec struct {
	status int
	level  slog.Level
}

// specFor maps each Disposition to its HTTP status and log level.
func specFor(d Disposition) spec {
	switch d {
	case Reject:
		return spec{status: http.StatusBadRequest, level: slog.LevelDebug}
	case Unauthenticated:
		return spec{status: http.StatusUnauthorized, level: slog.LevelDebug}
	case MethodNotAllowed:
		return spec{status: http.StatusMethodNotAllowed, level: slog.LevelDebug}
	default:
		return spec{status: http.StatusInternalServerError, level: slog.LevelError}
	}
}

// marked attaches a Disposition to an error without changing its message
// or hiding it from errors.Is and errors.As.
type marked struct {
	err error
	d   Disposition
}

func (m *marked) Error() string { return m.err.Error() }
func (m *marked) Unwrap() error { return m.err }

// Mark returns err tagged with d. A nil err stays nil.
func Mark(err error, d Disposition) error {
	if err == nil {
		return nil
	}
	return &marked{err: err, d: d}
}

// Of returns the Disposition err was marked with, or Retry if it was not
// marked. The outermost mark wins.
func Of(err error) Disposition {
	var m *marked
	if errors.As(err, &m) {
		return m.d
	}
	return Retry
}

// WriteHTTPResponse answers a failed request per err's Disposition and
// logs err once at the matching level, with attrs appended. Client errors
// (4xx) carry the error's own message as the body, so mark only errors
// whose message is safe to show the caller; server errors (5xx) carry only
// the status text, so internal detail never leaks into a response.
func WriteHTTPResponse(ctx context.Context, w http.ResponseWriter, log *slog.Logger, err error, attrs ...any) {
	s := specFor(Of(err))
	log.Log(ctx, s.level, "request failed", append([]any{logKeyError, err}, attrs...)...)
	body := http.StatusText(s.status)
	if s.status < http.StatusInternalServerError {
		body = err.Error()
	}
	http.Error(w, body, s.status)
}
