// Package app boots a Modulex service: Run owns the
// construct-manager, register-modules, signal-context, Init/Start/wait/Stop
// skeleton that every entrypoint otherwise repeats.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mediusfy/modulex"
)

// defaultShutdownTimeout bounds the final StopModules call when the caller
// does not override it via WithShutdownTimeout.
const defaultShutdownTimeout = 15 * time.Second

// options holds the resolved configuration for Run, built up from the
// supplied Option values.
type options struct {
	ctx             func() context.Context
	signals         []os.Signal
	shutdownTimeout time.Duration
	managerOpts     []modulex.ManagerOption
	setup           func(*modulex.Manager) error
	moduleFactories []func(*modulex.Manager) ([]modulex.Module, error)
	preStop         []func(context.Context) error
	postStop        []func(context.Context) error
}

// Option configures Run.
type Option func(*options)

// WithContext sets the base context Run derives its signal-aware lifecycle
// context from. Defaults to context.Background().
func WithContext(ctx context.Context) Option {
	return func(o *options) {
		o.ctx = func() context.Context { return ctx }
	}
}

// WithSignals overrides the OS signals that trigger shutdown. Defaults to
// os.Interrupt and syscall.SIGTERM.
func WithSignals(sig ...os.Signal) Option {
	return func(o *options) {
		o.signals = sig
	}
}

// WithShutdownTimeout bounds the final StopModules call. Defaults to 15 seconds.
func WithShutdownTimeout(d time.Duration) Option {
	return func(o *options) {
		o.shutdownTimeout = d
	}
}

// WithManagerOptions passes additional modulex.ManagerOption values through
// to modulex.NewManager.
func WithManagerOptions(opts ...modulex.ManagerOption) Option {
	return func(o *options) {
		o.managerOpts = append(o.managerOpts, opts...)
	}
}

// WithSetup registers a hook that runs against the constructed Manager after
// NewManager but before modules are registered and initialized.
func WithSetup(fn func(*modulex.Manager) error) Option {
	return func(o *options) {
		o.setup = fn
	}
}

// WithModuleFactory registers a factory that produces additional modules from
// the constructed Manager after WithSetup runs and before modules are
// registered and initialized. Factory-produced modules are appended after the
// modules slice passed directly to Run.
func WithModuleFactory(fn func(*modulex.Manager) ([]modulex.Module, error)) Option {
	return func(o *options) {
		o.moduleFactories = append(o.moduleFactories, fn)
	}
}

// WithPreStop registers a hook that runs immediately before
// modulex.Manager.StopModules, sharing its shutdown-timeout context.
// Hooks run in registration order. A caller with domain shutdown logic
// that must complete before modules stop (e.g. draining in-flight
// requests) should register it here rather than hand-rolling a shutdown
// sequence around Run. An error does not stop StopModules or any
// remaining hooks from running; all errors are joined into Run's return
// value.
//
// The hook also runs if InitModules or StartModules fails and Run exits
// early, since the same pre-stop -> StopModules -> post-stop sequence is
// used for that cleanup path. The hook must not assume any module or
// Start-phase state was fully initialized when this happens.
func WithPreStop(fn func(context.Context) error) Option {
	return func(o *options) {
		o.preStop = append(o.preStop, fn)
	}
}

// WithPostStop registers a hook that runs immediately after
// modulex.Manager.StopModules, sharing its shutdown-timeout context.
// Hooks run in registration order, and run even if StopModules or an
// earlier hook returned an error, so cleanup of resources set up outside
// the Manager (e.g. shutting down a tracer provider) is never skipped. All
// errors are joined into Run's return value.
//
// The hook also runs if InitModules or StartModules fails and Run exits
// early, since the same pre-stop -> StopModules -> post-stop sequence is
// used for that cleanup path. The hook must not assume any module or
// Start-phase state was fully initialized when this happens.
func WithPostStop(fn func(context.Context) error) Option {
	return func(o *options) {
		o.postStop = append(o.postStop, fn)
	}
}

// Run constructs a modulex.Manager, registers modules, and drives the full
// Init -> Start -> wait-for-shutdown -> Stop lifecycle. A caller with
// shutdown steps of its own to sequence around StopModules (e.g. an
// application-level Shutdown before it, or a tracer provider's Shutdown
// after it) should use WithPreStop/WithPostStop rather than reimplementing
// this lifecycle by hand.
func Run(logger *slog.Logger, configLoader func(target any) error, modules []modulex.Module, opts ...Option) (err error) {
	if logger == nil {
		logger = slog.Default()
	}

	cfg := newOptions(opts)

	managerOpts := append([]modulex.ManagerOption{
		modulex.WithLogger(logger),
		modulex.WithConfigLoader(configLoader),
	}, cfg.managerOpts...)

	mgr, err := modulex.NewManager(managerOpts...)
	if err != nil {
		return fmt.Errorf("app: failed to construct manager: %w", err)
	}

	ctx, stop := signal.NotifyContext(cfg.ctx(), cfg.signals...)
	defer stop()

	// Ensure resources are stopped if setup, module registration, Init, or
	// Start fails midway. This defer is registered immediately after mgr and
	// the signal-aware ctx exist -- before cfg.setup and RegisterModule run
	// -- so a WithSetup hook that already started something (e.g. an
	// EventBus constructed via WithManagerOptions, or a task spawned during
	// setup) is cleaned up on any later error, not only on an
	// InitModules/StartModules failure. The cleanup error is joined into
	// Run's named return value, per WithPreStop/WithPostStop's documented
	// contract that hook (and StopModules) errors are joined into Run's
	// return value regardless of why Run exits early.
	var fullyStarted bool
	defer func() {
		if !fullyStarted {
			if stopErr := cfg.runStop(ctx, mgr); stopErr != nil {
				err = errors.Join(err, stopErr)
			}
		}
	}()

	if err := cfg.startModules(ctx, mgr, modules); err != nil {
		return err
	}

	fullyStarted = true
	logger.InfoContext(ctx, "application running")

	<-ctx.Done()
	// Stop intercepting the configured signals as soon as the shutdown
	// context fires, not only via the deferred stop() call at the very end
	// of Run (which only runs once runStop below has returned). If the
	// shutdown sequence itself hangs, a second SIGINT/SIGTERM from the
	// operator would otherwise be silently absorbed by this already-done
	// context; calling stop() now reverts those signals to their default
	// disposition (process termination) so a second signal can still force
	// an exit. signal.NotifyContext's stop function is idempotent, so the
	// deferred call above remains safe.
	stop()
	logger.InfoContext(ctx, "shutdown signal received, stopping modules")

	return cfg.runStop(ctx, mgr)
}

// newOptions applies opts on top of the defaults.
func newOptions(opts []Option) *options {
	cfg := &options{
		ctx:             context.Background,
		signals:         []os.Signal{os.Interrupt, syscall.SIGTERM},
		shutdownTimeout: defaultShutdownTimeout,
	}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg
}

// runStop drives the shared pre-stop -> StopModules -> post-stop sequence.
// It is used both by the normal shutdown path and by the early-exit cleanup
// path if setup, module registration, Init, or Start fails midway, so
// WithPostStop hooks (e.g. shutting down a tracer provider) are never
// skipped regardless of why Run is returning.
func (cfg *options) runStop(ctx context.Context, mgr *modulex.Manager) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.shutdownTimeout)
	defer cancel()

	var errs []error
	for _, hook := range cfg.preStop {
		if err := hook(stopCtx); err != nil {
			errs = append(errs, fmt.Errorf("app: pre-stop hook failed: %w", err))
		}
	}
	if err := mgr.StopModules(stopCtx); err != nil {
		errs = append(errs, fmt.Errorf("app: stop failed: %w", err))
	}
	for _, hook := range cfg.postStop {
		if err := hook(stopCtx); err != nil {
			errs = append(errs, fmt.Errorf("app: post-stop hook failed: %w", err))
		}
	}
	return errors.Join(errs...)
}

// startModules runs the setup hook, registers modules, then initializes and
// starts them.
func (cfg *options) startModules(ctx context.Context, mgr *modulex.Manager, modules []modulex.Module) error {
	if cfg.setup != nil {
		if err := cfg.setup(mgr); err != nil {
			return fmt.Errorf("app: setup failed: %w", err)
		}
	}

	allModules := make([]modulex.Module, 0, len(modules))
	allModules = append(allModules, modules...)
	for _, factory := range cfg.moduleFactories {
		if factory == nil {
			continue
		}
		produced, err := factory(mgr)
		if err != nil {
			return fmt.Errorf("app: module factory failed: %w", err)
		}
		allModules = append(allModules, produced...)
	}

	for i, mod := range allModules {
		if mod == nil {
			return fmt.Errorf("app: module at index %d: %w", i, modulex.ErrModuleNil)
		}
		if err := mgr.RegisterModule(mod); err != nil {
			return fmt.Errorf("app: failed to register module %q: %w", mod.Name(), err)
		}
	}

	if err := mgr.InitModules(ctx); err != nil {
		return fmt.Errorf("app: init failed: %w", err)
	}
	if err := mgr.StartModules(ctx); err != nil {
		return fmt.Errorf("app: start failed: %w", err)
	}
	return nil
}
