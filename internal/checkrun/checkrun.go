// Package checkrun runs health and readiness checks concurrently with a
// per-check timeout and panic recovery, shared by the httpx and grpc adapters.
package checkrun

import (
	"context"
	"errors"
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
	// ContextErr reports that Err is (or wraps) context.DeadlineExceeded or
	// context.Canceled. It is decided inside the recovered call, so callers
	// need not run a check's own Is/Unwrap methods outside that boundary.
	ContextErr bool
	// Waited is how long this probe waited for the check: its own run, or
	// the run it joined, up to its timeout.
	Waited time.Duration
}

// Passed reports whether the check succeeded without a nil function, panic, or error.
func (r Result) Passed() bool {
	return !r.NilCheck && !r.Panicked && r.Err == nil
}

// Runner runs checks. At most one run of a check (by name) is in flight at
// a time: a probe that finds the check already running waits for that run,
// up to its own timeout, instead of starting another copy. A check that
// ignores its context therefore costs at most one stuck goroutine per name,
// however often it is probed, and overlapping probes share one run. A probe
// that joins a run reports that run's result if it finishes within the
// probe's timeout, and a timeout error otherwise.
//
// Names are the only key, so checks from different sets (liveness and
// readiness) that may share a name need separate Runners. The zero value
// is ready to use; a Runner must not be copied after first use.
type Runner struct {
	mu       sync.Mutex
	inflight map[string]*call
	onJoin   func() // test hook: called when a probe joins a running check
}

// call is one run of a check. done is closed once res is set.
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
			start := time.Now()
			res := r.runOne(ctx, name, check, timeout)
			res.Waited = time.Since(start)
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

// runOne runs a single check under its own timeout, or joins the run of
// that check already in flight. It returns as soon as the run finishes or
// the timeout (or ctx) ends, whichever comes first: a check that ignores
// its context keeps running in its goroutine, but no longer holds the probe
// open, and is reported as failed with the context's error.
func (r *Runner) runOne(ctx context.Context, name string, check func(context.Context) error, timeout time.Duration) Result {
	if check == nil {
		return Result{NilCheck: true}
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	r.mu.Lock()
	c, joined := r.inflight[name]
	if !joined {
		c = &call{done: make(chan struct{})}
		if r.inflight == nil {
			r.inflight = make(map[string]*call)
		}
		r.inflight[name] = c
		// The run carries the starting probe's context and timeout, as a
		// check run per probe would; probes that join it share its fate.
		go func() {
			res := invoke(waitCtx, check)
			r.mu.Lock()
			c.res = res
			close(c.done)
			delete(r.inflight, name)
			r.mu.Unlock()
		}()
	} else if r.onJoin != nil {
		r.onJoin()
	}
	r.mu.Unlock()

	select {
	case <-c.done:
		return c.res
	case <-waitCtx.Done():
	}
	select {
	case <-c.done: // finished at the same instant: keep its result
		return c.res
	default:
	}
	if joined {
		err := fmt.Errorf("check did not return within %s; it was already running: %w", timeout, waitCtx.Err())
		return Result{Err: err, ErrMsg: err.Error(), ContextErr: true}
	}
	err := fmt.Errorf("check did not return within %s: %w", timeout, waitCtx.Err())
	return Result{Err: err, ErrMsg: err.Error(), ContextErr: true}
}

// invoke calls check, converting a panic (including one raised by a
// typed-nil error's Error method or an error's Is/Unwrap method) into a
// failed Result.
func invoke(ctx context.Context, check func(context.Context) error) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = Result{Panic: r, Panicked: true}
		}
	}()
	if err := check(ctx); err != nil {
		return Result{
			Err:        err,
			ErrMsg:     err.Error(),
			ContextErr: errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled),
		}
	}
	return Result{}
}
