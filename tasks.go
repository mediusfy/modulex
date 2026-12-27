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

// ErrTaskHandleNotStarted is returned by TaskHandle.Wait on a zero-value
// TaskHandle, one not returned by Manager.Go, which has no task to wait for.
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

	// stateMu is held across both the state check and the registration
	// below (lock order stateMu then taskMu, as in StopModules), so
	// StopModules cannot finish, and reset taskCtx, between the two and
	// let a task start after shutdown. Do not split this into two
	// critical sections.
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

	// taskCancel belongs to the task goroutine, which calls it once fn
	// returns; deferring it here would cancel the task as it starts.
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
		// Finish the handle in the same critical section that removes
		// the task from m.tasks: anyone who sees the task gone (for
		// example waitForTasks, letting StopModules return) also sees
		// handle.Done() == true. Moving finish after Unlock would let
		// Done() report false after StopModules has returned.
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

	// m.taskErrs is the single source of truth for task errors: each task
	// stores its error there (under taskMu) before closing t.done, so it
	// is drained even on a timed-out wait and never read from handles.
	// m.tasks is left as is: a task still running past the deadline stays
	// listed, so Diagnostics shows it, and its own goroutine removes it
	// when it finishes.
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
