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

// Runner runs checks. It remembers a check whose last run outlived its
// timeout, and until that run returns, later runs of the same check (by
// name) wait on it instead of starting another copy. A check that ignores
// its context therefore costs at most one stuck goroutine per name, however
// often it is probed. A probe that joins a stuck run reports that run's
// result if it finishes within the probe's own timeout, and a timeout
// error otherwise. The zero value is ready to use; a Runner must not be
// copied after first use.
type Runner struct {
	mu    sync.Mutex
	stuck map[string]*call
}

// call is one run of a check. done is closed, with Runner.mu held, once res
// is set.
type call struct {
	done chan struct{}
	res  Result
}

// Run executes every check in checks concurrently, bounding each check by
// timeout, recovering panics, and treating nil check functions as failures.
func (r *Runner) Run(ctx context.Context, checks map[string]func(context.Context) error, timeout time.Duration) (map[string]Result, bool) {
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
			res := r.runOne(ctx, name, check, timeout)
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
// If an earlier run of the same check is still stuck, runOne waits on that
// run, up to the timeout, instead of starting a new one.
func (r *Runner) runOne(ctx context.Context, name string, check func(context.Context) error, timeout time.Duration) Result {
	if check == nil {
		return Result{NilCheck: true}
	}

	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	r.mu.Lock()
	c, joined := r.stuck[name]
	r.mu.Unlock()
	if !joined {
		c = &call{done: make(chan struct{})}
		go func() {
			res := invoke(checkCtx, check)
			r.mu.Lock()
			c.res = res
			close(c.done)
			if r.stuck[name] == c {
				delete(r.stuck, name)
			}
			r.mu.Unlock()
		}()
	}

	select {
	case <-c.done:
		return c.res
	case <-checkCtx.Done():
	}

	r.mu.Lock()
	select {
	case <-c.done: // finished at the same instant: keep its result
		r.mu.Unlock()
		return c.res
	default:
	}
	if !joined {
		if r.stuck == nil {
			r.stuck = make(map[string]*call)
		}
		r.stuck[name] = c
	}
	r.mu.Unlock()

	if joined {
		err := fmt.Errorf("check did not return within %s; an earlier run is still in progress: %w", timeout, checkCtx.Err())
		return Result{Err: err, ErrMsg: err.Error()}
	}
	err := fmt.Errorf("check did not return within %s: %w", timeout, checkCtx.Err())
	return Result{Err: err, ErrMsg: err.Error()}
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
