package modulex

import "context"

// BaseModule is an embeddable struct that provides default no-op
// implementations of Module, Starter, and Stopper. Embed it in a module
// struct and override only the lifecycle methods you need.
type BaseModule struct {
	ModuleName string
	Deps       []string
}

// Name returns ModuleName.
func (b BaseModule) Name() string {
	return b.ModuleName
}

// DependsOn returns Deps.
func (b BaseModule) DependsOn() []string {
	return b.Deps
}

// Init is a no-op initialization hook that returns nil.
func (BaseModule) Init(context.Context, Registry) error {
	return nil
}

// Start is a no-op startup hook that returns nil.
func (BaseModule) Start(context.Context) error {
	return nil
}

// Stop is a no-op shutdown hook that returns nil.
func (BaseModule) Stop(context.Context) error {
	return nil
}

type startFuncModule struct {
	BaseModule
	fn func(context.Context) error
}

func (m *startFuncModule) Start(ctx context.Context) error {
	if m.fn == nil {
		return nil
	}
	return m.fn(ctx)
}

// StartFunc returns a Module whose Start method invokes fn. Init and Stop
// are no-ops, and optional dependency module names may be supplied via deps.
func StartFunc(name string, fn func(context.Context) error, deps ...string) Module {
	return &startFuncModule{
		BaseModule: BaseModule{
			ModuleName: name,
			Deps:       deps,
		},
		fn: fn,
	}
}
