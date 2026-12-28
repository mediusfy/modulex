package httpx

import (
	"context"
	"net/http"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
)

// Server module errors.
const (
	ErrNilHandlerBuilder apperrors.Error = "httpx: buildHandler must not be nil"
	ErrNotManager        apperrors.Error = "httpx: registry must be a *modulex.Manager"
)

type serverModuleConfig struct {
	deps              []string
	readHeaderTimeout time.Duration
	serverConfig      func(*http.Server)
}

// ServerModuleOption configures NewServerModule.
type ServerModuleOption func(*serverModuleConfig)

// WithDependsOn declares module dependencies for the server module so it
// initializes and starts after the specified modules.
func WithDependsOn(deps ...string) ServerModuleOption {
	return func(c *serverModuleConfig) {
		c.deps = append(c.deps, deps...)
	}
}

// WithReadHeaderTimeout sets http.Server.ReadHeaderTimeout on the server
// constructed by NewServerModule.
func WithReadHeaderTimeout(d time.Duration) ServerModuleOption {
	return func(c *serverModuleConfig) {
		c.readHeaderTimeout = d
	}
}

// WithServerConfig applies a customizer to the *http.Server constructed by
// NewServerModule before Serve starts it.
func WithServerConfig(fn func(*http.Server)) ServerModuleOption {
	return func(c *serverModuleConfig) {
		c.serverConfig = fn
	}
}

type serverModule struct {
	name            string
	addr            string
	buildHandler    func(*modulex.Manager) http.Handler
	shutdownTimeout time.Duration
	cfg             serverModuleConfig
	mgr             *modulex.Manager
}

// NewServerModule returns a modulex.Module that builds an http.Handler from
// the *modulex.Manager and runs an *http.Server via Serve during Start. This
// removes the need to pre-allocate placeholder &http.Server{} pointers before
// app.Run constructs the Manager.
func NewServerModule(
	name, addr string,
	buildHandler func(*modulex.Manager) http.Handler,
	shutdownTimeout time.Duration,
	opts ...ServerModuleOption,
) modulex.Module {
	var cfg serverModuleConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &serverModule{
		name:            name,
		addr:            addr,
		buildHandler:    buildHandler,
		shutdownTimeout: shutdownTimeout,
		cfg:             cfg,
	}
}

func (m *serverModule) Name() string {
	return m.name
}

func (m *serverModule) DependsOn() []string {
	return m.cfg.deps
}

func (m *serverModule) Init(_ context.Context, reg modulex.Registry) error {
	if m.buildHandler == nil {
		return ErrNilHandlerBuilder
	}
	mgr, ok := reg.(*modulex.Manager)
	if !ok {
		return ErrNotManager
	}
	m.mgr = mgr
	return nil
}

const defaultReadHeaderTimeout = 10 * time.Second

func (m *serverModule) Start(ctx context.Context) error {
	readHeaderTimeout := m.cfg.readHeaderTimeout
	if readHeaderTimeout <= 0 {
		readHeaderTimeout = defaultReadHeaderTimeout
	}
	srv := &http.Server{
		Addr:              m.addr,
		Handler:           m.buildHandler(m.mgr),
		ReadHeaderTimeout: readHeaderTimeout,
	}
	if m.cfg.serverConfig != nil {
		m.cfg.serverConfig(srv)
	}
	_, err := Serve(ctx, m.mgr, m.name, srv, m.shutdownTimeout)
	return err
}
