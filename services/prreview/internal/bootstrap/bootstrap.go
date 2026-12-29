// Package bootstrap holds the process start-up helpers shared by the
// receiver and worker commands: environment lookup, backend selection for
// the store and the NATS JetStream connection, and the hardened HTTP
// server with graceful shutdown. Every helper returns an error rather than
// exiting, so each main has exactly one exit point and deferred cleanup
// always runs.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/nats-io/nats.go"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/store"
)

// Structured-log attribute keys.
const (
	LogKeyBackend = "backend"
	LogKeyError   = "error"
	LogKeyPort    = "port"
)

// ShutdownTimeout bounds how long Serve waits for in-flight requests after
// its context is cancelled. Cloud Run sends SIGKILL 10s after SIGTERM, so
// waiting longer there gains nothing; a k8s pod's default 30s grace period
// comfortably covers it.
const ShutdownTimeout = 10 * time.Second

// Start-up errors.
const (
	ErrMissingEnv     apperrors.Error = "missing required environment variable"
	ErrInvalidEnv     apperrors.Error = "invalid environment variable"
	ErrUnknownBackend apperrors.Error = "unknown backend"
)

// Store is the union of store capabilities the commands need from
// whichever backend STORE_BACKEND selects: it carries the methods of
// receiver.DedupStore, worker.JobStore and worker.Ledger, spelled out here
// so bootstrap depends on neither command's package. It is named Store,
// not JobStore, because it is the whole backend (dedup, jobs and ledger),
// handed to both commands. store.Firestore and store.Postgres both satisfy
// it; deps_test.go pins that.
type Store interface {
	// Seen and Forget are the receiver's delivery dedup (MOD-83).
	Seen(ctx context.Context, deliveryID string, ttl time.Duration) (bool, error)
	Forget(ctx context.Context, deliveryID string) error
	// Mutate and Get are the worker's job documents and lease.
	Mutate(ctx context.Context, key store.JobKey, mutate func(store.Job) store.Job) (store.Job, error)
	Get(ctx context.Context, key store.JobKey) (store.Job, error)
	// Add and Total are the worker's per-installation usage ledger (MOD-87).
	Add(ctx context.Context, installationID, reviews, tokens int64) error
	Total(ctx context.Context, installationID int64) (store.Usage, error)
	// Close releases the underlying Firestore client or Postgres pool.
	Close() error
}

// RequireEnv returns the named environment variable, or an error wrapping
// ErrMissingEnv if it is unset or empty.
func RequireEnv(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%w: %s", ErrMissingEnv, name)
	}
	return v, nil
}

// RequireEnvs returns the named environment variables in order, or the
// first RequireEnv error.
func RequireEnvs(names ...string) ([]string, error) {
	values := make([]string, len(names))
	for i, name := range names {
		v, err := RequireEnv(name)
		if err != nil {
			return nil, err
		}
		values[i] = v
	}
	return values, nil
}

// Run is a command's whole lifecycle: it builds the JSON logger, runs run
// with a context that SIGINT or SIGTERM cancels (how Cloud Run and k8s ask
// the process to stop, which starts Serve's graceful shutdown), logs any
// error, and returns the process exit code. main passes the code to
// os.Exit, so a command has exactly one exit point and every deferred
// cleanup inside run has already happened.
func Run(name string, run func(context.Context, *slog.Logger) error) int {
	current = ReleaseFromEnv(name)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		// ctx may already be cancelled by the signal; keep its values
		// (trace correlation) but not its cancellation for this last line.
		log.ErrorContext(context.WithoutCancel(ctx), name+" exited", LogKeyError, err)
		return 1
	}
	return 0
}

// EnvOr returns the named environment variable, or def if it is unset or
// empty.
func EnvOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// EnvInt returns the named environment variable parsed as an integer, or
// def if it is unset or empty. A value that does not parse, or is below
// minimum, is an error wrapping ErrInvalidEnv: a typo in deployment config
// fails start-up instead of silently running with the default.
func EnvInt(name string, def, minimum int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minimum {
		return 0, fmt.Errorf("%w: %s=%q (want an integer >= %d)", ErrInvalidEnv, name, v, minimum)
	}
	return n, nil
}

// EnvDuration returns the named environment variable parsed with
// time.ParseDuration, or def if it is unset or empty. A value that does
// not parse, or is not positive, is an error wrapping ErrInvalidEnv.
func EnvDuration(name string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%w: %s=%q (want a positive duration such as 20m)", ErrInvalidEnv, name, v)
	}
	return d, nil
}

// OpenStore selects the store backend per STORE_BACKEND.
func OpenStore(ctx context.Context) (Store, error) {
	switch backend := EnvOr("STORE_BACKEND", "firestore"); backend {
	case "firestore":
		project, err := RequireEnv("GOOGLE_CLOUD_PROJECT")
		if err != nil {
			return nil, err
		}
		fs, err := firestore.NewClient(ctx, project)
		if err != nil {
			return nil, fmt.Errorf("firestore client: %w", err)
		}
		return &store.Firestore{Client: fs}, nil
	case "postgres":
		dsn, err := RequireEnv("POSTGRES_DSN")
		if err != nil {
			return nil, err
		}
		pg, err := store.NewPostgres(dsn)
		if err != nil {
			return nil, fmt.Errorf("postgres open: %w", err)
		}
		return pg, nil
	default:
		return nil, fmt.Errorf("%w: STORE_BACKEND=%q", ErrUnknownBackend, backend)
	}
}

// ConnectJetStream connects to NATS_URL and ensures the NATS_STREAM
// review stream exists. The caller owns the returned connection and
// should drain it on shutdown.
func ConnectJetStream() (*nats.Conn, nats.JetStreamContext, error) {
	conn, err := nats.Connect(EnvOr("NATS_URL", nats.DefaultURL))
	if err != nil {
		return nil, nil, fmt.Errorf("nats connect: %w", err)
	}
	js, err := conn.JetStream()
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("nats jetstream: %w", err)
	}
	stream := EnvOr("NATS_STREAM", "PRREVIEW_REVIEWS")
	if err := queue.EnsureStream(js, stream, queue.ReviewsStreamSubjects()...); err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("nats ensure stream: %w", err)
	}
	return conn, js, nil
}

// HealthMux returns a mux serving only /health and /version.
func HealthMux() *http.ServeMux {
	mux := http.NewServeMux()
	AddHealth(mux)
	return mux
}

// AddHealth registers the /health endpoint and GET /version (the release Run read) on mux.
func AddHealth(mux *http.ServeMux) {
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	AddVersion(mux, current)
}

// Serve listens on $PORT (default 8080) with explicit server timeouts until
// ctx is cancelled, then shuts down gracefully: it stops accepting
// connections and waits up to ShutdownTimeout for in-flight requests to
// finish. It returns nil after a clean shutdown and an error if the server
// could not start, failed while serving, or did not drain in time. msg and
// attrs are logged once on start, after the port attribute.
func Serve(ctx context.Context, mux *http.ServeMux, log *slog.Logger, msg string, attrs ...any) error {
	port := EnvOr("PORT", "8080")
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", ":"+port)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	log.InfoContext(ctx, msg, append([]any{LogKeyPort, port}, attrs...)...)
	return serve(ctx, ln, newServer(WithRelease(mux, current)), log, ShutdownTimeout)
}

// newServer returns an http.Server with explicit timeouts: the default
// http.Server has none, which leaves the endpoint open to slowloris-style
// connection exhaustion. BaseContext is deliberately left unset, so request
// contexts are not cancelled by the shutdown signal and an in-flight review
// can finish inside the shutdown window.
func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// serve runs server on ln until ctx is cancelled, then shuts it down,
// waiting at most timeout for in-flight requests.
func serve(ctx context.Context, ln net.Listener, server *http.Server, log *slog.Logger, timeout time.Duration) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(ln) }()

	select {
	case err := <-serveErr:
		// The server stopped on its own before any shutdown was asked
		// for; Serve always returns a non-nil error, so this is a failure.
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	log.InfoContext(context.WithoutCancel(ctx), "shutting down; draining in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
