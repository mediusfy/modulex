# prreview — the hosted PR-review GitHub App (GCP)

The optional hosted delivery of the modulex PR-review engine (ADR-0035
plan step 6; Jira MOD-83 … MOD-88): zero setup for adopters, zero idle
cost for the operator. A third thin adapter over the same engine as CI and
the editor plugins — it adds delivery and tenancy, never new check logic.

```
GitHub webhook ──> receiver (Cloud Run, min-instances 0)
                     HMAC verify → dedup (Firestore TTL) → quota → enqueue → 2xx
                          │
                     Cloud Tasks (durable retries, OIDC-authenticated)
                          ▼
                   worker (Cloud Run, min-instances 0)
                     Firestore lease → installation token → shallow fetch
                     → engine review → caller-keyed AI commentary
                     → create/update the single PR comment → ledger
                     → follow-up task if the target SHA moved
```

## Invariants

- **Scale to zero (MOD-88):** no PR activity means no running instance and
  no compute cost. Firestore only — no always-on datastore.
- **Fast ack (MOD-83):** the receiver acks well inside GitHub's ~10s
  budget; reviews never run in the webhook request.
- **Idempotent (MOD-83):** deliveries dedupe on the GitHub delivery ID;
  dedup docs carry a native Firestore TTL and self-expire.
- **Serialized per PR (MOD-85):** a Firestore lease
  (status/target_sha/lease expiry) collapses rapid pushes to one final
  review, never posts a superseded SHA, updates one comment in place, and
  lets a crashed worker's PR retry via lease expiry. The state machine is
  pure (`store.AcquireDecision`/`store.CompleteDecision`) and
  concurrency-tested.
- **Tenant isolation (MOD-86):** a short-lived installation-scoped token
  per job; Firestore partitioned by installation ID; AI keys in Secret
  Manager under `prreview-ai-<installation>`; per-installation
  rate limits cap one tenant's blast radius.
- **Caller-keyed AI (decision 4):** commentary runs on the installation's
  own Anthropic key and model choice — the operator holds no model key and
  pays no model cost. AI failure (including a policy refusal) degrades to
  an engine-only review, never a dropped one.
- **Metered (MOD-87):** the Firestore job record and per-installation
  ledger count reviews and reported token usage; the operator's GCP spend
  is bounded by a billing budget with alerts (infra/prreview).

## Layout

Every external dependency sits behind a small interface with an in-memory
implementation, so the full pipeline is table-tested without GCP:

| Package | Role | Production impl |
|---|---|---|
| `webhook` | HMAC verify + event parsing | pure |
| `receiver` | webhook HTTP handler | pure over interfaces |
| `store` | lease state machine, dedup, ledger | Firestore or Postgres |
| `queue` | task hand-off | Cloud Tasks or NATS JetStream |
| `worker` | job orchestration | pure over interfaces |
| `engine` | review engine + checkout | modulex packages + git |
| `ai` | caller-keyed commentary | Anthropic Go SDK |
| `githubauth` | App JWT → installation token; PR comments | GitHub REST |
| `tenants` | per-installation AI config | Secret Manager |
| `ratelimit` | per-installation quota | in-process |

## Per-installation AI keys

Enable AI commentary for an installation by creating its secret
(`infra/prreview` grants the worker a prefix-conditioned accessor on every
`prreview-ai-*` secret, so no per-secret IAM step is needed — creating the
secret is enough):

```sh
printf '%s' '{"provider": "anthropic", "api_key": "sk-ant-api03-...", "model": "claude-opus-5"}' | \
  gcloud secrets create prreview-ai-<installation-id> --data-file=-
```

`provider` selects the backend (`ai.Dispatch` in `services/prreview/ai`):

| Provider | Required fields | Notes |
|---|---|---|
| `anthropic` (default) | `api_key` | `model` optional, defaults to `claude-opus-5`. Must be a Console API key (`sk-ant-api03-...`), **not** a `claude auth login` OAuth session token (`sk-ant-oat01-...`) — those are short-lived and meant for personal interactive use, not a caller-keyed automated backend. |
| `openai` | `api_key`, `model` | Calls `<base_url or api.openai.com/v1>/chat/completions`. |
| `deepseek` | `api_key`, `model` | Calls `<base_url or api.deepseek.com>/chat/completions`. |
| `ollama` | `base_url`, `model` | Calls `<base_url>/v1/chat/completions`. `api_key` is optional (only needed if the installation's Ollama server sits behind an authenticating proxy). **The installation supplies and owns this server** — modulex never runs or pays for it, and the server must be reachable over HTTP(S) from Cloud Run, not just from the installation's own network. |

Omitting `provider` (or using a bare, unquoted key with no JSON wrapper —
the format from before multi-provider support) defaults to `anthropic`.

Without an enabled config, the installation's reviews post engine-only —
never an error, and never a dropped review.

## Deploy

Infrastructure lives in `infra/prreview` (Terraform). Applying it is an
infrastructure change requiring explicit human approval
(docs/planning/agent-safety-policy.md); `terraform plan` is safe. Secret
*values* (webhook secret, App private key, per-installation AI keys) are
added by a human with `gcloud secrets versions add`, never via Terraform.

For the App private key, supply a PEM-encoded RSA key in PKCS#1 or PKCS#8
format. The worker rejects keys smaller than 2048 bits at startup, as
required for [RS256](https://www.rfc-editor.org/rfc/rfc7518.html#section-3.3).

Build images from the repository root:

```sh
docker build -f services/prreview/Dockerfile --target receiver -t <registry>/prreview-receiver .
docker build -f services/prreview/Dockerfile --target worker   -t <registry>/prreview-worker .
```

Pass `--build-arg RELEASE_SHA=<full sha> --build-arg RELEASE_VERSION=<YYYY.MM.DD-shortsha>` to
stamp the build: both binaries then answer `GET /version` with
`{"service","version","sha","variant"}` and send `X-Release` on every response (the mediusfy
deploy-versioning convention; `RELEASE_VARIANT` names a variant deployment).

A/B variants come from flagd over OFREP. Set `FLAGD_OFREP_URL` (for example the flagd tailnet
proxy, `http://<ip>:8016`) on the worker and, optionally, `EXPERIMENT_FLAGS` to the keys to
evaluate. Each job evaluates the flags whose `metadata.product` is `modulex` with the repository
(`owner/repo`) as targeting key, so a repository stays in one variant, and puts every served
variant in one `experiment variants` log line and, when a tracer is configured, on the
`worker.reviewOnce` span as `flag.<key>`. Only a review that runs evaluates flags. Unset, or flagd down, means no variants.

## Self-hosted backends (Postgres + NATS)

The default deployment is the GCP one above. For a self-hosted cluster
(for example k3s) the job store and task queue can be swapped independently
of each other; both binaries select them from the environment:

| Variable | Applies to | Meaning |
|---|---|---|
| `STORE_BACKEND` | receiver, worker | `firestore` (default) or `postgres` |
| `POSTGRES_DSN` | receiver, worker | Postgres connection string; required when `STORE_BACKEND=postgres` |
| `QUEUE_BACKEND` | receiver, worker | `cloudtasks` (default) or `nats` |
| `NATS_URL` | receiver, worker | NATS server URL (default `nats://127.0.0.1:4222`) |
| `NATS_STREAM` | receiver, worker | JetStream stream name (default `PRREVIEW_REVIEWS`); created if absent |
| `NATS_CONSUMER` | worker | durable consumer name (default `prreview-worker`) |
| `NATS_WORKER_CONCURRENCY` | worker | competing pull loops (default `5`) |

Notes:

- Apply `store/migrations/001_init_schema.sql` to the Postgres database
  before the first start. Dedup rows are never pruned automatically (expired
  rows are ignored by `Seen`); vacuum `prreview_dedup` on whatever schedule
  suits you.
- With `QUEUE_BACKEND=nats` the worker pulls tasks from JetStream instead of
  receiving Cloud Tasks pushes; it still serves `/health` on `PORT`. Delivery
  is retried up to 8 times with backoff; a malformed task is dropped, not
  retried. Per-PR serialization still comes from the store lease.
- `GOOGLE_CLOUD_PROJECT` is still required by the worker for per-installation
  AI config in Secret Manager, whichever backends are selected.

## Live review comment

The worker creates a queued note and edits the same comment for scanning, engine results and completion. GitHub supplies the App identity and timestamp. Explain Change opens the PR diff. Review Evidence opens GitHub checks unless a verification report is available. The risk label covers only the two hosted checks. A secret finding is high, a protected path failure is medium, both passing is low, and missing results are unknown. Coverage remains partial. The latest commit type comes from its conventional commit prefix.

Set `PR_PIPELINE_WEB_URL` to the public HTTPS origin of pipeline-web after deploying its `/waiting.svg`, `/reviewing.svg`, `/checking.svg` and `/blocked.svg` assets. Without it, progress is text only. Assets contain representative labels and receive no PR data.

### Optional scenario evidence

Set `MODULEX_VERIFICATION_ORIGIN` only for a trusted HTTPS service authorized to receive repository identifiers for every installation on this worker. The worker sends a GET to `/v1/verification` with `owner`, `repo`, `pr` and `sha` query parameters. It sends no App credentials and follows no redirects. The service must protect private data, for example via network-level access controls, and return a snapshot for exactly that head. Only publish observations safe for the PR audience.

```json
{"sha":"<full commit SHA>","report":"/reports/42","revise":"/scenarios/edit","settings":"/settings","scenarios":[{"name":"Private export","definition":"/scenarios/1","status":"pass","observed":"Private pages excluded","recording":"/recordings/1"}]}
```

Links are optional same-origin absolute paths without queries or fragments. Limits are 32 KiB and 20 scenarios. Status values are `pass`, `blocked` and `running`. The worker refreshes running scenarios up to three times, three seconds apart, before directing readers to the live report. Missing or stale evidence from a configured service blocks verification. Without an origin the section is omitted. The worker never runs tenant verification commands.

A superseded run replaces the active progress note with the old and new SHAs. It withholds obsolete results so they cannot be mistaken for approval of the new head. The follow-up owns the next result. While the worker holds its lease (20 minutes by default), follow-up evidence reads have a shared 15-second deadline. A failed edit retries the same body once after rechecking ownership. If delivery still fails, the task queue retries the job.

A repeat review of an already reviewed SHA keeps the last result visible until a replacement is ready. Skipped terminal edits never advance the ledger, even if the target returns to the original SHA. Mixed blocked and running scenarios continue to refresh. Without an explicit live report link the evidence action opens GitHub checks only.
