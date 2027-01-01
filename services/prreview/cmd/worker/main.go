// Command worker runs the review pipeline (Jira MOD-84). Under
// QUEUE_BACKEND=cloudtasks it is the Cloud Tasks-dispatched Cloud Run
// worker, pushed to over HTTP and deployed no-allow-unauthenticated (Cloud
// Run's IAM layer verifies the queue's OIDC token before a request reaches
// this process). Under QUEUE_BACKEND=nats it instead pulls review tasks
// itself from a JetStream durable consumer (self-hosted k3s deployments
// that have traded Cloud Tasks for a NATS cluster they already run); it
// still serves /health over HTTP for a k8s liveness/readiness probe, but
// the review pipeline runs on the consume loop, not an HTTP handler.
//
// Environment:
//
//	PORT                    listen port (Cloud Run sets this; also used
//	                        for the /health-only server under QUEUE_BACKEND=nats)
//	GITHUB_APP_ID           GitHub App ID
//	GITHUB_APP_PRIVATE_KEY  App private key PEM (Secret Manager secret env
//	                        or a k8s Secret)
//	LEASE_TTL               per-PR lease duration (default 20m)
//
//	GOOGLE_CLOUD_PROJECT    Secret Manager project for per-installation AI
//	                        config (tenants.SecretManager); required
//	                        regardless of STORE_BACKEND/QUEUE_BACKEND —
//	                        swapping the job store and task queue is this
//	                        change's whole scope, and tenant AI config
//	                        resolution is untouched
//
//	STORE_BACKEND           "firestore" (default) or "postgres"
//	POSTGRES_DSN            Postgres connection string (STORE_BACKEND=postgres);
//	                        apply store/migrations/001_init_schema.sql first
//
//	QUEUE_BACKEND           "cloudtasks" (default) or "nats"
//	TASKS_QUEUE_PATH        queue path for follow-up tasks (QUEUE_BACKEND=cloudtasks)
//	INVOKER_SERVICE_ACCOUNT OIDC service account for follow-up tasks (QUEUE_BACKEND=cloudtasks)
//	FLAGD_OFREP_URL         flagd OFREP origin for A/B variants (unset: none)
//	EXPERIMENT_FLAGS        comma-separated flag keys to evaluate (unset: every modulex flag)
//	RELEASE_VERSION/RELEASE_SHA build identity for GET /version and X-Release
//	NATS_URL                NATS server URL (QUEUE_BACKEND=nats; default nats.DefaultURL)
//	NATS_STREAM             JetStream stream name for review tasks (QUEUE_BACKEND=nats; default "PRREVIEW_REVIEWS")
//	NATS_CONSUMER           durable consumer name (QUEUE_BACKEND=nats; default "prreview-worker")
//	NATS_WORKER_CONCURRENCY number of competing durable-consumer pull loops,
//	                        approximating Cloud Tasks' max_concurrent_dispatches
//	                        (QUEUE_BACKEND=nats; default 5)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"

	"github.com/mediusfy/modulex/apperrors"
	natsadapter "github.com/mediusfy/modulex/nats"
	"github.com/mediusfy/modulex/services/prreview/ai"
	"github.com/mediusfy/modulex/services/prreview/engine"
	"github.com/mediusfy/modulex/services/prreview/githubauth"
	"github.com/mediusfy/modulex/services/prreview/internal/bootstrap"
	"github.com/mediusfy/modulex/services/prreview/internal/disposition"
	"github.com/mediusfy/modulex/services/prreview/internal/flags"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/tenants"
	"github.com/mediusfy/modulex/services/prreview/webhook"
	"github.com/mediusfy/modulex/services/prreview/worker"
)

// Structured-log attribute keys specific to the worker.
const (
	logKeyConcurrency = "concurrency"
	logKeyConsumer    = "consumer"
)

// Errors the worker reports.
const (
	errInvalidOrigin       apperrors.Error = "invalid review origin"
	errInvalidHost         apperrors.Error = "invalid task host"
	errInvalidAllowedHosts apperrors.Error = "invalid ALLOWED_TASK_HOSTS"
	errUnreadableTask      apperrors.Error = "unreadable body"
	errMalformedTask       apperrors.Error = "malformed task"
	errReviewFailed        apperrors.Error = "review failed; task will retry"
)

func main() {
	os.Exit(bootstrap.Run("worker", run))
}

// run wires the worker from the environment and serves until ctx is
// cancelled. It is main's only fallible step, so every start-up failure
// returns here instead of exiting from deep inside the wiring.
func run(ctx context.Context, log *slog.Logger) error {
	w, cleanup, err := buildWorker(ctx, log)
	if err != nil {
		return err
	}
	defer cleanup()

	switch backend := bootstrap.EnvOr("QUEUE_BACKEND", "cloudtasks"); backend {
	case "cloudtasks":
		return runCloudTasksWorker(ctx, w, log)
	case "nats":
		return runNATSWorker(ctx, w, log)
	default:
		return fmt.Errorf("%w: QUEUE_BACKEND=%q", bootstrap.ErrUnknownBackend, backend)
	}
}

func buildWorker(ctx context.Context, log *slog.Logger) (*worker.Worker, func(), error) {
	project, err := bootstrap.RequireEnv("GOOGLE_CLOUD_PROJECT")
	if err != nil {
		return nil, nil, err
	}
	secrets, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("secret manager client: %w", err)
	}
	closeSecrets := func() { _ = secrets.Close() }

	appKeyPEM, err := bootstrap.RequireEnv("GITHUB_APP_PRIVATE_KEY")
	if err != nil {
		closeSecrets()
		return nil, nil, err
	}
	appKey, err := githubauth.ParsePrivateKey([]byte(appKeyPEM))
	if err != nil {
		closeSecrets()
		return nil, nil, fmt.Errorf("app private key: %w", err)
	}
	// Defense in depth: the parsed key lives only in process memory from
	// here on; nothing this process spawns (git, review subprocesses)
	// should inherit the PEM through the environment.
	_ = os.Unsetenv("GITHUB_APP_PRIVATE_KEY")
	appID, err := bootstrap.RequireEnv("GITHUB_APP_ID")
	if err != nil {
		closeSecrets()
		return nil, nil, err
	}
	numericAppID, err := strconv.ParseInt(appID, 10, 64)
	if err != nil {
		closeSecrets()
		return nil, nil, fmt.Errorf("GITHUB_APP_ID must be numeric: %w", err)
	}

	// The lease must outlive the longest possible task attempt (Cloud Run
	// timeout 900s < Cloud Tasks DispatchDeadline 15m), or a retry could
	// take over the lease while the first attempt still runs.
	leaseTTL, err := bootstrap.EnvDuration("LEASE_TTL", 20*time.Minute)
	if err != nil {
		closeSecrets()
		return nil, nil, err
	}

	jobsStore, err := bootstrap.OpenStore(ctx)
	if err != nil {
		closeSecrets()
		return nil, nil, err
	}
	cleanup := func() {
		if cerr := jobsStore.Close(); cerr != nil {
			log.WarnContext(context.WithoutCancel(ctx), "closing store", bootstrap.LogKeyError, cerr)
		}
		closeSecrets()
	}
	site := os.Getenv("PR_PIPELINE_WEB_URL")
	evidence := os.Getenv("MODULEX_VERIFICATION_ORIGIN")
	if !worker.ValidOrigin(site) || !worker.ValidOrigin(evidence) {
		cleanup()
		return nil, nil, errInvalidOrigin
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	githubREST := &githubauth.RESTCommenter{BaseURL: "https://api.github.com", HTTP: httpClient, AppID: numericAppID}
	w := &worker.Worker{
		SiteOrigin: site, EvidenceOrigin: evidence,
		Jobs: jobsStore,
		Tokens: &githubauth.AppAuth{
			AppID:      appID,
			PrivateKey: appKey,
			BaseURL:    "https://api.github.com",
			HTTP:       httpClient,
		},
		Fetcher:    engine.GitFetcher{},
		Reviewer:   engine.Modulex{},
		Commentary: ai.Dispatch{},
		Comments:   githubREST,
		PRs:        githubREST,
		Ledger:     jobsStore,
		Tenants:    &tenants.SecretManager{Client: secrets, ProjectID: project},
		LeaseTTL:   leaseTTL,
		Log:        log,
	}
	if fc := flags.FromEnv(log); fc != nil {
		w.Flags = fc
	}
	return w, cleanup, nil
}

// runCloudTasksWorker serves the Cloud Tasks push endpoint: the worker
// never initiates anything, it only reacts to an authenticated HTTP POST
// per task. On shutdown, in-flight tasks get bootstrap.ShutdownTimeout to
// finish; one cut short is retried by Cloud Tasks.
func runCloudTasksWorker(ctx context.Context, w *worker.Worker, log *slog.Logger) error {
	tasks, err := cloudtasks.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("cloud tasks client: %w", err)
	}
	defer func() { _ = tasks.Close() }()
	env, err := bootstrap.RequireEnvs("TASKS_QUEUE_PATH", "INVOKER_SERVICE_ACCOUNT")
	if err != nil {
		return err
	}
	queueTemplate := queue.CloudTasks{
		Client:                tasks,
		QueuePath:             env[0],
		InvokerServiceAccount: env[1],
		// WorkerURL is set per request from the incoming task's Host: the
		// service cannot know its own Cloud Run URL at deploy time without
		// a Terraform self-reference cycle, and the URL the task actually
		// arrived on is by definition the right follow-up target.
	}

	allowedHosts, err := parseAllowedHosts(os.Getenv("ALLOWED_TASK_HOSTS"))
	if err != nil {
		return err
	}
	rel := bootstrap.ReleaseFromEnv("worker")
	mux := http.NewServeMux()
	mux.Handle("/task", taskHandler(w, queueTemplate, allowedHosts, log))
	bootstrap.AddHealth(mux, rel)

	return bootstrap.Serve(ctx, mux, rel, log, "worker listening", bootstrap.LogKeyBackend, "cloud tasks")
}

// taskHandler runs one Cloud Tasks review task per request.
func taskHandler(w *worker.Worker, queueTemplate queue.CloudTasks, allowedHosts map[string]struct{}, log *slog.Logger) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if err := handleTask(r, w, queueTemplate, allowedHosts); err != nil {
			disposition.WriteHTTPResponse(r.Context(), rw, log, err)
			return
		}
		rw.WriteHeader(http.StatusOK)
	}
}

// handleTask decodes and reviews one task. A malformed task is rejected
// (4xx), which tells Cloud Tasks not to retry it forever; a failed review
// is a 5xx, which it retries.
func handleTask(r *http.Request, w *worker.Worker, queueTemplate queue.CloudTasks, allowedHosts map[string]struct{}) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return disposition.Mark(errUnreadableTask, disposition.Reject)
	}
	var req webhook.ReviewRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return disposition.Mark(errMalformedTask, disposition.Reject)
	}
	// Per-request copies: the worker is shared across concurrent requests
	// and must not be mutated in place.
	if !validTaskHost(r.Host, allowedHosts) {
		return disposition.Mark(errInvalidHost, disposition.Reject)
	}
	followUpQueue := queueTemplate
	followUpQueue.WorkerURL = "https://" + r.Host + "/task"
	requestWorker := *w
	requestWorker.Queue = &followUpQueue
	if err := requestWorker.Handle(r.Context(), req); err != nil {
		return disposition.Mark(errors.Join(errReviewFailed, err), disposition.Retry)
	}
	return nil
}

func parseAllowedHosts(raw string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	hosts := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		if h := strings.ToLower(strings.TrimSpace(part)); h != "" {
			hosts[h] = struct{}{}
		}
	}
	if len(hosts) == 0 {
		return nil, errInvalidAllowedHosts
	}
	return hosts, nil
}

func validTaskHost(host string, allowedHosts map[string]struct{}) bool {
	if host == "" {
		return false
	}
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if allowedHosts != nil {
		_, ok := allowedHosts[strings.ToLower(host)]
		return ok
	}
	return true
}

// runNATSWorker starts `concurrency` competing durable-consumer pull loops
// against QUEUE_BACKEND=nats's JetStream subject and serves /health only;
// the review pipeline itself runs on those pull loops (see
// queue.Consume), not on an HTTP handler.
//
// When ctx is cancelled the pull loops stop and any in-flight review sees
// a cancelled context (the adapter derives message contexts from the
// subscription's). The health server then drains, the deferred bus.Close
// waits up to bootstrap.ShutdownTimeout for the handlers to return, and the
// connection is drained last. An interrupted review is nacked and
// JetStream redelivers it, so nothing is lost.
func runNATSWorker(ctx context.Context, w *worker.Worker, log *slog.Logger) (err error) {
	conn, js, err := bootstrap.ConnectJetStream()
	if err != nil {
		return err
	}
	defer func() {
		if derr := conn.Drain(); derr != nil {
			err = errors.Join(err, fmt.Errorf("nats drain: %w", derr))
		}
	}()

	// MaxDeliver 8 / AckWait 10s approximate the Cloud Tasks queue this
	// replaces (infra/prreview: max_attempts 8, min_backoff 10s); see
	// queue.Consume's doc comment for the parts of that mapping that are
	// only approximate and why that is still safe.
	bus := natsadapter.NewJetStreamEventBus(js,
		natsadapter.WithJetStreamLogger(log),
		natsadapter.WithDurableMaxDeliver(8),
		natsadapter.WithDurableAckWait(10*time.Second),
	)
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bootstrap.ShutdownTimeout)
		defer cancel()
		if cerr := bus.Close(closeCtx); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing jetstream bus: %w", cerr))
		}
	}()
	w.Queue = &queue.NATS{Bus: bus}

	consumerName := bootstrap.EnvOr("NATS_CONSUMER", "prreview-worker")
	concurrency, err := bootstrap.EnvInt("NATS_WORKER_CONCURRENCY", 5, 1)
	if err != nil {
		return err
	}
	// Each Consume call starts its own durable pull loop on the adapter's
	// own goroutine and returns once the subscription is established
	// (see queue.Consume); calling it `concurrency` times with the same
	// consumerName forms a JetStream competing-consumers group, the
	// nearest NATS equivalent to Cloud Tasks' max_concurrent_dispatches.
	for range concurrency {
		if err := queue.Consume(ctx, bus, queue.ReviewsSubject, consumerName, w.Handle); err != nil {
			return fmt.Errorf("nats consume: %w", err)
		}
	}
	log.InfoContext(ctx, "worker consuming", bootstrap.LogKeyBackend, "nats", logKeyConsumer, consumerName, logKeyConcurrency, concurrency)

	rel := bootstrap.ReleaseFromEnv("worker")
	return bootstrap.Serve(ctx, bootstrap.HealthMux(rel), rel, log, "worker listening", bootstrap.LogKeyBackend, "nats")
}
