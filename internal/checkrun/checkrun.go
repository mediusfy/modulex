// Package checkrun runs health and readiness checks concurrently with a
// per-check timeout and panic recovery, shared by the httpx and grpc adapters.
package checkrun

import (
	"context"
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

func runOne(ctx context.Context, check func(context.Context) error, timeout time.Duration) (res Result) {
	if check == nil {
		return Result{NilCheck: true}
	}

	defer func() {
		if r := recover(); r != nil {
			res = Result{Panic: r, Panicked: true}
		}
	}()

	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := check(checkCtx); err != nil {
		return Result{Err: err, ErrMsg: err.Error()}
	}
	return Result{}
}
