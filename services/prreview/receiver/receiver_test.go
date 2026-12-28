package receiver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/ratelimit"
	"github.com/mediusfy/modulex/services/prreview/store"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

var secret = []byte("hooksecret")

const prPayload = `{
  "action": "opened",
  "installation": {"id": 42},
  "repository": {"name": "modulex", "clone_url": "https://github.com/mediusfy/modulex.git", "owner": {"login": "mediusfy"}},
  "pull_request": {"number": 7, "head": {"sha": "abc123"}, "base": {"ref": "main"}}
}`

func sign(body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type request struct {
	method    string
	event     string
	delivery  string
	body      string
	signature string // "" means sign correctly
}

func do(h *Handler, r request) *httptest.ResponseRecorder {
	if r.method == "" {
		r.method = http.MethodPost
	}
	body := []byte(r.body)
	sig := r.signature
	if sig == "" {
		sig = sign(body)
	}
	req := httptest.NewRequest(r.method, "/webhook", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", sig)
	req.Header.Set("X-GitHub-Event", r.event)
	req.Header.Set("X-GitHub-Delivery", r.delivery)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func newHandler(limit int) (*Handler, *queue.Memory) {
	q := &queue.Memory{}
	return &Handler{
		Secret:   secret,
		Dedup:    store.NewMemory(),
		DedupTTL: 24 * time.Hour,
		Queue:    q,
		Limiter:  ratelimit.New(limit, time.Hour),
		Log:      slog.New(slog.DiscardHandler),
	}, q
}

func TestHandler(t *testing.T) {
	tests := []struct {
		name        string
		requests    []request
		limit       int
		wantCodes   []int
		wantQueued  int
		description string
	}{
		{
			name:       "valid delivery is enqueued and accepted",
			requests:   []request{{event: "pull_request", delivery: "d1", body: prPayload}},
			limit:      100,
			wantCodes:  []int{http.StatusAccepted},
			wantQueued: 1,
		},
		{
			name: "duplicate delivery id is acked but enqueued once",
			requests: []request{
				{event: "pull_request", delivery: "d1", body: prPayload},
				{event: "pull_request", delivery: "d1", body: prPayload},
			},
			limit:      100,
			wantCodes:  []int{http.StatusAccepted, http.StatusOK},
			wantQueued: 1,
		},
		{
			name:       "bad signature is rejected before any processing",
			requests:   []request{{event: "pull_request", delivery: "d1", body: prPayload, signature: "sha256=deadbeef"}},
			limit:      100,
			wantCodes:  []int{http.StatusUnauthorized},
			wantQueued: 0,
		},
		{
			name:       "ignored event types are acked without enqueueing",
			requests:   []request{{event: "issues", delivery: "d1", body: prPayload}},
			limit:      100,
			wantCodes:  []int{http.StatusOK},
			wantQueued: 0,
		},
		{
			name:       "ignored PR actions are acked without enqueueing",
			requests:   []request{{event: "pull_request", delivery: "d1", body: `{"action":"closed"}`}},
			limit:      100,
			wantCodes:  []int{http.StatusOK},
			wantQueued: 0,
		},
		{
			name:       "missing delivery id is a bad request",
			requests:   []request{{event: "pull_request", delivery: "", body: prPayload}},
			limit:      100,
			wantCodes:  []int{http.StatusBadRequest},
			wantQueued: 0,
		},
		{
			name:       "malformed but signed payload is a bad request",
			requests:   []request{{event: "pull_request", delivery: "d1", body: `{"action":"opened"}`}},
			limit:      100,
			wantCodes:  []int{http.StatusBadRequest},
			wantQueued: 0,
		},
		{
			name:       "GET is rejected",
			requests:   []request{{method: http.MethodGet, event: "pull_request", delivery: "d1", body: prPayload}},
			limit:      100,
			wantCodes:  []int{http.StatusMethodNotAllowed},
			wantQueued: 0,
		},
		{
			name: "over-quota installation is acked and dropped",
			requests: []request{
				{event: "pull_request", delivery: "d1", body: prPayload},
				{event: "pull_request", delivery: "d2", body: prPayload},
			},
			limit:      1,
			wantCodes:  []int{http.StatusAccepted, http.StatusOK},
			wantQueued: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, q := newHandler(tt.limit)
			for i, r := range tt.requests {
				w := do(h, r)
				if w.Code != tt.wantCodes[i] {
					t.Fatalf("request %d: code %d, want %d (body %q)", i, w.Code, tt.wantCodes[i], w.Body.String())
				}
			}
			if got := len(q.Tasks()); got != tt.wantQueued {
				t.Fatalf("queued %d tasks, want %d", got, tt.wantQueued)
			}
		})
	}
}

// TestHandlerDedupResistsDeliveryIDReplay is the L10(a) regression test:
// the X-GitHub-Delivery header is not covered by the HMAC signature, so an
// attacker who captures one valid signed webhook body must not be able to
// bypass dedup (and get it reprocessed) merely by resending the identical
// signed bytes under a different, self-chosen delivery ID.
func TestHandlerDedupResistsDeliveryIDReplay(t *testing.T) {
	tests := []struct{ name string }{{name: "replayed body under new delivery id is deduped"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, q := newHandler(100)
			w1 := do(h, request{event: "pull_request", delivery: "original-delivery", body: prPayload})
			if w1.Code != http.StatusAccepted {
				t.Fatalf("first delivery code %d, want %d", w1.Code, http.StatusAccepted)
			}
			// Same signed body, replayed under a freshly chosen delivery ID that
			// never appeared in the original signed request.
			w2 := do(h, request{event: "pull_request", delivery: "attacker-chosen-replay-id", body: prPayload})
			if w2.Code != http.StatusOK {
				t.Fatalf("replayed delivery code %d, want %d (deduped, not reprocessed)", w2.Code, http.StatusOK)
			}
			if got := len(q.Tasks()); got != 1 {
				t.Fatalf("queued %d tasks across the replay, want 1 (dedup must key on the signed body, not the delivery id)", got)
			}
		})
	}
}

func TestHandlerEnqueuesScopedIdentity(t *testing.T) {
	tests := []struct{ name string }{{name: "tenant identity round-trips"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, q := newHandler(100)
			do(h, request{event: "pull_request", delivery: "d9", body: prPayload})
			tasks := q.Tasks()
			if len(tasks) != 1 {
				t.Fatalf("queued %d, want 1", len(tasks))
			}
			got := tasks[0]
			if got.InstallationID != 42 || got.Owner != "mediusfy" || got.Repo != "modulex" ||
				got.PRNumber != 7 || got.HeadSHA != "abc123" || got.BaseRef != "main" || got.DeliveryID != "d9" {
				t.Fatalf("unexpected task %+v", got)
			}
		})
	}
}

// ctxDedup is a DedupStore whose Forget fails on an ended ctx, as a
// networked store would.
type ctxDedup struct{ *store.Memory }

func (d ctxDedup) Forget(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.Memory.Forget(ctx, key)
}

// cancelingQueue cancels the request ctx and fails the first Enqueue, as
// when GitHub hangs up mid-request, then accepts every later one.
type cancelingQueue struct {
	cancel context.CancelFunc
	calls  int
}

func (q *cancelingQueue) Enqueue(ctx context.Context, _ webhook.ReviewRequest) error {
	q.calls++
	if q.calls == 1 {
		q.cancel()
		return ctx.Err()
	}
	return nil
}

// TestHandlerForgetsDedupAfterCanceledEnqueue checks that an enqueue that
// fails because the request ctx ended still clears the dedup record, so
// GitHub's redelivery is reviewed instead of swallowed as a duplicate.
func TestHandlerForgetsDedupAfterCanceledEnqueue(t *testing.T) {
	h, _ := newHandler(100)
	h.Dedup = ctxDedup{store.NewMemory()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := &cancelingQueue{cancel: cancel}
	h.Queue = q

	body := []byte(prPayload)
	send := func(ctx context.Context) int {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/webhook", bytes.NewReader(body))
		req.Header.Set("X-Hub-Signature-256", sign(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", "d1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	if code := send(ctx); code != http.StatusInternalServerError {
		t.Fatalf("first delivery: code = %d, want %d", code, http.StatusInternalServerError)
	}
	if code := send(context.Background()); code != http.StatusAccepted {
		t.Fatalf("redelivery: code = %d, want %d (dedup record should have been forgotten)", code, http.StatusAccepted)
	}
}

type recordedSpan struct {
	name  string
	attrs map[string]any
	errs  []error
	ended bool
}

func (s *recordedSpan) End() { s.ended = true }
func (s *recordedSpan) RecordError(err error) {
	if err != nil {
		s.errs = append(s.errs, err)
	}
}
func (s *recordedSpan) SetAttributes(attrs map[string]any) {
	for k, v := range attrs {
		s.attrs[k] = v
	}
}

type recordedTracer struct {
	spans []*recordedSpan
}

func (t *recordedTracer) Start(ctx context.Context, name string, attrs map[string]any) (context.Context, modulex.Span) {
	cp := make(map[string]any, len(attrs))
	for k, v := range attrs {
		cp[k] = v
	}
	s := &recordedSpan{name: name, attrs: cp}
	t.spans = append(t.spans, s)
	return ctx, s
}

func (t *recordedTracer) SpanContextFromContext(context.Context) modulex.SpanContext { return nil }
func (t *recordedTracer) ContextWithSpanContext(ctx context.Context, _ modulex.SpanContext) context.Context {
	return ctx
}

func TestHandlerTracing(t *testing.T) {
	t.Run("records span and safe attributes on accepted delivery", func(t *testing.T) {
		tracer := &recordedTracer{}
		h, _ := newHandler(100)
		h.Tracer = tracer

		w := do(h, request{event: "pull_request", delivery: "d-trace", body: prPayload})
		if w.Code != http.StatusAccepted {
			t.Fatalf("code = %d, want %d", w.Code, http.StatusAccepted)
		}
		if len(tracer.spans) != 1 {
			t.Fatalf("got %d spans, want 1", len(tracer.spans))
		}
		sp := tracer.spans[0]
		if sp.name != "receiver.handle" {
			t.Fatalf("span name = %q, want receiver.handle", sp.name)
		}
		if !sp.ended {
			t.Fatal("expected span to be ended")
		}
		if len(sp.errs) != 0 {
			t.Fatalf("unexpected span errors: %v", sp.errs)
		}
		if sp.attrs["delivery_id"] != "d-trace" || sp.attrs["owner"] != "mediusfy" ||
			sp.attrs["repo"] != "modulex" || sp.attrs["pr_number"] != 7 {
			t.Fatalf("unexpected span attrs: %+v", sp.attrs)
		}
	})

	t.Run("records error and ends span on failure", func(t *testing.T) {
		tracer := &recordedTracer{}
		h, _ := newHandler(100)
		h.Tracer = tracer

		w := do(h, request{event: "pull_request", delivery: "d-bad", body: prPayload, signature: "sha256=deadbeef"})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("code = %d, want %d", w.Code, http.StatusUnauthorized)
		}
		if len(tracer.spans) != 1 {
			t.Fatalf("got %d spans, want 1", len(tracer.spans))
		}
		sp := tracer.spans[0]
		if !sp.ended {
			t.Fatal("expected span to be ended")
		}
		if len(sp.errs) != 1 {
			t.Fatalf("got %d span errors, want 1", len(sp.errs))
		}
	})
}
