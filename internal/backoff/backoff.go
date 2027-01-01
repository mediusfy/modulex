// Package backoff provides context-aware timer sleep and capped exponential
// backoff helpers shared across the messaging adapters.
package backoff

import (
	"context"
	"time"
)

// Sleep waits for d or until ctx is done, reporting true if the full duration
// elapsed and false if ctx was cancelled first.
func Sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Exp returns the backoff duration for 1-based attempt count starting at base
// and doubling per attempt, capped at maxDelay.
func Exp(base, maxDelay time.Duration, attempt int) time.Duration {
	delay := base
	if delay <= 0 {
		return min(delay, maxDelay)
	}
	for i := 1; i < attempt && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	return min(delay, maxDelay)
}
