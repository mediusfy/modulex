package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mediusfy/modulex/services/prreview/engine"
	"github.com/mediusfy/modulex/services/prreview/store"
)

func TestProgress(t *testing.T) {
	f := newFixture("key")
	f.w.SiteOrigin = "https://site.example/"
	if err := f.w.Handle(context.Background(), req()); err != nil {
		t.Fatal(err)
	}
	if len(f.comments.history) != 4 {
		t.Fatal(f.comments.history)
	}
	for i, want := range []string{"waiting.svg", "Analyzing PR", "Preparing the review summary", "completed"} {
		body := f.comments.history[i]
		if !strings.Contains(body, want) || !strings.Contains(body, "/pull/7/files") || !strings.Contains(body, "/pull/7/checks") {
			t.Errorf("phase %d: %s", i, body)
		}
	}
	if strings.Contains(f.comments.history[3], ".svg") {
		t.Fatal("terminal animation")
	}
}

// evidenceServer serves one verification report for sha-1 whose head SHA
// and scenario status are sha and status.
func evidenceServer(t *testing.T, sha, status string) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sha") != "sha-1" || r.Header.Get("Authorization") != "" {
			t.Error("wrong request")
		}
		if _, err := fmt.Fprintf(w, `{"sha":%q,"report":"/report","settings":"/settings","revise":"//evil.example","scenarios":[{"name":"export","definition":"/export","status":%q,"observed":"ok|\n<details>@team","recording":"/clip"}]}`, sha, status); err != nil {
			t.Error(err)
		}
	}))
}

// checkVerificationComment asserts the posted comment carries want, never
// the hostile link or mention, and links the recording when evidence was
// usable.
func checkVerificationComment(t *testing.T, last, want, origin string) {
	t.Helper()
	if !strings.Contains(last, want) || strings.Contains(last, "evil.example") || strings.Contains(last, "@team") {
		t.Fatal(last)
	}
	if want != "unavailable" && !strings.Contains(last, "[Watch recording]("+origin+"/clip)") {
		t.Fatal(last)
	}
}

func TestVerification(t *testing.T) {
	for _, tt := range []struct{ name, sha, status, want string }{
		{"pass", "sha-1", "pass", "1 of 1 passed"},
		{"blocked", "sha-1", "blocked", "1 blocked"},
		{"stale", "sha-2", "pass", "unavailable"},
		{"invalid", "sha-1", "approved", "unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := evidenceServer(t, tt.sha, tt.status)
			defer server.Close()
			f := newFixture("")
			f.w.EvidenceOrigin = server.URL
			f.w.EvidenceTransport = server.Client().Transport
			if err := f.w.Handle(t.Context(), req()); err != nil {
				t.Fatal(err)
			}
			checkVerificationComment(t, f.comments.history[len(f.comments.history)-1], tt.want, server.URL)
		})
	}
}

func TestOrigins(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://user@example.org", "https://example.org/path", "https://example.org)", "https://example.org?x=y"} {
		if ValidOrigin(raw) {
			t.Errorf("accepted %q", raw)
		}
	}
	if ValidOrigin("HTTPS://example.org/") || !ValidOrigin("https://Example.org/") {
		t.Fatal("origin case handling")
	}
	if !ValidOrigin("") || !ValidOrigin("https://example.org/") {
		t.Fatal("valid origins refused")
	}
}

func TestReviewCheckout(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "test@example.org")
	git("config", "user.name", "Test")
	git("commit", "--allow-empty", "-qm", "base")
	git("branch", engine.BaseRefName)
	name := "file\n<details>@team.go"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "--", name)
	git("commit", "-qm", "fix(api): validate input")
	files, err := changedFiles(t.Context(), dir)
	if err != nil || len(files) != 1 || files[0] != name {
		t.Fatalf("files %q: %v", files, err)
	}
	kind, err := changeType(t.Context(), dir)
	if err != nil || kind != "Bug fix" {
		t.Fatalf("type %s: %v", kind, err)
	}
	checks, err := (engine.Modulex{}).Review(t.Context(), dir, engine.BaseRefName, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	r := newReport(req(), "abc", "https://site.example")
	r.checks = checks
	r.change = kind
	r.files = files
	r.finish()
	body := r.render()
	if strings.Contains(body, "@team") || !strings.Contains(body, "Bug fix") || !strings.Contains(body, "✅ pass") || !strings.Contains(body, "1 changed file") {
		t.Fatal(body)
	}
}

func TestReviewBlocked(t *testing.T) {
	r := newReport(req(), "abc", "https://site.example")
	r.checks = passResults()
	r.checks[0].Status = "fail"
	r.checks[1].Status = "fail"
	r.finish()
	body := r.render()
	if !strings.Contains(body, "blocked.svg") || !strings.Contains(body, "High") || strings.Contains(body, "reviewing.svg") {
		t.Fatal(body)
	}
	if count := strings.Count(body, "**Some checks failed.**"); count != 1 {
		t.Fatalf("expected failure banner once, got %d:\n%s", count, body)
	}
}

func TestRunningVerificationFinishesInPlace(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := "running"
		if reads.Add(1) > 1 {
			status = "pass"
		}
		if _, err := fmt.Fprintf(w, `{"sha":"sha-1","scenarios":[{"status":%q,"name":"Export"},{"status":"blocked","name":"Import"}]}`, status); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	f := newFixture("")
	f.w.EvidenceOrigin = server.URL
	f.w.EvidenceTransport = server.Client().Transport
	if err := f.w.Handle(t.Context(), req()); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 || len(f.comments.created) != 1 || !strings.Contains(f.comments.history[2], "1 running") || !strings.Contains(f.comments.history[3], "1 of 2 passed") {
		t.Fatal(f.comments.history)
	}
}

func TestEvidenceBounds(t *testing.T) {
	for _, body := range []string{
		strings.Repeat(" ", 32<<10) + `{"sha":"sha-1","scenarios":[{"status":"pass","name":"test"}]}`,
		`{"sha":"sha-1","scenarios":[` + strings.Repeat(`{"status":"pass","name":"test"},`, 20) + `{"status":"pass","name":"test"}]}`,
	} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, err := fmt.Fprint(w, body); err != nil {
				t.Error(err)
			}
		}))
		f := newFixture("")
		f.w.EvidenceOrigin = server.URL
		f.w.EvidenceTransport = server.Client().Transport
		_, err := f.w.readEvidence(t.Context(), req(), "sha-1")
		server.Close()
		if err == nil {
			t.Fatal("accepted oversized evidence")
		}
	}
}

type interruptedEdit struct {
	*fakeCommenter
	failedBody string
}

func (f *interruptedEdit) UpdateComment(ctx context.Context, token, owner, repo string, id int64, body string) error {
	if strings.Contains(body, "· completed") && f.failedBody == "" {
		f.failedBody = body
		return context.DeadlineExceeded
	}
	return f.fakeCommenter.UpdateComment(ctx, token, owner, repo, id, body)
}

func TestFinalEditRetainsResult(t *testing.T) {
	f := newFixture("")
	comments := &interruptedEdit{fakeCommenter: f.comments}
	f.w.Comments = comments
	if err := f.w.Handle(t.Context(), req()); err != nil {
		t.Fatal(err)
	}
	if comments.failedBody == "" || comments.history[len(comments.history)-1] != comments.failedBody {
		t.Fatal("lost the terminal result")
	}
}

func TestRetryEditRechecksIdentity(t *testing.T) {
	for _, field := range []string{"owner", "target", "comment"} {
		t.Run(field, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkRetryIdentity(t, field)
			})
		})
	}
}

func checkRetryIdentity(t *testing.T, field string) {
	t.Helper()
	f := newFixture("")
	before := store.Job{LeaseOwner: "first", TargetSHA: "sha-1", CommentID: 55}
	_, err := f.mem.Mutate(t.Context(), key(), func(_ store.Job) store.Job {
		current := before
		switch field {
		case "owner":
			current.LeaseOwner = "second"
		case "target":
			current.TargetSHA = "sha-2"
		case "comment":
			current.CommentID = 56
		}
		return current
	})
	if err != nil {
		t.Fatal(err)
	}
	edited, err := f.w.retryEdit(t.Context(), key(), "token", "obsolete", &before, context.DeadlineExceeded)
	if edited || (err != nil) != (field == "comment") || len(f.comments.updated) != 0 {
		t.Fatalf("unexpected retry outcome: %v", err)
	}
	if field == "comment" {
		return
	}
	if err := f.w.complete(t.Context(), &publication{key: key(), sha: before.TargetSHA, owner: before.LeaseOwner}, req(), 10); err != nil {
		t.Fatal(err)
	}
	usage, err := f.mem.Total(t.Context(), 42)
	if err != nil || usage.Reviews != 0 {
		t.Fatalf("unexpected usage: %v %v", usage, err)
	}
}

type slowVerification struct{}

func (slowVerification) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestVerificationHonorsParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture("")
		f.w.EvidenceOrigin = "https://evidence.example"
		f.w.EvidenceTransport = slowVerification{}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		r := newReport(req(), "sha-1", "")
		r.evidence = &verification{Scenarios: []scenario{{Name: "Export", Status: running}, {Name: "Import", Status: "pass"}}}
		f.w.refreshEvidence(ctx, req(), r, func() { t.Fatal("unexpected progress") })
		if time.Since(start) != 5*time.Second || r.evidence.Scenarios[1].Status != "pass" {
			t.Fatal("poll outlived parent deadline")
		}
	})
}

func TestPendingWithBlockedScenario(t *testing.T) {
	r := newReport(req(), "sha-1", "")
	r.evidence = &verification{Scenarios: []scenario{{Status: blocked}, {Status: running}}}
	r.finish()
	if r.state != blocked || !strings.Contains(r.stage, "still running") || strings.Contains(r.stage, "Open Review Evidence") {
		t.Fatal(r.stage)
	}
	r.evidence.Report = "https://evidence.example/report"
	r.finish()
	if !strings.Contains(r.stage, "Open Review Evidence") {
		t.Fatal(r.stage)
	}
}

func TestSkippedEditReturningToOriginalTarget(t *testing.T) {
	f := newFixture("")
	p := publication{key: key(), sha: "sha-1", owner: "active"}
	if _, err := f.mem.Mutate(t.Context(), key(), func(j store.Job) store.Job {
		j.LeaseOwner = p.owner
		j.TargetSHA = p.sha
		return j
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.w.complete(t.Context(), &p, req(), 42); err != nil {
		t.Fatal(err)
	}
	job, err := f.mem.Get(t.Context(), key())
	if err != nil || job.LastReviewedSHA != "" || job.ReviewCount != 0 || len(f.q.Tasks()) != 1 {
		t.Fatalf("%+v %v", job, err)
	}
}

type failFirstSave struct {
	JobStore
	failed bool
}

func (s *failFirstSave) Mutate(ctx context.Context, k store.JobKey, fn func(store.Job) store.Job) (store.Job, error) {
	if !s.failed && fn(store.Job{LeaseOwner: "test-owner"}).CommentID != 0 {
		s.failed = true
		return store.Job{}, context.DeadlineExceeded
	}
	return s.JobStore.Mutate(ctx, k, fn)
}

func TestProgressRecoversCreatedID(t *testing.T) {
	f := newFixture("")
	jobs := &failFirstSave{JobStore: f.mem}
	f.w.Jobs = jobs
	if err := f.w.Handle(t.Context(), req()); err != nil {
		t.Fatal(err)
	}
	if !jobs.failed || len(f.comments.created) != 1 || !strings.Contains(f.comments.history[len(f.comments.history)-1], "completed") {
		t.Fatal(f.comments.history)
	}
	// A duplicate task for the already-reviewed head is a no-op: it must
	// neither re-run the review (the failing reviewer would surface as an
	// error) nor replace the completed comment.
	f.reviewer.err = context.DeadlineExceeded
	count := len(f.comments.history)
	if err := f.w.Handle(t.Context(), req()); err != nil || len(f.comments.history) != count {
		t.Fatalf("duplicate task re-ran the review or replaced the prior result: %v", err)
	}
}

func TestPostCommentRejectsExpiredLease(t *testing.T) {
	f := newFixture("")
	p := publication{key: key(), sha: "sha-1", owner: "active", final: true}
	if _, err := f.mem.Mutate(t.Context(), key(), func(j store.Job) store.Job {
		j.LeaseOwner, j.TargetSHA = p.owner, p.sha
		j.LeaseExpiry = time.Now().Add(-time.Minute)
		return j
	}); err != nil {
		t.Fatal(err)
	}
	err := f.w.postComment(t.Context(), &p, "token", newReport(req(), p.sha, ""))
	if !errors.Is(err, context.DeadlineExceeded) || p.delivered || len(f.comments.history) != 0 {
		t.Fatalf("expired lease: %v %v", err, f.comments.history)
	}
}

func TestEnsureCommentRejectsSupersededRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, owner, target string
		wantID              int64
	}{
		{"changed owner", "other", "sha-1", 0},
		// The same worker can retain the ID for a newer target but cannot write stale contents.
		{"changed target", "active", "sha-2", 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture("")
			p := publication{key: key(), sha: "sha-1", owner: "active", createdID: 101}
			if _, err := f.mem.Mutate(t.Context(), key(), func(j store.Job) store.Job {
				j.LeaseOwner, j.TargetSHA = tc.owner, tc.target
				j.LeaseExpiry = time.Now().Add(time.Minute)
				return j
			}); err != nil {
				t.Fatal(err)
			}
			err := f.w.ensureComment(t.Context(), &p, "token", "stale")
			if err == nil || len(f.comments.history) != 0 {
				t.Fatalf("unexpected recovery write: %v %v", err, f.comments.history)
			}
			j, err := f.mem.Get(t.Context(), key())
			if err != nil || j.CommentID != tc.wantID || j.LeaseOwner != tc.owner || j.TargetSHA != tc.target {
				t.Fatalf("unexpected claim: %+v %v", j, err)
			}
		})
	}
}
