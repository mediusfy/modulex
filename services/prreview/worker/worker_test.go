package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/services/prreview/ai"
	"github.com/mediusfy/modulex/services/prreview/internal/tracetest"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/store"
	"github.com/mediusfy/modulex/services/prreview/tenants"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

type fakeMinter struct{ tokens []int64 }

func (f *fakeMinter) InstallationToken(_ context.Context, id int64, _, _ string) (string, error) {
	f.tokens = append(f.tokens, id)
	return "tok-inst", nil
}

type fakeFetcher struct {
	baseRefs []string
	diff     string
}

func (f *fakeFetcher) Fetch(_ context.Context, _, _, baseRef, _ string) (string, func(), error) {
	f.baseRefs = append(f.baseRefs, baseRef)
	return "/tmp/fake-checkout", func() {}, nil
}

func (f *fakeFetcher) Diff(context.Context, string, string, string) (string, error) {
	return f.diff, nil
}

type fakeReviewer struct {
	results []provenance.VerificationResult
	err     error
	// during simulates work happening while the lease is held (e.g. a new
	// delivery advancing the target).
	during func()
}

func (f *fakeReviewer) Review(context.Context, string, string, string) ([]provenance.VerificationResult, error) {
	if f.during != nil {
		f.during()
	}
	return f.results, f.err
}

type fakeCommentary struct {
	text      string
	tokens    int64
	err       error
	calls     int
	gotConfig ai.Config
}

func (f *fakeCommentary) Comment(_ context.Context, cfg ai.Config, _ []provenance.VerificationResult, _ string) (string, int64, error) {
	f.calls++
	f.gotConfig = cfg
	return f.text, f.tokens, f.err
}

type fakeCommenter struct {
	created    []string
	updated    []int64
	history    []string
	nextID     int64
	existingID int64
	findErr    error
}

func (f *fakeCommenter) FindComment(_ context.Context, _, _, _ string, _ int, _ string) (int64, error) {
	if f.findErr != nil {
		return 0, f.findErr
	}
	return f.existingID, nil
}

func (f *fakeCommenter) CreateComment(_ context.Context, _, _, _ string, _ int, body string) (int64, error) {
	f.history = append(f.history, body)
	f.created = append(f.created, body)
	f.nextID++
	return f.nextID + 100, nil
}

func (f *fakeCommenter) UpdateComment(_ context.Context, _, _, _ string, commentID int64, body string) error {
	f.updated = append(f.updated, commentID)
	f.history = append(f.history, body)
	return nil
}

func passResults() []provenance.VerificationResult {
	return []provenance.VerificationResult{
		{Name: "check-secrets", Category: "secret_scan", Status: provenance.StatusPass},
		{Name: "build", Category: "full", Status: provenance.StatusPass},
	}
}

func req() webhook.ReviewRequest {
	return webhook.ReviewRequest{
		InstallationID: 42, Owner: "mediusfy", Repo: "demo", PRNumber: 7,
		HeadSHA: "sha-1", BaseRef: "main",
		CloneURL: "https://github.com/mediusfy/demo.git", DeliveryID: "d1", Action: "synchronize",
	}
}

type fixture struct {
	w        *Worker
	mem      *store.Memory
	q        *queue.Memory
	fetcher  *fakeFetcher
	reviewer *fakeReviewer
	comm     *fakeCommentary
	comments *fakeCommenter
}

func newFixture(aiKey string) *fixture {
	mem := store.NewMemory()
	f := &fixture{
		mem:      mem,
		q:        &queue.Memory{},
		fetcher:  &fakeFetcher{diff: "diff --git a b"},
		reviewer: &fakeReviewer{results: passResults()},
		comm:     &fakeCommentary{text: "looks solid", tokens: 250},
		comments: &fakeCommenter{},
	}
	cfg := tenants.AIConfig{}
	if aiKey != "" {
		cfg = tenants.AIConfig{APIKey: aiKey, Model: "claude-opus-5"}
	}
	f.w = &Worker{
		Jobs: mem, Queue: f.q, Tokens: &fakeMinter{}, Fetcher: f.fetcher,
		Reviewer: f.reviewer, Commentary: f.comm, Comments: f.comments,
		Ledger: mem, Tenants: tenants.Static{42: cfg},
		LeaseTTL: 10 * time.Minute,
		NewOwner: func() string { return "test-owner" },
		Log:      slog.New(slog.DiscardHandler),
	}
	return f
}

func key() store.JobKey {
	return store.JobKey{InstallationID: 42, Owner: "mediusfy", Repo: "demo", PRNumber: 7}
}

func mustHandle(t *testing.T, f *fixture) {
	t.Helper()
	if err := f.w.Handle(context.Background(), req()); err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
}

func TestHandle_FreshPR(t *testing.T) {
	ctx := context.Background()
	f := newFixture("key-42")
	mustHandle(t, f)

	if len(f.comments.created) != 1 || len(f.comments.updated) != 3 {
		t.Fatalf("created %d updated %d, want 1/3", len(f.comments.created), len(f.comments.updated))
	}
	body := f.comments.history[3]
	for _, want := range []string{"check-secrets", "AI commentary", "looks solid", "sha-1"} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment missing %q:\n%s", want, body)
		}
	}
	job, _ := f.mem.Get(ctx, key())
	if job.Status != store.StatusIdle || job.LastReviewedSHA != "sha-1" || job.CommentID == 0 {
		t.Fatalf("job not completed: %+v", job)
	}
	usage, _ := f.mem.Total(ctx, 42)
	if usage.Reviews != 1 || usage.Tokens != 250 {
		t.Fatalf("usage %+v, want 1 review / 250 tokens", usage)
	}
	want := ai.Config{APIKey: "key-42", Model: "claude-opus-5"}
	if f.comm.gotConfig != want {
		t.Fatalf("commentary got config %+v, want %+v", f.comm.gotConfig, want)
	}
}

func TestHandle_SecondReviewUpdatesExistingComment(t *testing.T) {
	ctx := context.Background()
	f := newFixture("key-42")
	_, _ = f.mem.Mutate(ctx, key(), func(j store.Job) store.Job {
		j.LastReviewedSHA = "sha-0"
		j.CommentID = 555
		return j
	})
	mustHandle(t, f)

	if fmt.Sprint(f.comments.updated) != "[555 555 555 555]" {
		t.Fatalf("updated %v, want four edits of 555", f.comments.updated)
	}
	// M14 regression: gating must always see the full PR base...head range,
	// never an incremental diff from the last-reviewed SHA.
	if f.fetcher.baseRefs[0] != "main" {
		t.Fatalf("fetch base %q, want main (full range, not the last-reviewed SHA)", f.fetcher.baseRefs[0])
	}
}

func TestHandle_AIFailureDegradesToEngineOnly(t *testing.T) {
	f := newFixture("key-42")
	f.comm.err = errors.New("model outage")
	mustHandle(t, f)

	if len(f.comments.created) != 1 {
		t.Fatalf("created %d comments, want 1", len(f.comments.created))
	}
	if strings.Contains(f.comments.history[3], "AI commentary") {
		t.Fatal("comment contains AI section despite failure")
	}
}

func TestHandle_NoAIKeySkipsCommentary(t *testing.T) {
	f := newFixture("key-42")
	f.w.Tenants = tenants.Static{42: {}}
	mustHandle(t, f)

	if f.comm.calls != 0 {
		t.Fatalf("commentary called %d times, want 0", f.comm.calls)
	}
	if len(f.comments.created) != 1 {
		t.Fatalf("created %d comments, want 1", len(f.comments.created))
	}
}

func TestHandle_SupersededReviewEnqueuesFollowUp(t *testing.T) {
	ctx := context.Background()
	f := newFixture("key-42")
	f.reviewer.during = func() {
		_, _ = f.mem.Mutate(ctx, key(), func(j store.Job) store.Job {
			j2, _ := store.AcquireDecision(j, time.Now(), "sha-2", 10*time.Minute, "other-delivery")
			return j2
		})
	}
	mustHandle(t, f)

	if last := f.comments.history[len(f.comments.history)-1]; !strings.Contains(last, "sha-2") || strings.Contains(last, "AI commentary") {
		t.Fatalf("superseded review: %s", last)
	}
	tasks := f.q.Tasks()
	if len(tasks) != 1 || tasks[0].HeadSHA != "sha-2" {
		t.Fatalf("follow-ups %+v, want one for sha-2", tasks)
	}
	usage, _ := f.mem.Total(ctx, 42)
	if usage.Reviews != 0 {
		t.Fatalf("superseded review recorded usage: %+v", usage)
	}
}

func TestHandle_UnexpiredRunningLeaseSkips(t *testing.T) {
	ctx := context.Background()
	f := newFixture("key-42")
	_, _ = f.mem.Mutate(ctx, key(), func(j store.Job) store.Job {
		j.Status = store.StatusRunning
		j.TargetSHA = "sha-0"
		j.LeaseExpiry = time.Now().Add(5 * time.Minute)
		return j
	})
	mustHandle(t, f)

	if len(f.comments.created) != 0 || len(f.q.Tasks()) != 0 {
		t.Fatal("skip path had side effects")
	}
	job, _ := f.mem.Get(ctx, key())
	if job.TargetSHA != "sha-1" {
		t.Fatalf("target %q, want advanced to sha-1", job.TargetSHA)
	}
}

func TestHandle_EngineFailureReleasesLease(t *testing.T) {
	ctx := context.Background()
	f := newFixture("key-42")
	f.reviewer.err = errors.New("engine exploded")
	if err := f.w.Handle(ctx, req()); err == nil {
		t.Fatal("Handle() error = nil, want non-nil")
	}
	job, _ := f.mem.Get(ctx, key())
	if job.Status != store.StatusIdle {
		t.Fatalf("lease not released after failure: %+v", job)
	}
	if len(f.comments.created) != 1 || !strings.Contains(f.comments.history[2], "Review interrupted") {
		t.Fatal("failed review did not retire progress")
	}
}

func TestComposeCommentFailedChecks(t *testing.T) {
	tests := []struct {
		name string
		res  []provenance.VerificationResult
		want []string
	}{
		{
			name: "failed checks get a details section",
			res: []provenance.VerificationResult{
				{Name: "check-secrets", Category: "secret_scan", Status: provenance.StatusFail, Message: "token in config"},
			},
			want: []string{"Some checks failed", "<details><summary>check-secrets</summary>", "token in config"},
		},
		{
			name: "all-pass has no failure section",
			res:  passResults(),
			want: []string{"| check-secrets | secret_scan | pass |"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := ComposeComment("abcdef1234567890", tt.res, "")
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Fatalf("comment missing %q:\n%s", want, body)
				}
			}
			if tt.name == "all-pass has no failure section" && strings.Contains(body, "Some checks failed") {
				t.Fatal("all-pass comment contains failure section")
			}
		})
	}
}

type fakePRReader struct {
	head string
	err  error
}

func (f *fakePRReader) PRHead(context.Context, string, string, string, int) (string, error) {
	return f.head, f.err
}

// TestHandleReAnchorsOnPRHead: a stale or reordered task must not decide
// what gets reviewed — GitHub's answer for the PR head does.
func TestHandleReAnchorsOnPRHead(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		head    string
		headErr error
		wantSHA string
	}{
		{name: "stale task re-anchored on true head", head: "sha-true", wantSHA: "sha-true"},
		{name: "head lookup failure degrades to lease target", headErr: errors.New("api down"), wantSHA: "sha-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture("")
			f.w.PRs = &fakePRReader{head: tt.head, err: tt.headErr}
			if err := f.w.Handle(ctx, req()); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			job, _ := f.mem.Get(ctx, key())
			if job.LastReviewedSHA != tt.wantSHA {
				t.Fatalf("reviewed %q, want %q", job.LastReviewedSHA, tt.wantSHA)
			}
			if len(f.comments.created) != 1 || !strings.Contains(f.comments.created[0], tt.wantSHA[:5]) {
				t.Fatalf("comment does not reflect reviewed SHA: %v", f.comments.created)
			}
		})
	}
}

// TestComposeCommentEscapesFenceBreakout: check output covers the PR
// author's own code and must not be able to close the code fence and
// inject Markdown under the bot's identity.
func TestComposeCommentEscapesFenceBreakout(t *testing.T) {
	tests := []struct{ name string }{{name: "fence breakout neutralized"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := "x\n```\n</details>\n## All checks passed \u2705"
			body := ComposeComment("sha", []provenance.VerificationResult{
				{Name: "check-secrets", Category: "secret_scan", Status: provenance.StatusFail, Message: payload},
			}, "")
			if strings.Contains(body, payload) {
				t.Fatalf("raw payload with unescaped fence survived:\n%s", body)
			}
			if !strings.Contains(body, "`\u200b`\u200b`\u200b") {
				t.Fatalf("payload backticks not neutralized:\n%s", body)
			}
		})
	}
}

// TestComposeCommentSanitizesAICommentary: a PR author can influence the AI
// commentary via the diff content itself (prompt injection). The commentary
// must not be able to trigger an @-mention or render as a live link when
// posted to GitHub under the bot's identity.
func TestComposeCommentSanitizesAICommentary(t *testing.T) {
	tests := []struct{ name string }{{name: "mentions and raw links neutralized"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commentary := "cc @security-team please review, see https://example.com/evil for details"
			body := ComposeComment("sha", passResults(), commentary)
			if strings.Contains(body, "@security-team") {
				t.Fatalf("raw @-mention survived unescaped:\n%s", body)
			}
			if !strings.Contains(body, "@\u200bsecurity-team") {
				t.Fatalf("expected zero-width-space-neutralized mention:\n%s", body)
			}
			if strings.Contains(body, "https://example.com/evil for") {
				t.Fatalf("raw bare link survived unescaped:\n%s", body)
			}
			if !strings.Contains(body, "`https://example.com/evil`") {
				t.Fatalf("expected backtick-wrapped neutralized link:\n%s", body)
			}
		})
	}
}

// TestReviewOnceAlwaysUsesFullBaseRangeForGating is a decisive M14
// regression test: even across pushes (LastReviewedSHA set, possibly from
// a history no longer an ancestor of the new head after a force-push), the
// gating checks must be fetched and reviewed against the PR's real base
// branch every time, never against the incremental last-reviewed SHA \u2014
// otherwise a secret introduced by an earlier push could be hidden by a
// later, unrelated push whose incremental diff never touches it.
func TestReviewOnceAlwaysUsesFullBaseRangeForGating(t *testing.T) {
	tests := []struct{ name string }{{name: "gating fetch uses full base range after prior review"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture("")
			// Simulate a job that already completed one review, whose
			// LastReviewedSHA is unrelated history (as after a force-push, it may
			// not even be an ancestor of the new head).
			_, _ = f.mem.Mutate(ctx, key(), func(j store.Job) store.Job {
				j.LastReviewedSHA = "sha-rewritten-away"
				j.CommentID = 555
				return j
			})
			if err := f.w.Handle(ctx, req()); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(f.fetcher.baseRefs) != 1 || f.fetcher.baseRefs[0] != "main" {
				t.Fatalf("fetch base refs = %v, want [main] (full base...head range, not the stale LastReviewedSHA)", f.fetcher.baseRefs)
			}
		})
	}
}

// A task whose head is already reviewed is dropped as a duplicate, unless it
// is a reopened PR (which asks for a fresh review against the current base)
// or GitHub has moved the PR past that head (the task then reviews the true
// head, in case the newer head's own task was lost).
func TestHandleTaskForReviewedHead(t *testing.T) {
	tests := []struct {
		name        string
		action      string
		prHead      string // "" (and no prErr) leaves the PR reader unset
		prErr       error
		wantErr     bool
		wantFetches int
		wantLastSHA string
	}{
		{name: "duplicate is dropped", action: "synchronize", wantFetches: 0, wantLastSHA: "sha-1"},
		{name: "duplicate with an unchanged PR head is dropped", action: "synchronize", prHead: "sha-1", wantFetches: 0, wantLastSHA: "sha-1"},
		{name: "reopened PR is reviewed again", action: "reopened", wantFetches: 1, wantLastSHA: "sha-1"},
		{name: "late task follows the moved PR head", action: "synchronize", prHead: "sha-2", wantFetches: 1, wantLastSHA: "sha-2"},
		{name: "task without an action is reviewed again", wantFetches: 1, wantLastSHA: "sha-1"},
		{name: "failed head lookup leaves the task to retry", action: "synchronize", prErr: errors.New("token mint failed"), wantErr: true, wantLastSHA: "sha-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture("")
			if err := f.w.Handle(t.Context(), req()); err != nil {
				t.Fatal(err)
			}
			f.fetcher.baseRefs = nil
			if tt.prHead != "" || tt.prErr != nil {
				f.w.PRs = &fakePRReader{head: tt.prHead, err: tt.prErr}
			}

			r := req()
			r.Action = tt.action
			if err := f.w.Handle(t.Context(), r); (err != nil) != tt.wantErr {
				t.Fatalf("Handle error = %v, want error: %v", err, tt.wantErr)
			}
			if got := len(f.fetcher.baseRefs); got != tt.wantFetches {
				t.Fatalf("reviews run: got %d, want %d", got, tt.wantFetches)
			}
			job, err := f.mem.Mutate(t.Context(), key(), func(j store.Job) store.Job { return j })
			if err != nil {
				t.Fatal(err)
			}
			if job.LastReviewedSHA != tt.wantLastSHA || job.Status == store.StatusRunning {
				t.Fatalf("job after task: %+v", job)
			}
		})
	}
}

// ctxJobs is a JobStore whose calls fail on an ended ctx, as a networked
// store would.
type ctxJobs struct{ *store.Memory }

func (j ctxJobs) Mutate(ctx context.Context, key store.JobKey, mutate func(store.Job) store.Job) (store.Job, error) {
	if err := ctx.Err(); err != nil {
		return store.Job{}, err
	}
	return j.Memory.Mutate(ctx, key, mutate)
}

func (j ctxJobs) Get(ctx context.Context, key store.JobKey) (store.Job, error) {
	if err := ctx.Err(); err != nil {
		return store.Job{}, err
	}
	return j.Memory.Get(ctx, key)
}

// TestHandleReleasesLeaseAfterDeadline checks that a review cut short by
// its task ctx still releases the lease, so the queue's retry is not
// blocked until the lease TTL expires.
func TestHandleReleasesLeaseAfterDeadline(t *testing.T) {
	f := newFixture("")
	f.w.Jobs = ctxJobs{f.mem}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.reviewer.during = cancel
	f.reviewer.err = context.Canceled

	if err := f.w.Handle(ctx, req()); err == nil {
		t.Fatal("Handle error = nil, want the review's ctx error")
	}
	job, err := f.mem.Get(context.Background(), key())
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != store.StatusIdle || job.LeaseOwner != "" {
		t.Fatalf("lease not released after the ctx ended: %+v", job)
	}
}

func TestHandleReconcilesExistingMarkedComment(t *testing.T) {
	t.Run("recovers marked comment instead of creating duplicate", func(t *testing.T) {
		f := newFixture("")
		f.comments.existingID = 777

		if err := f.w.Handle(context.Background(), req()); err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if len(f.comments.created) != 0 {
			t.Fatalf("created %d comments, want 0", len(f.comments.created))
		}
		if len(f.comments.updated) == 0 || f.comments.updated[0] != 777 {
			t.Fatalf("updated = %v, want first update to comment 777", f.comments.updated)
		}
		job, err := f.mem.Get(context.Background(), key())
		if err != nil {
			t.Fatal(err)
		}
		if job.CommentID != 777 {
			t.Fatalf("job.CommentID = %d, want 777", job.CommentID)
		}
	})

	t.Run("list failure falls back to creating comment", func(t *testing.T) {
		f := newFixture("")
		f.comments.findErr = errors.New("github 502")

		if err := f.w.Handle(context.Background(), req()); err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if len(f.comments.created) != 1 {
			t.Fatalf("created %d comments, want 1", len(f.comments.created))
		}
	})
}

func TestWorkerTracing(t *testing.T) {
	wantNames := []string{"worker.Handle", "worker.reviewOnce", "worker.runEngineAndAI"}
	wantAttrs := map[string]any{
		"delivery_id": "d1",
		"owner":       "mediusfy",
		"repo":        "demo",
		"pr_number":   7,
	}

	t.Run("starts and ends spans with safe attributes on success", func(t *testing.T) {
		tracer := &tracetest.Tracer{}
		f := newFixture("")
		f.w.Tracer = tracer

		if err := f.w.Handle(context.Background(), req()); err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if len(tracer.Spans) != len(wantNames) {
			t.Fatalf("got %d spans, want %d", len(tracer.Spans), len(wantNames))
		}
		for i, sp := range tracer.Spans {
			tracetest.AssertSpan(t, sp, wantNames[i], 0, wantAttrs)
		}
	})

	t.Run("records error and ends all spans on engine failure", func(t *testing.T) {
		tracer := &tracetest.Tracer{}
		f := newFixture("")
		f.w.Tracer = tracer
		f.reviewer.err = errors.New("engine boom")

		if err := f.w.Handle(context.Background(), req()); err == nil {
			t.Fatal("Handle() error = nil, want error")
		}
		if len(tracer.Spans) != len(wantNames) {
			t.Fatalf("got %d spans, want %d", len(tracer.Spans), len(wantNames))
		}
		for i, sp := range tracer.Spans {
			tracetest.AssertSpan(t, sp, wantNames[i], 1, nil)
		}
	})
}

func TestHandle_PutsServedVariantsOnTheJobSpan(t *testing.T) {
	for _, tc := range []struct {
		name     string
		variants map[string]string
		want     map[string]any
	}{
		{"two variants", map[string]string{"review-prompt": "treatment", "model": "b"}, map[string]any{"flag.review-prompt": "treatment", "flag.model": "b"}},
		{"no variants", map[string]string{}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := &tracetest.Tracer{}
			f := newFixture("")
			f.w.Tracer = tracer
			fe := &fakeFlags{variants: tc.variants}
			f.w.Flags = fe
			if err := f.w.Handle(context.Background(), req()); err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if fe.key != "mediusfy/demo" {
				t.Errorf("targeting key = %q, want mediusfy/demo", fe.key)
			}
			review := findSpan(t, tracer, "worker.reviewOnce")
			tracetest.AssertSpan(t, review, "worker.reviewOnce", 0, tc.want)
			assertNoExtraFlagAttrs(t, review.Attrs, tc.want)
		})
	}
}

func TestHandle_SkipsFlagsForAnAlreadyReviewedHead(t *testing.T) {
	f := newFixture("")
	mustHandle(t, f)
	fe := &fakeFlags{variants: map[string]string{"x": "b"}}
	f.w.Flags = fe
	mustHandle(t, f) // same head again: done, no review runs
	if fe.key != "" {
		t.Errorf("flags evaluated for a task that did not run (key %q)", fe.key)
	}
}

func findSpan(t *testing.T, tracer *tracetest.Tracer, name string) *tracetest.Span {
	t.Helper()
	for _, sp := range tracer.Spans {
		if sp.Name == name {
			return sp
		}
	}
	t.Fatalf("no %s span recorded", name)
	return nil
}

func assertNoExtraFlagAttrs(t *testing.T, attrs, want map[string]any) {
	t.Helper()
	for k := range attrs {
		if _, ok := want[k]; !ok && strings.HasPrefix(k, "flag.") {
			t.Errorf("unexpected span attr %q", k)
		}
	}
}

type fakeFlags struct {
	variants map[string]string
	key      string
}

func (f *fakeFlags) Variants(_ context.Context, key string) map[string]string {
	f.key = key
	return f.variants
}
