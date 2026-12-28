// Package subscope makes the lifetime rule shared by every EventBus adapter
// in this module visible at runtime: a subscription lives until the bus is
// closed or the context passed to Subscribe/SubscribeDurable ends, whichever
// comes first.
//
// That rule is easy to trip over. Modules usually subscribe from Init or
// Start, and callers often bound those contexts with a timeout; the
// subscription then stops as soon as startup finishes. These helpers log a
// warning when a subscription is created under a context with a deadline,
// and when one stops because its context ended rather than because the bus
// was closed, so the stop is never silent.
package subscope

import (
	"context"
	"log/slog"
	"time"
)

// Messages logged by the helpers below, exported for adapters whose logger
// is not a *slog.Logger.
const (
	BoundedMessage = "subscription context has a deadline; the subscription stops when it passes (subscribe with a context that lives as long as the subscriber)"
	StoppedMessage = "subscription stopped because the context passed to Subscribe ended"

	logKeyEndsIn = "ends_in"
	logKeyCause  = "cause"
)

// Bounded reports how long until ctx's deadline, if it has one.
func Bounded(ctx context.Context) (time.Duration, bool) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, false
	}
	return time.Until(deadline).Round(time.Millisecond), true
}

// WarnIfBounded logs a warning when ctx carries a deadline, since the
// subscription being created will stop when that deadline passes.
func WarnIfBounded(ctx context.Context, logger *slog.Logger, attrs ...slog.Attr) {
	endsIn, ok := Bounded(ctx)
	if !ok {
		return
	}
	args := make([]any, 0, len(attrs)+1)
	for _, a := range attrs {
		args = append(args, a)
	}
	args = append(args, slog.Duration(logKeyEndsIn, endsIn))
	logger.WarnContext(ctx, BoundedMessage, args...)
}

// NoteStopped logs a warning when parent, the context passed to Subscribe,
// has ended. Call it when a subscription's loop exits: if parent is still
// live, the loop ended for another reason (Close, a closed channel) and
// nothing is logged.
func NoteStopped(parent context.Context, logger *slog.Logger, attrs ...slog.Attr) {
	err := parent.Err()
	if err == nil {
		return
	}
	args := make([]any, 0, len(attrs)+1)
	for _, a := range attrs {
		args = append(args, a)
	}
	args = append(args, slog.String(logKeyCause, err.Error()))
	logger.WarnContext(context.WithoutCancel(parent), StoppedMessage, args...)
}
