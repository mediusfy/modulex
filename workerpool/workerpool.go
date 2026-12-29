// Package workerpool provides bounded, lifecycle-aware execution for work
// submitted by message adapters and other optional capabilities.
package workerpool

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/mediusfy/modulex/apperrors"
)

// Processor errors.
const (
	// ErrInvalidOptions is returned by New for out-of-range Options.
	ErrInvalidOptions apperrors.Error = "invalid workerpool options"
	// ErrNilTask is returned by Submit for a nil task.
	ErrNilTask apperrors.Error = "task must not be nil"
)

const (
	// ErrClosed indicates that the processor is no longer accepting work.
	ErrClosed apperrors.Error = "worker pool is closed"
	// ErrPanic indicates that a task panicked. The original panic value is
	// retained in the wrapped error.
	ErrPanic apperrors.Error = "worker pool task panicked"
)

// Task is one unit of work. The task context is the context supplied to
// Submit; callers should observe its cancellation where appropriate.
type Task func(context.Context) error

// Handle represents accepted work. A handle must be awaited by callers that
// need to preserve message acknowledgement semantics. Wait may be called
// more than once, including concurrently from multiple goroutines: every
// call observes the same result once the task completes.
type Handle struct {
	done chan struct{} // closed exactly once, when result/err are safe to read
	err  error
}

// setResult records the task's outcome and unblocks every current and
// future Wait call. It must be called at most once per Handle.
func (h *Handle) setResult(err error) {
	h.err = err
	close(h.done)
}

// Wait blocks until the task finishes or ctx is cancelled. Cancelling ctx does
// not cancel the task itself; task cancellation is controlled by the context
// passed to Submit. Wait is idempotent: calling it again (or concurrently)
// after the task has already completed returns the same result immediately
// instead of blocking, since the result is stored on the Handle rather than
// delivered once over a channel.
func (h *Handle) Wait(ctx context.Context) error {
	select {
	case <-h.done:
		return h.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Options configures a Processor. Workers must be positive. QueueCapacity is
// the number of tasks allowed to wait behind active workers.
//
// Monitor and Name are optional. When Monitor is set, New registers the
// processor with it under Name, and the processor stays in the monitor's
// snapshots until Close has fully drained it. Every adapter
// SubscribeWithOptions / SubscribeDurableWithOptions passes its Options to
// New, so setting Monitor there is how a subscription's pool becomes
// observable.
type Options struct {
	Workers       int
	QueueCapacity int
	// Name labels the processor in Monitor snapshots, for example the topic
	// and consumer it serves. It never affects execution.
	Name string
	// Monitor, if non-nil, collects this processor's Stats.
	Monitor *Monitor
}

// Stats is a point-in-time processor snapshot. It contains only counters
// and sizes, never task payloads or errors, so it is safe to export as
// metrics or include in diagnostics.
type Stats struct {
	Workers       int    `json:"workers"`
	QueueCapacity int    `json:"queue_capacity"`
	Queued        int    `json:"queued"`
	Running       int    `json:"running"`
	Accepted      uint64 `json:"accepted"`
	Completed     uint64 `json:"completed"`
	Failed        uint64 `json:"failed"`
	Rejected      uint64 `json:"rejected"`
}

type task struct {
	ctx    context.Context
	fn     Task
	result *Handle
}

// Processor executes accepted tasks with a fixed number of workers and a
// bounded waiting queue. Close drains accepted tasks before returning.
type Processor struct {
	workers int
	tasks   chan task

	// mu guards only closed and starting the shutdown sequence exactly once;
	// it is never held across a blocking operation. inFlight tracks Submit
	// calls currently attempting to enqueue work, so Close can safely close
	// tasks only once none remain (avoiding a send on a closed channel)
	// without making Submit hold a lock across its blocking select.
	mu       sync.Mutex
	closed   bool
	closing  chan struct{} // closed once, to release any blocked Submit calls
	inFlight sync.WaitGroup
	done     chan struct{} // closed once fully drained

	wg sync.WaitGroup

	monitor *Monitor

	running   atomic.Int64
	accepted  atomic.Uint64
	completed atomic.Uint64
	failed    atomic.Uint64
	rejected  atomic.Uint64
}

// New creates a bounded processor and starts its workers.
func New(options Options) (*Processor, error) {
	if options.Workers <= 0 {
		return nil, fmt.Errorf("%w: workers must be positive: got %d", ErrInvalidOptions, options.Workers)
	}
	if options.QueueCapacity < 0 {
		return nil, fmt.Errorf("%w: queue capacity must not be negative: got %d", ErrInvalidOptions, options.QueueCapacity)
	}

	p := &Processor{
		workers: options.Workers,
		tasks:   make(chan task, options.QueueCapacity),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
		monitor: options.Monitor,
	}
	// Register before starting workers so a snapshot taken as soon as New
	// returns always includes this processor.
	if p.monitor != nil {
		p.monitor.add(p, options.Name)
	}
	p.wg.Add(options.Workers)
	for i := 0; i < options.Workers; i++ {
		go p.worker()
	}
	return p, nil
}

// Submit waits for queue capacity, then accepts fn for execution. If ctx is
// cancelled while waiting for capacity, no work is accepted and ctx.Err() is
// returned. A successful submission returns a handle whose completion should
// be awaited before acknowledging a broker message.
func (p *Processor) Submit(ctx context.Context, fn Task) (*Handle, error) {
	if fn == nil {
		return nil, ErrNilTask
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.rejected.Add(1)
		return nil, ErrClosed
	}
	p.inFlight.Add(1)
	p.mu.Unlock()
	defer p.inFlight.Done()

	h := &Handle{done: make(chan struct{})}
	t := task{ctx: ctx, fn: fn, result: h}

	select {
	case p.tasks <- t:
		p.accepted.Add(1)
		return h, nil
	case <-ctx.Done():
		p.rejected.Add(1)
		return nil, ctx.Err()
	case <-p.closing:
		p.rejected.Add(1)
		return nil, ErrClosed
	}
}

// Close stops accepting work, drains accepted tasks, and waits for workers to
// exit. If ctx expires first, Close returns its error while workers continue
// draining in the background; a later Close call can be used to wait again.
func (p *Processor) Close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.closing)
		go func() {
			// No Submit call can still be trying to send on p.tasks once
			// inFlight reaches zero: closed is already true, so no new
			// Submit can join inFlight, and every Submit already in flight
			// is guaranteed to observe either p.tasks or p.closing and
			// return. It is therefore safe to close p.tasks here without
			// racing a concurrent send.
			p.inFlight.Wait()
			close(p.tasks)
			p.wg.Wait()
			if p.monitor != nil {
				p.monitor.remove(p)
			}
			close(p.done)
		}()
	}
	p.mu.Unlock()

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats returns a snapshot suitable for diagnostics and metrics export.
func (p *Processor) Stats() Stats {
	return Stats{
		Workers:       p.workers,
		QueueCapacity: cap(p.tasks),
		Queued:        len(p.tasks),
		Running:       int(p.running.Load()),
		Accepted:      p.accepted.Load(),
		Completed:     p.completed.Load(),
		Failed:        p.failed.Load(),
		Rejected:      p.rejected.Load(),
	}
}

func (p *Processor) worker() {
	defer p.wg.Done()
	for t := range p.tasks {
		p.running.Add(1)
		err := runTask(t.ctx, t.fn)
		p.running.Add(-1)
		p.completed.Add(1)
		if err != nil {
			p.failed.Add(1)
		}
		t.result.setResult(err)
	}
}

func runTask(ctx context.Context, fn Task) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("%w: %v", ErrPanic, value)
		}
	}()
	return fn(ctx)
}
