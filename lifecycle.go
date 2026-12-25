package modulex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

// recordInitTiming stores the total InitModules duration and the per-module
// init durations captured by runPhase, replacing any previous values. It is
// safe to call after a partial failure: whatever modules were attempted
// before the error still have their durations recorded.
func (m *Manager) recordInitTiming(total time.Duration, perModule map[string]time.Duration) {
	m.timingsMu.Lock()
	defer m.timingsMu.Unlock()
	m.initTotal = total
	m.initTimings = perModule
}

// recordStartTiming stores the total StartModules duration and the
// per-module start durations captured by runPhase, replacing any previous
// values.
func (m *Manager) recordStartTiming(total time.Duration, perModule map[string]time.Duration) {
	m.timingsMu.Lock()
	defer m.timingsMu.Unlock()
	m.startTotal = total
	m.startTimings = perModule
}

// lifecycleTimings returns a snapshot of the recorded lifecycle timings.
func (m *Manager) lifecycleTimings() LifecycleTimings {
	m.timingsMu.RLock()
	defer m.timingsMu.RUnlock()
	return LifecycleTimings{
		InitModules:  m.initTotal,
		StartModules: m.startTotal,
		ModuleInit:   sortedModuleTimings(m.initTimings),
		ModuleStart:  sortedModuleTimings(m.startTimings),
	}
}

// sortedModuleTimings converts a name -> duration map into a slice sorted by
// module name, so that lifecycle timings marshal deterministically like
// every other diagnostics field. It returns nil for an empty or nil input so
// the field is omitted from JSON via omitempty rather than rendered as an
// empty array before any phase has run.
func sortedModuleTimings(in map[string]time.Duration) []ModuleTiming {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModuleTiming, 0, len(in))
	for name, d := range in {
		out = append(out, ModuleTiming{Name: name, DurationNs: d})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// runPhase executes a lifecycle phase (e.g. InitModules or StartModules)
// over ordered modules. It returns the number of modules successfully
// processed, a map of per-module wall-clock durations for the modules that
// were attempted (keyed by module name, populated regardless of whether the
// phase ultimately succeeded), whether the module at ordered[count] (if any)
// was actually invoked and returned the error (as opposed to the phase being
// cancelled via ctx.Err() before that module was ever attempted), and the
// first error encountered. phase names the parent span and appears in the
// cancellation message; moduleSpanPrefix names each per-module span; action
// appears in error messages ("init", "start", etc.).
//
// The "attempted" return value reports whether the error came from a
// module's runFn rather than from the context being cancelled before the
// next module.
func (m *Manager) runPhase(
	ctx context.Context,
	phase, moduleSpanPrefix, action string,
	ordered []Module,
	runFn func(context.Context, Module) error,
) (count int, timings map[string]time.Duration, attempted bool, err error) {
	ctx, span := m.startSpan(ctx, phase, map[string]any{
		"modulex.module_count": len(ordered),
	})
	defer span.End()

	timings = make(map[string]time.Duration, len(ordered))
	for _, mod := range ordered {
		if cErr := ctx.Err(); cErr != nil {
			return count, timings, false, fmt.Errorf("%s cancelled: %w", action, cErr)
		}

		modCtx, modSpan := m.startSpan(ctx, fmt.Sprintf("%s:%s", moduleSpanPrefix, mod.Name()), map[string]any{
			"modulex.module_name": mod.Name(),
		})
		modStart := time.Now()
		runErr := runFn(modCtx, mod)
		timings[mod.Name()] = time.Since(modStart)
		if runErr != nil {
			modSpan.RecordError(runErr)
			modSpan.End()
			span.RecordError(runErr)
			return count, timings, true, fmt.Errorf("failed to %s module %q: %w", action, mod.Name(), runErr)
		}
		modSpan.End()
		count++
	}
	return count, timings, false, nil
}

// InitModules sorts the modules topologically based on dependencies,
// then initializes them sequentially in dependency order inside trace spans.
//
// If a module fails to initialize, all previously initialized modules are
// stopped in reverse order and the manager moves to the stopped state.
func (m *Manager) InitModules(ctx context.Context) error {
	state, err := m.transitionToInitializing()
	if err != nil {
		return fmt.Errorf("%w: InitModules called in %q state", ErrInvalidLifecycleState, state)
	}

	ordered, err := m.lockSortedModules()
	if err != nil {
		return m.finalizeInitFailure(ctx, err, nil)
	}

	phaseStart := time.Now()
	initializedCount, moduleTimings, _, initErr := m.runPhase(ctx, "InitModules", "InitModule", "init", ordered, func(ctx context.Context, mod Module) error {
		return mod.Init(ctx, m)
	})
	m.recordInitTiming(time.Since(phaseStart), moduleTimings)
	if initErr != nil {
		return m.finalizeInitFailure(ctx, initErr, ordered[:initializedCount])
	}

	m.setState(StateInitialized)
	return nil
}

func (m *Manager) transitionToInitializing() (LifecycleState, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.state != StateConfiguring {
		return m.state, fmt.Errorf("%w: transition requested in %q state", ErrInvalidLifecycleState, m.state)
	}
	m.state = StateInitializing
	return StateInitializing, nil
}

func (m *Manager) lockSortedModules() ([]Module, error) {
	m.mu.Lock()
	ordered, err := m.sortModules()
	if err != nil {
		m.orderedMods = nil
		m.mu.Unlock()
		return nil, err
	}
	m.orderedMods = ordered
	m.mu.Unlock()
	return ordered, nil
}

func (m *Manager) finalizeInitFailure(ctx context.Context, err error, initialized []Module) error {
	return m.finalizeFailure(ctx, err,
		func(ctx context.Context) error { return m.rollback(ctx, initialized, "init rollback") },
		func() {
			m.mu.Lock()
			m.orderedMods = nil
			m.mu.Unlock()
		},
	)
}

// finalizeFailure joins shutdown-related errors, rolls back the phase, runs
// an optional cleanup hook, closes the event bus, and transitions the manager
// to the stopped state.
func (m *Manager) finalizeFailure(ctx context.Context, err error, rollback func(context.Context) error, cleanup func()) error {
	if waitErr := m.waitForTasks(ctx); waitErr != nil {
		err = errors.Join(err, waitErr)
	}
	if rollbackErr := rollback(ctx); rollbackErr != nil {
		err = errors.Join(err, rollbackErr)
	}
	if closeErr := m.closeEventBus(ctx); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	if cleanup != nil {
		cleanup()
	}
	m.setState(StateStopped)
	return err
}

// StartModules starts all registered modules in topological dependency order inside trace spans.
//
// If a module fails to start, all previously started modules are stopped in
// reverse order and the manager moves to the stopped state.
func (m *Manager) StartModules(ctx context.Context) error {
	m.stateMu.Lock()
	state := m.state
	if state != StateInitialized {
		m.stateMu.Unlock()
		return fmt.Errorf("%w: StartModules called in %q state", ErrInvalidLifecycleState, state)
	}
	m.state = StateStarting
	m.stateMu.Unlock()

	m.mu.RLock()
	mods := make([]Module, len(m.orderedMods))
	copy(mods, m.orderedMods)
	m.mu.RUnlock()

	phaseStart := time.Now()
	_, moduleTimings, _, startErr := m.runPhase(ctx, "StartModules", "StartModule", "start", mods, m.startModule)
	m.recordStartTiming(time.Since(phaseStart), moduleTimings)
	if startErr != nil {
		// Roll back every module, not only the ones that started: all of
		// them were initialized, and Init may have acquired resources (a
		// pool, a listener) that only Stop releases. The manager ends in
		// StateStopped, so a later StopModules is a no-op and could not
		// release them either. This matches init-failure rollback and
		// shutdown from StateInitialized; see the Stopper doc comment for
		// the states Stop must tolerate.
		return m.finalizeFailure(ctx, startErr,
			func(ctx context.Context) error { return m.rollback(ctx, mods, "start rollback") },
			nil,
		)
	}

	m.setState(StateRunning)
	return nil
}

// rollback stops modules in reverse order during failure recovery. Only
// modules that implement Stopper are stopped. Errors from individual stops
// are joined together.
func (m *Manager) rollback(ctx context.Context, mods []Module, phase string) error {
	var errs []error
	for i := len(mods) - 1; i >= 0; i-- {
		mod := mods[i]
		if err := m.stopModule(ctx, mod, phase); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// startModule invokes mod.Start if the module implements Starter. Modules that
// do not implement Starter are skipped without error.
func (m *Manager) startModule(ctx context.Context, mod Module) error {
	if s, ok := mod.(Starter); ok {
		return s.Start(ctx)
	}
	return nil
}

// stopModule invokes mod.Stop if the module implements Stopper. Modules that do
// not implement Stopper are skipped without error. The phase string is used for
// error messages.
func (m *Manager) stopModule(ctx context.Context, mod Module, phase string) error {
	if s, ok := mod.(Stopper); ok {
		if err := s.Stop(ctx); err != nil {
			m.loggerCtx.ErrorContext(ctx, "failed to stop module",
				slog.String(logKeyModule, mod.Name()),
				slog.String(logKeyPhase, phase),
				slog.Any(logKeyError, err),
			)
			return fmt.Errorf("failed to stop module %q during %s: %w", mod.Name(), phase, err)
		}
	}
	return nil
}

// StopModules cancels supervised tasks, stops registered modules in reverse
// topological order when they were running, and closes the EventBus.
//
// StopModules is idempotent: calling it multiple times returns nil without
// re-executing shutdown logic. It is context-aware and joins all shutdown
// errors so that no failure is silently dropped.
//
// StopModules returns ErrInvalidLifecycleState if called while InitModules or
// StartModules is concurrently in progress on another goroutine (i.e. the
// manager is in StateInitializing or StateStarting). Those phases iterate
// modules without holding the manager's state lock, so racing a concurrent
// StopModules against them cannot be done safely: it would let StopModules
// tear down tasks and the event bus while a module's Init/Start is still
// running, and could have the in-progress phase overwrite StateStopped with
// StateInitialized/StateRunning once it completes, silently breaking the
// idempotency guarantee above. To cancel an in-flight InitModules or
// StartModules call, cancel the context passed to it instead; call
// StopModules once it returns.
func (m *Manager) StopModules(ctx context.Context) error {
	m.stateMu.Lock()
	state := m.state
	switch state {
	case StateStopped, StateStopping:
		m.stateMu.Unlock()
		return nil
	case StateConfiguring, StateInitialized, StateRunning:
		// proceed with shutdown
	case StateInitializing, StateStarting:
		m.stateMu.Unlock()
		return fmt.Errorf("%w: StopModules called while InitModules/StartModules is in progress (%q); cancel its context and wait for it to return instead", ErrInvalidLifecycleState, state)
	default:
		m.stateMu.Unlock()
		return fmt.Errorf("%w: StopModules called in %q state", ErrInvalidLifecycleState, state)
	}
	m.state = StateStopping
	// Cancel the task context while we still hold stateMu so that new Go calls
	// are rejected and existing tasks receive cancellation before we release the
	// shutdown gate. Lock order is stateMu then taskMu, matching Go in
	// tasks.go.
	m.taskMu.Lock()
	m.taskCancel()
	m.taskMu.Unlock()
	m.stateMu.Unlock()

	ctx, span := m.startSpan(ctx, "StopModules", nil)
	defer span.End()

	var errs []error
	if err := m.waitForTasks(ctx); err != nil {
		errs = append(errs, err)
	}

	// Stop every module that reached at least StateInitialized, not only
	// ones that reached StateRunning: m.orderedMods is populated once
	// InitModules succeeds for all modules (i.e. as soon as origState is
	// StateInitialized or StateRunning) and stays nil/empty if the manager
	// never got past StateConfiguring, so this is safe to run unconditionally
	// -- it is a no-op when there is nothing to stop. Without this, a
	// shutdown that happens from StateInitialized (StartModules was never
	// called) would never call Stop on any module, leaking resources
	// acquired during Init (DB pools, listeners). See the Stopper doc
	// comment for the matching contract: Stop must tolerate being called on
	// a module that was initialized but never started.
	m.mu.RLock()
	mods := make([]Module, len(m.orderedMods))
	copy(mods, m.orderedMods)
	m.mu.RUnlock()

	span.SetAttributes(map[string]any{"modulex.module_count": len(mods)})

	// A module later in the stop order (earlier reverse-iteration index)
	// being slow, or the caller's deadline already having expired before
	// this loop starts, must not starve every module before it from ever
	// getting a Stop call: that would skip buffer flushes and connection
	// closes for modules that would otherwise shut down quickly. So this
	// deliberately keeps calling Stop on every remaining module even once
	// ctx is done, passing the already-expired ctx through so a Stop
	// implementation can fast-path/no-op on it if it chooses (the same
	// already-expired-context tolerance documented on EventBus.Close and
	// used by this repo's own adapters, e.g. nats/jetstream.go), rather than
	// breaking out of the loop on the first ctx.Err().
	if err := ctx.Err(); err != nil {
		errs = append(errs, fmt.Errorf("stop context already done before stopping modules: %w", err))
	}
	for i := len(mods) - 1; i >= 0; i-- {
		mod := mods[i]
		modCtx, modSpan := m.startSpan(ctx, fmt.Sprintf("%s:%s", stopModuleSpanPrefix, mod.Name()), map[string]any{
			"modulex.module_name": mod.Name(),
		})
		if err := m.stopModule(modCtx, mod, "stop"); err != nil {
			modSpan.RecordError(err)
			errs = append(errs, err)
		}
		modSpan.End()
	}

	if err := m.closeEventBus(ctx); err != nil {
		errs = append(errs, err)
	}

	m.setState(StateStopped)
	return errors.Join(errs...)
}
