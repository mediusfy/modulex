package modulex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/mediusfy/modulex/apperrors"
)

// TaskHandle identifies a supervised background task started by Manager.Go.
// Callers can use it to wait for completion or inspect the final error.
type TaskHandle struct {
	name string
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func (h *TaskHandle) Name() string { return h.name }

// ErrTaskHandleNotStarted is returned by TaskHandle.Wait when called on a
// zero-value TaskHandle (e.g. a caller-constructed &TaskHandle{}) rather
// than one returned by Manager.Go. The zero value has no underlying done
// channel, so without this check Wait would block forever instead of
// reporting that there is no backing task to wait for.
const ErrTaskHandleNotStarted apperrors.Error = "modulex: task handle has no backing task to wait for"

// Wait blocks until the task finishes and returns its final error. Calling
// Wait on a zero-value TaskHandle (one not obtained from Manager.Go) returns
// ErrTaskHandleNotStarted immediately instead of blocking forever.
func (h *TaskHandle) Wait() error {
	if h.done == nil {
		return ErrTaskHandleNotStarted
	}
	<-h.done
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// Done reports whether the task has finished, without blocking. It is safe to
// call concurrently with Wait and from diagnostics code that must not block
// on a long-running task.
func (h *TaskHandle) Done() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// Err returns the task's final error. It only reflects a meaningful value
// once Done reports true; a task that is still running always reports a nil
// error here, regardless of what it eventually returns.
func (h *TaskHandle) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *TaskHandle) finish(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
	close(h.done)
}

// maxStoredTaskErrors bounds how many task errors the manager keeps for
// StopModules to report, so a task restarted in a loop that keeps failing
// cannot grow memory without limit. Errors past the cap are counted and
// reported as one summary error; every failure is still logged and passed
// to the WithTaskErrorHandler hook.
const maxStoredTaskErrors = 100

// Go implements Registry. It spawns a supervised background routine while
// preserving trace ancestry when a Tracer is configured, and returns a handle
// for awaiting completion.
func (m *Manager) Go(ctx context.Context, taskName string, fn func(ctx context.Context) error) (*TaskHandle, error) {
	taskName = strings.TrimSpace(taskName)
	if taskName == "" {
		return nil, fmt.Errorf("%w", ErrInvalidTaskName)
	}
	if fn == nil {
		return nil, ErrTaskFuncNil
	}

	// stateMu is held for the state check AND the taskCtx/registration check
	// below, in the same stateMu-then-taskMu order StopModules uses. Checking
	// them in two separate critical sections (as a prior version of this
	// function did) left a window where StopModules could run to completion
	// — including resetTaskCtx installing a fresh, uncancelled taskCtx —
	// between the two checks, letting a task be registered and spawned after
	// shutdown had already finished. Holding stateMu throughout blocks
	// StopModules's own stateMu.Lock() (where it transitions to
	// StateStopping and cancels taskCtx) until this function returns.
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	state := m.state
	if state == StateStopping || state == StateStopped {
		return nil, fmt.Errorf("%w: cannot start task %q while in %q state", ErrRegistryLocked, taskName, state)
	}

	m.taskMu.Lock()
	if m.taskCtx.Err() != nil {
		m.taskMu.Unlock()
		return nil, fmt.Errorf("%w: cannot start task %q while shutting down", ErrRegistryLocked, taskName)
	}
	if _, exists := m.tasks[taskName]; exists {
		m.taskMu.Unlock()
		return nil, fmt.Errorf("%w: task %q", ErrDuplicateTask, taskName)
	}

	handle := &TaskHandle{name: taskName, done: make(chan struct{})}
	m.tasks[taskName] = handle

	// taskCancel is deliberately NOT deferred here: its lifetime is the spawned
	// task goroutine below, not this function. Go returns immediately after
	// spawning the goroutine, so a defer at this scope would cancel taskCtx
	// (and thus the task) before or as it starts running. taskCancel is called
	// from the goroutine's own completion defer once fn has returned.
	taskCtx, taskCancel := context.WithCancel(m.taskCtx)
	m.taskMu.Unlock()

	// The task deliberately does not inherit ctx: ctx belongs to the caller
	// of StartTask and usually ends long before the task should, so the task
	// derives from the Manager's taskCtx (cancelled by StopModules) and only
	// carries ctx's span over for trace correlation.
	spanCtx := m.tracer.SpanContextFromContext(ctx)
	bgCtx := m.tracer.ContextWithSpanContext(taskCtx, spanCtx)

	go m.superviseTask(bgCtx, taskName, handle, taskCancel, fn)

	return handle, nil
}

// onlyCanceled reports whether err is context.Canceled, possibly wrapped,
// with no other cause. For a joined error (errors.Join, or fmt.Errorf with
// several %w verbs) every branch must be a cancellation.
func onlyCanceled(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, e := range errs {
			if e != nil && !onlyCanceled(e) {
				return false
			}
		}
		return true
	}
	if errors.Is(err, context.Canceled) {
		// A single-wrap chain: walk it so that a joined error further
		// down (fmt.Errorf("stop: %w", errors.Join(...))) is checked too.
		if inner := errors.Unwrap(err); inner != nil {
			return onlyCanceled(inner)
		}
		return true
	}
	return false
}

// storeTaskErrLocked records a task's error, up to maxStoredTaskErrors;
// later errors are only counted. A nil error is ignored. m.taskMu must be
// held.
func (m *Manager) storeTaskErrLocked(taskName string, err error) {
	if err == nil {
		return
	}
	if len(m.taskErrs) >= maxStoredTaskErrors {
		m.taskErrsDropped++
		return
	}
	m.taskErrs = append(m.taskErrs, fmt.Errorf("task %q failed: %w", taskName, err))
}

// superviseTask runs fn as the body of a task started by Go. It records the
// outcome on handle, removes the task from the registry, applies the panic
// policy, and finally cancels the task context via taskCancel.
func (m *Manager) superviseTask(bgCtx context.Context, taskName string, handle *TaskHandle, taskCancel context.CancelFunc, fn func(ctx context.Context) error) {
	var (
		taskErr  error
		panicked bool
		execCtx  = bgCtx
	)
	defer func() {
		// A task that returns only context.Canceled because the manager
		// cancelled it is shutting down normally, not failing. An error
		// that joins the cancellation with another cause (for example a
		// failed flush on the way out) is still a failure.
		shutdown := execCtx.Err() != nil && onlyCanceled(taskErr)
		failed := taskErr != nil && !shutdown
		if failed && !panicked {
			m.loggerCtx.ErrorContext(execCtx, "background task failed",
				slog.String(logKeyTask, taskName),
				slog.Any(logKeyError, taskErr),
			)
		}
		m.taskMu.Lock()
		m.storeTaskErrLocked(taskName, taskErr)
		delete(m.tasks, taskName)
		// handle.finish must happen before taskMu is released, while
		// this task's removal from m.tasks is still part of the same
		// critical section. Calling it after Unlock (as a prior version
		// of this code did) left a window where a concurrent
		// waitForTasks snapshot could observe the task already gone
		// from m.tasks — and so correctly take its zero-tasks fast path
		// and let StopModules return — before this goroutine reached
		// handle.finish, so the handle could still report Done() ==
		// false for a brief window after StopModules had already
		// returned. Finishing the handle here, before the map write's
		// visibility is released, closes that window: any observer
		// that sees the task gone from m.tasks (via taskMu) is
		// guaranteed to also see handle.Done() == true.
		handle.finish(taskErr)
		m.taskMu.Unlock()
		if failed && m.taskErrorHandler != nil {
			m.callTaskErrorHandler(context.WithoutCancel(execCtx), taskName, taskErr)
		}
		taskCancel()
	}()

	execCtx, span := m.startSpan(bgCtx, taskName, nil)
	defer span.End()

	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("%w %q: %v", ErrTaskPanic, taskName, r)
			span.RecordError(err)
			m.loggerCtx.ErrorContext(execCtx, "recovered from background task panic",
				slog.String(logKeyTask, taskName),
				slog.Any(logKeyPanic, r),
			)
			taskErr = err
			panicked = true
			if m.panicPolicy == PanicPolicyPropagate {
				panic(r)
			}
		}
	}()

	taskErr = fn(execCtx)

}

// callTaskErrorHandler runs the WithTaskErrorHandler hook, containing a
// panic in the hook so it cannot take down the task's goroutine.
func (m *Manager) callTaskErrorHandler(ctx context.Context, taskName string, err error) {
	defer func() {
		if r := recover(); r != nil {
			m.loggerCtx.ErrorContext(ctx, "task error handler panicked",
				slog.String(logKeyTask, taskName),
				slog.Any(logKeyPanic, r),
			)
		}
	}()
	m.taskErrorHandler(ctx, taskName, err)
}

// drainTaskErrsLocked returns and clears the stored task errors, adding a
// summary error for any dropped past maxStoredTaskErrors. Callers hold
// taskMu.
func (m *Manager) drainTaskErrsLocked() []error {
	errs := append([]error(nil), m.taskErrs...)
	if m.taskErrsDropped > 0 {
		errs = append(errs, fmt.Errorf("%d more %w (limit %d); see the logs", m.taskErrsDropped, ErrTaskErrorsDropped, maxStoredTaskErrors))
	}
	m.taskErrs = nil
	m.taskErrsDropped = 0
	return errs
}

// waitForTasks cancels the task context and waits for all supervised tasks to
// finish, respecting the caller's deadline. Errors from individual tasks are
// joined together.
//
// After all tasks are awaited, the shared task context is recreated so the
// manager is not left with a permanently cancelled context after a failure or
// shutdown path. New tasks are still rejected by the lifecycle state machine.
func (m *Manager) waitForTasks(ctx context.Context) error {
	m.taskMu.Lock()
	cancel := m.taskCancel
	tasks := make([]*TaskHandle, 0, len(m.tasks))
	for _, t := range m.tasks {
		tasks = append(tasks, t)
	}
	m.taskMu.Unlock()

	if cancel != nil {
		cancel()
	}

	if len(tasks) == 0 {
		m.taskMu.Lock()
		errs := m.drainTaskErrsLocked()
		m.taskMu.Unlock()
		m.resetTaskCtx()
		return errors.Join(errs...)
	}

	m.loggerCtx.InfoContext(ctx, "waiting for supervised tasks to finish", slog.Int(logKeyTaskCount, len(tasks)))

	var wg sync.WaitGroup
	for _, task := range tasks {
		t := task
		wg.Go(func() {
			select {
			case <-t.done:
			case <-ctx.Done():
				// The caller's deadline expired. Return without waiting for the
				// task to finish so the manager can report the timeout promptly.
			}
		})
	}
	wg.Wait()

	// Every supervised task records its own error into m.taskErrs (under
	// m.taskMu, in Go's completion goroutine) before signalling t.done, whether
	// it finished before this call started, while we were waiting above, or
	// (if still running) not yet at all. m.taskErrs is therefore the single
	// source of truth for task errors here: collecting them a second time via
	// each TaskHandle would double-report errors for tasks that finish mid-wait,
	// while skipping this drain on a timed-out wait would silently lose errors
	// from tasks that had already finished (and been removed from m.tasks)
	// before waitForTasks even took its snapshot above.
	// Deliberately do NOT replace m.tasks with a fresh map here: a task that
	// is still running when the caller's deadline expires (the ctx.Done()
	// branch above) remains in m.tasks on purpose, so Diagnostics keeps
	// reporting it instead of showing zero tasks during exactly the
	// incident where an operator most needs to see what is still running.
	// That handle is removed from m.tasks by the task's own completion
	// goroutine (under taskMu) once it actually finishes; a task that
	// already finished before this point was already removed by the same
	// path, so m.tasks at this moment only ever contains genuinely
	// still-running tasks.
	m.taskMu.Lock()
	errs := m.drainTaskErrsLocked()
	var pending []string
	for name := range m.tasks {
		pending = append(pending, name)
	}
	m.taskMu.Unlock()

	if ctx.Err() != nil {
		if len(pending) > 0 {
			sort.Strings(pending)
			errs = append(errs, fmt.Errorf("timed out waiting for tasks to finish: %w (still running: %s)", ctx.Err(), strings.Join(pending, ", ")))
		} else {
			errs = append(errs, fmt.Errorf("timed out waiting for tasks to finish: %w", ctx.Err()))
		}
	}

	m.resetTaskCtx()
	return errors.Join(errs...)
}

// resetTaskCtx recreates the shared task context after a shutdown or failure.
func (m *Manager) resetTaskCtx() {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	m.taskCtx, m.taskCancel = context.WithCancel(context.Background())
}
