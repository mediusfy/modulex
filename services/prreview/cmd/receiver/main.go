// Command receiver is the webhook receiver (Jira MOD-83). On Cloud Run it
// runs with min-instances 0; GitHub's ~10s webhook budget is honored by
// acking after dedup + enqueue, never after a review. On a self-hosted
// k3s cluster (STORE_BACKEND=postgres, QUEUE_BACKEND=nats) it runs as an
// ordinary always-on Deployment instead — scale-to-zero is a GCP-specific
// property of this service, not a requirement of the receiver/worker/
// engine pipeline itself.
//
// Environment:
//
//	PORT                    listen port (Cloud Run sets this)
//	WEBHOOK_SECRET          GitHub App webhook secret (inject via Secret
//	                        Manager secret env var or a k8s Secret, never a
//	                        plain env value)
//	RATE_LIMIT_PER_HOUR     per-installation accepted deliveries (default 60)
//
//	STORE_BACKEND           "firestore" (default) or "postgres"
//	GOOGLE_CLOUD_PROJECT    Firestore project (STORE_BACKEND=firestore)
//	POSTGRES_DSN            Postgres connection string (STORE_BACKEND=postgres);
//	                        apply store/migrations/001_init_schema.sql first
//
//	QUEUE_BACKEND           "cloudtasks" (default) or "nats"
//	TASKS_QUEUE_PATH        projects/{p}/locations/{l}/queues/{q} (QUEUE_BACKEND=cloudtasks)
//	WORKER_URL              worker Cloud Run task endpoint (QUEUE_BACKEND=cloudtasks)
//	INVOKER_SERVICE_ACCOUNT service account email for the OIDC task token (QUEUE_BACKEND=cloudtasks)
//	NATS_URL                NATS server URL (QUEUE_BACKEND=nats; default nats.DefaultURL)
//	NATS_STREAM             JetStream stream name for review tasks (QUEUE_BACKEND=nats; default "PRREVIEW_REVIEWS")
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"

	natsadapter "github.com/mediusfy/modulex/nats"
	"github.com/mediusfy/modulex/services/prreview/internal/bootstrap"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/ratelimit"
	"github.com/mediusfy/modulex/services/prreview/receiver"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	// SIGTERM is how Cloud Run and k8s ask the process to stop; cancelling
	// ctx starts the graceful shutdown in bootstrap.Serve, so a delivery
	// being deduped and enqueued is answered instead of dropped.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, log)
	stop()
	if err != nil {
		// ctx may already be cancelled by the signal; keep its values
		// (trace correlation) but not its cancellation for this last line.
		log.ErrorContext(context.WithoutCancel(ctx), "receiver exited", bootstrap.LogKeyError, err)
		os.Exit(1)
	}
}

// run wires the receiver from the environment and serves until ctx is
// cancelled.
func run(ctx context.Context, log *slog.Logger) error {
	limit := 60
	if v := os.Getenv("RATE_LIMIT_PER_HOUR"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}

	secret, err := bootstrap.RequireEnv("WEBHOOK_SECRET")
	if err != nil {
		return err
	}
	dedup, err := bootstrap.OpenStore(ctx)
	if err != nil {
		return err
	}
	enqueuer, closeEnqueuer, err := newEnqueuer(ctx, log)
	if err != nil {
		return err
	}
	defer closeEnqueuer()

	h := &receiver.Handler{
		Secret:   []byte(secret),
		Dedup:    dedup,
		DedupTTL: 24 * time.Hour,
		Queue:    enqueuer,
		Limiter:  ratelimit.New(limit, time.Hour),
		Log:      log,
	}

	mux := bootstrap.HealthMux()
	mux.Handle("/webhook", h)
	return bootstrap.Serve(ctx, mux, log, "receiver listening")
}

// newEnqueuer selects the queue backend per QUEUE_BACKEND. The returned
// func releases the backend's client and is safe to call once the server
// has shut down.
func newEnqueuer(ctx context.Context, log *slog.Logger) (queue.Enqueuer, func(), error) {
	switch backend := bootstrap.EnvOr("QUEUE_BACKEND", "cloudtasks"); backend {
	case "cloudtasks":
		queuePath, err := bootstrap.RequireEnv("TASKS_QUEUE_PATH")
		if err != nil {
			return nil, nil, err
		}
		workerURL, err := bootstrap.RequireEnv("WORKER_URL")
		if err != nil {
			return nil, nil, err
		}
		invoker, err := bootstrap.RequireEnv("INVOKER_SERVICE_ACCOUNT")
		if err != nil {
			return nil, nil, err
		}
		tasks, err := cloudtasks.NewClient(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("cloud tasks client: %w", err)
		}
		return &queue.CloudTasks{
			Client:                tasks,
			QueuePath:             queuePath,
			WorkerURL:             workerURL,
			InvokerServiceAccount: invoker,
		}, func() { _ = tasks.Close() }, nil
	case "nats":
		conn, js, err := bootstrap.ConnectJetStream()
		if err != nil {
			return nil, nil, err
		}
		bus := natsadapter.NewJetStreamEventBus(js, natsadapter.WithJetStreamLogger(log))
		return &queue.NATS{Bus: bus}, func() { _ = conn.Drain() }, nil
	default:
		return nil, nil, fmt.Errorf("%w: QUEUE_BACKEND=%q", bootstrap.ErrUnknownBackend, backend)
	}
}
