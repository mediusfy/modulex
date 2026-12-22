// Package checkrun runs health and readiness checks concurrently with a
// per-check timeout and panic recovery, shared by the httpx and grpc adapters.
package checkrun

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Result describes the outcome of a single health or readiness check.
type Result struct {
	Err      error
	ErrMsg   string
	Panic    any
	Panicked bool
	NilCheck bool
}

// Passed reports whether the check succeeded without a nil function, panic, or error.
func (r Result) Passed() bool {
	return !r.NilCheck && !r.Panicked && r.Err == nil
}

// Run executes every check in checks concurrently, bounding each check by
// timeout, recovering panics, and treating nil check functions as failures.
func Run(ctx context.Context, checks map[string]func(context.Context) error, timeout time.Duration) (map[string]Result, bool) {
	if len(checks) == 0 {
		return map[string]Result{}, true
	}

	results := make(map[string]Result, len(checks))
	allOK := true

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for name, check := range checks {
		wg.Go(func() {
			res := runOne(ctx, check, timeout)
			mu.Lock()
			results[name] = res
			if !res.Passed() {
				allOK = false
			}
			mu.Unlock()
		})
	}

	wg.Wait()

	return results, allOK
}

// runOne runs a single check under its own timeout. It returns as soon as
// the check finishes or its context ends, whichever comes first: a check
// that ignores its context keeps running in its goroutine, but no longer
// holds the probe open, and is reported as failed with the context's error.
func runOne(ctx context.Context, check func(context.Context) error, timeout time.Duration) Result {
	if check == nil {
		return Result{NilCheck: true}
	}

	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan Result, 1) // buffered: an abandoned check never blocks on send
	go func() { done <- invoke(checkCtx, check) }()

	select {
	case res := <-done:
		return res
	case <-checkCtx.Done():
		select {
		case res := <-done: // finished at the same instant: keep its result
			return res
		default:
		}
		err := fmt.Errorf("check did not return within %s: %w", timeout, checkCtx.Err())
		return Result{Err: err, ErrMsg: err.Error()}
	}
}

// invoke calls check, converting a panic (including one raised by a
// typed-nil error's Error method) into a failed Result.
func invoke(ctx context.Context, check func(context.Context) error) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = Result{Panic: r, Panicked: true}
		}
	}()
	if err := check(ctx); err != nil {
		return Result{Err: err, ErrMsg: err.Error()}
	}
	return Result{}
}
