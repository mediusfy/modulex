// Package sqldb provides a Modulex lifecycle and readiness module for a
// stdlib *sql.DB without introducing external driver dependencies to the
// modulex root module.
package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
)

// Sentinel errors returned by sqldb.
const (
	ErrNilDB apperrors.Error = "sqldb: database handle must not be nil"
)

type options struct {
	checkName   string
	serviceName string
	deps        []string
	pingTimeout time.Duration
	pingOnInit  bool
}

// Option configures a sqldb module.
type Option func(*options)

// WithReadinessCheckName overrides the readiness check name registered on
// Init. By default, the module name is used.
func WithReadinessCheckName(name string) Option {
	return func(o *options) {
		o.checkName = name
	}
}

// WithServiceName registers the *sql.DB in the modulex Registry under name
// during Init so dependent modules can resolve it.
func WithServiceName(name string) Option {
	return func(o *options) {
		o.serviceName = name
	}
}

// WithDependsOn declares module dependencies for the database module.
func WithDependsOn(deps ...string) Option {
	return func(o *options) {
		o.deps = append(o.deps, deps...)
	}
}

// WithPingTimeout bounds each readiness PingContext call (and optional
// init-time ping) with a timeout when d > 0.
func WithPingTimeout(d time.Duration) Option {
	return func(o *options) {
		o.pingTimeout = d
	}
}

// WithPingOnInit causes Init to verify database connectivity with PingContext
// before reporting success.
func WithPingOnInit() Option {
	return func(o *options) {
		o.pingOnInit = true
	}
}

type dbModule struct {
	modulex.BaseModule
	db         *sql.DB
	driverName string
	dsn        string
	openOnInit bool
	cfg        options
}

// NewModule returns a modulex.Module that registers a readiness check calling
// db.PingContext(ctx) on Init and closes db on Stop.
func NewModule(name string, db *sql.DB, opts ...Option) modulex.Module {
	cfg := resolveOptions(name, opts)
	return &dbModule{
		BaseModule: modulex.BaseModule{
			ModuleName: name,
			Deps:       cfg.deps,
		},
		db:  db,
		cfg: cfg,
	}
}

// OpenModule returns a modulex.Module that calls sql.Open(driverName, dsn) on
// Init, registers a readiness check calling db.PingContext(ctx), and closes
// the database handle on Stop.
func OpenModule(name, driverName, dsn string, opts ...Option) modulex.Module {
	cfg := resolveOptions(name, opts)
	return &dbModule{
		BaseModule: modulex.BaseModule{
			ModuleName: name,
			Deps:       cfg.deps,
		},
		driverName: driverName,
		dsn:        dsn,
		openOnInit: true,
		cfg:        cfg,
	}
}

func resolveOptions(name string, opts []Option) options {
	cfg := options{checkName: name}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.checkName == "" {
		cfg.checkName = name
	}
	return cfg
}

func (m *dbModule) Init(ctx context.Context, reg modulex.Registry) (err error) {
	if m.openOnInit {
		db, openErr := sql.Open(m.driverName, m.dsn)
		if openErr != nil {
			return fmt.Errorf("sqldb: open %q: %w", m.driverName, openErr)
		}
		m.db = db
		defer func() {
			if err != nil {
				_ = m.db.Close()
				m.db = nil
			}
		}()
	}
	if m.db == nil {
		return ErrNilDB
	}

	if m.cfg.pingOnInit {
		if err := m.ping(ctx); err != nil {
			return fmt.Errorf("sqldb: initial ping failed: %w", err)
		}
	}

	if m.cfg.serviceName != "" {
		if err := reg.RegisterService(m.cfg.serviceName, m.db); err != nil {
			return fmt.Errorf("sqldb: register service %q: %w", m.cfg.serviceName, err)
		}
	}

	if err := reg.RegisterReadinessCheck(m.cfg.checkName, m.ping); err != nil {
		return fmt.Errorf("sqldb: register readiness check %q: %w", m.cfg.checkName, err)
	}
	return nil
}

func (m *dbModule) Stop(context.Context) error {
	if m.db == nil {
		return nil
	}
	return m.db.Close()
}

func (m *dbModule) ping(ctx context.Context) error {
	if m.cfg.pingTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, m.cfg.pingTimeout)
		defer cancel()
	}
	return m.db.PingContext(ctx)
}
