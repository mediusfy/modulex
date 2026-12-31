// Package receiver is the Cloud Run webhook receiver (ADR-0035 "Fast ack,
// async work", Jira MOD-83): verify the delivery's HMAC, ignore what the
// service doesn't review, dedupe on the GitHub delivery ID, apply the
// per-installation quota, enqueue to the worker queue, and return well
// inside GitHub's ~10-second budget. The review itself never runs here.
package receiver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/services/prreview/internal/disposition"
	"github.com/mediusfy/modulex/services/prreview/internal/traceutil"
	"github.com/mediusfy/modulex/services/prreview/ratelimit"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

// maxBodyBytes bounds a webhook body; GitHub caps payloads at 25MB but
// pull_request payloads are far smaller, and unbounded reads are an abuse
// vector on a public endpoint.
const maxBodyBytes = 1 << 20

// Structured-log attribute keys.
const (
	logKeyDelivery     = "delivery"
	logKeyError        = "error"
	logKeyInstallation = "installation"
	logKeyPR           = "pr"
	logKeyRepo         = "repo"
	logKeySHA          = "sha"
)

// DedupStore records GitHub delivery IDs (MOD-83). It is declared here,
// where it is used, rather than in the store package. Records self-expire
// via the store's TTL mechanism; Seen returns true when the ID was already
// recorded, atomically recording it otherwise. Forget removes a record so
// a failed enqueue does not swallow the redelivery it provoked.
// store.Memory, store.Firestore and store.Postgres satisfy it.
type DedupStore interface {
	Seen(ctx context.Context, deliveryID string, ttl time.Duration) (bool, error)
	Forget(ctx context.Context, deliveryID string) error
}

// Enqueuer hands a review request to the worker tier (ADR-0035 "Fast ack,
// async work"). queue.CloudTasks and queue.NATS are the production
// implementations; queue.Memory serves tests and local development.
type Enqueuer interface {
	Enqueue(ctx context.Context, req webhook.ReviewRequest) error
}

// Handler is the webhook HTTP handler.
type Handler struct {
	Secret   []byte
	Dedup    DedupStore
	DedupTTL time.Duration
	Queue    Enqueuer
	Limiter  *ratelimit.Limiter
	Log      *slog.Logger
	Tracer   modulex.Tracer
}

// Request errors the receiver reports. They are logged; the caller sees
// only the HTTP status (see disposition.WriteHTTPResponse).
const (
	ErrMethodNotAllowed apperrors.Error = "method not allowed"
	ErrUnreadableBody   apperrors.Error = "unreadable body"
	ErrBadSignature     apperrors.Error = "bad signature"
	ErrMissingDelivery  apperrors.Error = "missing delivery id"
	ErrUnparseable      apperrors.Error = "unparseable delivery"
	ErrDedupUnavailable apperrors.Error = "dedup unavailable"
	ErrEnqueueFailed    apperrors.Error = "enqueue failed"
)

func (h *Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, deliveryID, err := h.handle(r)
	if err != nil {
		var attrs []any
		if deliveryID != "" {
			attrs = append(attrs, logKeyDelivery, deliveryID)
		}
		disposition.WriteHTTPResponse(r.Context(), w, h.log(), err, attrs...)
		return
	}
	w.WriteHeader(status)
}

// handle runs one delivery and returns the success status to answer with,
// or an error marked with its disposition. deliveryID is set once the body
// has passed the HMAC check, so nothing from an unverified request is
// logged.
func (h *Handler) handle(r *http.Request) (status int, deliveryID string, err error) {
	ctx, span := traceutil.Start(r.Context(), h.Tracer, "receiver.handle", nil)
	defer func() {
		traceutil.RecordError(span, err)
		span.End()
	}()
	if r.Method != http.MethodPost {
		return 0, "", disposition.Mark(ErrMethodNotAllowed, disposition.MethodNotAllowed)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		return 0, "", disposition.Mark(ErrUnreadableBody, disposition.Reject)
	}
	// The HMAC gate comes first: nothing from an unverified body is parsed
	// or logged.
	if err := webhook.VerifySignature(h.Secret, body, r.Header.Get("X-Hub-Signature-256")); err != nil {
		return 0, "", disposition.Mark(ErrBadSignature, disposition.Unauthenticated)
	}

	deliveryID = r.Header.Get("X-GitHub-Delivery")
	if deliveryID == "" {
		return 0, "", disposition.Mark(ErrMissingDelivery, disposition.Reject)
	}
	span.SetAttributes(map[string]any{"delivery_id": deliveryID})
	req, err := webhook.ParsePullRequestEvent(r.Header.Get("X-GitHub-Event"), deliveryID, body)
	if errors.Is(err, webhook.ErrIgnore) {
		return http.StatusOK, deliveryID, nil // acked, deliberately not reviewed
	}
	if err != nil {
		return 0, deliveryID, disposition.Mark(ErrUnparseable, disposition.Reject)
	}
	span.SetAttributes(map[string]any{
		"owner":     req.Owner,
		"repo":      req.Repo,
		"pr_number": req.PRNumber,
	})

	// GitHub redelivers on non-2xx and on its own schedule; that is made
	// idempotent below. Dedup keys on a hash of the raw, HMAC-verified
	// body rather than the X-GitHub-Delivery header: that header is NOT
	// covered by the signature, so an attacker who captures one signed
	// webhook body could otherwise replay it under a freshly chosen
	// delivery ID and bypass delivery-ID-keyed dedup entirely (the
	// signature check above only proves the body is authentic, not that
	// this particular delivery ID is). Keying on the body's own hash means
	// replaying identical signed bytes always collides, regardless of
	// which delivery ID header the replay carries. Dedup records
	// self-expire via TTL. The check runs BEFORE enqueue but the same call
	// also records the key — and that record must not outlive a failed
	// enqueue, or the 500-triggered redelivery would be swallowed as a
	// duplicate and the review dropped forever; on enqueue failure the
	// record is best-effort forgotten so the redelivery goes through.
	dedupKey := bodyDedupKey(body)
	seen, err := h.Dedup.Seen(ctx, dedupKey, h.DedupTTL)
	if err != nil {
		// Failing open would double-review; failing closed (non-2xx) makes
		// GitHub retry into the same error. 500 is honest: the retry will
		// land once the store recovers, and dedup absorbs any duplicate.
		return 0, deliveryID, disposition.Mark(errors.Join(ErrDedupUnavailable, err), disposition.Retry)
	}
	if seen {
		return http.StatusOK, deliveryID, nil
	}

	// Over-quota installations are acked and dropped: a 2xx stops GitHub
	// redelivering, and not enqueueing caps the tenant's blast radius.
	if !h.Limiter.Allow(req.InstallationID) {
		h.log().WarnContext(ctx, "installation over quota; delivery dropped",
			logKeyInstallation, req.InstallationID, logKeyDelivery, deliveryID)
		return http.StatusOK, deliveryID, nil
	}

	if err := h.Queue.Enqueue(ctx, req); err != nil {
		// Enqueue often fails because the request ctx ended (GitHub hung
		// up), so forget on a ctx that outlives it.
		forgetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgetTimeout)
		ferr := h.Dedup.Forget(forgetCtx, dedupKey)
		cancel()
		if ferr != nil {
			// Worst case the review waits out the dedup TTL; log loudly.
			h.log().ErrorContext(ctx, "dedup forget failed; redelivery will be swallowed until TTL",
				logKeyError, ferr, logKeyDelivery, deliveryID)
		}
		return 0, deliveryID, disposition.Mark(errors.Join(ErrEnqueueFailed, err), disposition.Retry)
	}
	h.log().InfoContext(ctx, "review enqueued",
		logKeyInstallation, req.InstallationID, logKeyRepo, req.Owner+"/"+req.Repo,
		logKeyPR, req.PRNumber, logKeySHA, req.HeadSHA, logKeyDelivery, deliveryID)
	return http.StatusAccepted, deliveryID, nil
}

// forgetTimeout bounds the dedup Forget that follows a failed enqueue.
const forgetTimeout = 5 * time.Second

// bodyDedupKey derives the dedup store's key from the raw webhook body —
// already verified against the HMAC signature by the time this is called —
// rather than from the unsigned X-GitHub-Delivery header, so replay
// protection cannot be bypassed simply by resending the same signed body
// under a different, attacker-chosen delivery ID.
func bodyDedupKey(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
