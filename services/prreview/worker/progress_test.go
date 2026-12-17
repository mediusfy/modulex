package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mediusfy/modulex/services/prreview/engine"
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

func TestVerification(t *testing.T) {
	for _, tt := range []struct{ name, sha, status, want string }{
		{"pass", "sha-1", "pass", "1 of 1 passed"},
		{"blocked", "sha-1", "blocked", "1 blocked"},
		{"stale", "sha-2", "pass", "unavailable"},
		{"invalid", "sha-1", "approved", "unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("sha") != "sha-1" || r.Header.Get("Authorization") != "" {
					t.Error("wrong request")
				}
				if _, err := fmt.Fprintf(w, `{"sha":%q,"report":"/report","settings":"/settings","revise":"//evil.example","scenarios":[{"name":"export","definition":"/export","status":%q,"observed":"ok|\n<details>@team","recording":"/clip"}]}`, tt.sha, tt.status); err != nil {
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
			last := f.comments.history[len(f.comments.history)-1]
			if !strings.Contains(last, tt.want) || strings.Contains(last, "evil.example") || strings.Contains(last, "@team") {
				t.Fatal(last)
			}
			if tt.want != "unavailable" && !strings.Contains(last, "[Watch recording]("+server.URL+"/clip)") {
				t.Fatal(last)
			}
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
	r.finish()
	body := r.render()
	if !strings.Contains(body, "blocked.svg") || !strings.Contains(body, "High") || strings.Contains(body, "reviewing.svg") {
		t.Fatal(body)
	}
}

func TestRunningVerificationFinishesInPlace(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := "running"
		if reads.Add(1) > 1 {
			status = "pass"
		}
		if _, err := fmt.Fprintf(w, `{"sha":"sha-1","scenarios":[{"status":%q,"name":"Export"}]}`, status); err != nil {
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
	if reads.Load() != 2 || len(f.comments.created) != 1 || !strings.Contains(f.comments.history[2], "1 running") || !strings.Contains(f.comments.history[3], "1 of 1 passed") {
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
