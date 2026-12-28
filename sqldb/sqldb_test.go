package sqldb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/sqldb"
)

var registerDriverOnce sync.Once

type fakeState struct {
	pingErr atomic.Pointer[error]
	closed  atomic.Int32
}

var (
	statesMu sync.Mutex
	states   = map[string]*fakeState{}
)

type fakeDriver struct{}

func (fakeDriver) Open(dsn string) (driver.Conn, error) {
	statesMu.Lock()
	st := states[dsn]
	statesMu.Unlock()
	if st == nil {
		return nil, errors.New("unknown fake dsn")
	}
	return &fakeConn{state: st}, nil
}

type fakeConn struct {
	state *fakeState
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }
func (c *fakeConn) Close() error {
	c.state.closed.Add(1)
	return nil
}

func (c *fakeConn) Ping(context.Context) error {
	if errPtr := c.state.pingErr.Load(); errPtr != nil {
		return *errPtr
	}
	return nil
}

func newFakeDB(t *testing.T) (*sql.DB, *fakeState, string) {
	t.Helper()
	registerDriverOnce.Do(func() {
		sql.Register("modulex-fake", fakeDriver{})
	})

	dsn := t.Name()
	st := &fakeState{}
	statesMu.Lock()
	states[dsn] = st
	statesMu.Unlock()
	t.Cleanup(func() {
		statesMu.Lock()
		delete(states, dsn)
		statesMu.Unlock()
	})

	db, err := sql.Open("modulex-fake", dsn)
	require.NoError(t, err)
	return db, st, dsn
}

func newTestManager(t *testing.T) *modulex.Manager {
	t.Helper()
	mgr, err := modulex.NewManager(modulex.WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	return mgr
}

func TestNewModule(t *testing.T) {
	t.Run("registers readiness check and closes db on stop", func(t *testing.T) {
		db, st, _ := newFakeDB(t)
		mgr := newTestManager(t)

		mod := sqldb.NewModule("postgres", db,
			sqldb.WithReadinessCheckName("pg-ready"),
			sqldb.WithServiceName("db.primary"),
			sqldb.WithPingTimeout(time.Second),
		)

		require.NoError(t, mgr.RegisterModule(mod))
		require.NoError(t, mgr.InitModules(context.Background()))
		require.NoError(t, mgr.StartModules(context.Background()))

		resolved, err := mgr.ResolveService("db.primary")
		require.NoError(t, err)
		assert.Same(t, db, resolved)

		checks := mgr.ReadinessChecks()
		require.Contains(t, checks, "pg-ready")
		require.NoError(t, checks["pg-ready"](context.Background()))

		pingFail := errors.New("connection refused")
		st.pingErr.Store(&pingFail)
		err = checks["pg-ready"](context.Background())
		require.ErrorIs(t, err, pingFail)

		require.NoError(t, mgr.StopModules(context.Background()))
		assert.GreaterOrEqual(t, st.closed.Load(), int32(1))
	})

	t.Run("nil db returns ErrNilDB on Init", func(t *testing.T) {
		mgr := newTestManager(t)
		mod := sqldb.NewModule("postgres", nil)
		require.NoError(t, mgr.RegisterModule(mod))

		err := mgr.InitModules(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, sqldb.ErrNilDB)
	})

	t.Run("WithPingOnInit fails Init when ping fails", func(t *testing.T) {
		db, st, _ := newFakeDB(t)
		pingFail := errors.New("dial tcp: refused")
		st.pingErr.Store(&pingFail)

		mgr := newTestManager(t)
		mod := sqldb.NewModule("postgres", db, sqldb.WithPingOnInit())
		require.NoError(t, mgr.RegisterModule(mod))

		err := mgr.InitModules(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, pingFail)
	})

	t.Run("WithDependsOn sets dependencies", func(t *testing.T) {
		db, _, _ := newFakeDB(t)
		defer func() { _ = db.Close() }()

		mod := sqldb.NewModule("postgres", db, sqldb.WithDependsOn("config", "secrets"))
		assert.Equal(t, []string{"config", "secrets"}, mod.DependsOn())
	})
}

func TestOpenModule(t *testing.T) {
	t.Run("opens on Init, checks readiness, and closes on Stop", func(t *testing.T) {
		db, st, dsn := newFakeDB(t)
		require.NoError(t, db.Close())

		mgr := newTestManager(t)
		mod := sqldb.OpenModule("postgres", "modulex-fake", dsn, sqldb.WithPingOnInit())
		require.NoError(t, mgr.RegisterModule(mod))
		require.NoError(t, mgr.InitModules(context.Background()))
		require.NoError(t, mgr.StartModules(context.Background()))

		checks := mgr.ReadinessChecks()
		require.Contains(t, checks, "postgres")
		require.NoError(t, checks["postgres"](context.Background()))

		require.NoError(t, mgr.StopModules(context.Background()))
		assert.GreaterOrEqual(t, st.closed.Load(), int32(1))
	})

	t.Run("unknown driver fails Init", func(t *testing.T) {
		mgr := newTestManager(t)
		mod := sqldb.OpenModule("postgres", "nonexistent-driver", "dsn")
		require.NoError(t, mgr.RegisterModule(mod))

		err := mgr.InitModules(context.Background())
		require.Error(t, err)
	})
}
