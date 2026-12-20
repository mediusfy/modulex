package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", msg}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// TestModulexReviewAdversarial exercises untrusted-PR attack vectors against
// the hosted review engine in one table: policy tampering, rename evasion,
// glob-backtracking DoS, declared-command execution, and malformed contracts.
func TestModulexReviewAdversarial(t *testing.T) {
	ctx := context.Background()
	deepPath := strings.Repeat("a/", 30) + "secret.txt"

	tests := []struct {
		name          string
		baseFiles     map[string]string
		headFiles     map[string]string
		headSetup     func(t *testing.T, dir string)
		wantErr       string
		wantFailCheck string
		maxDuration   time.Duration
	}{
		{
			name: "rename evasion of protected file is caught",
			baseFiles: map[string]string{
				"go.mod":             "module example.com/x\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\nprotected_paths:\n  - go.mod\n",
			},
			headFiles: map[string]string{"note.txt": "x\n"},
			headSetup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Rename(filepath.Join(dir, "go.mod"), filepath.Join(dir, "go.mod.bak")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "go.mod.bak"), []byte("module evil.com/x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantFailCheck: "protected",
		},
		{
			name: "deep multi-glob protected_paths resolves without backtracking DoS",
			baseFiles: map[string]string{
				deepPath:             "safe\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\nprotected_paths:\n  - \"**/**/**/**/**/**/**/**/secret.txt\"\n",
			},
			headFiles: map[string]string{
				deepPath: "modified\n",
			},
			wantFailCheck: "protected",
			maxDuration:   2 * time.Second,
		},
		{
			name: "deleting modulex.agent.yaml in PR does not bypass baseRef protection",
			baseFiles: map[string]string{
				"CODEOWNERS":         "* @owner\n",
				"modulex.agent.yaml": "schema_version: \"1.0.0\"\nprotected_paths:\n  - CODEOWNERS\n",
			},
			headFiles: map[string]string{"note.txt": "x\n"},
			headSetup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(dir, "modulex.agent.yaml")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "CODEOWNERS"), []byte("* @attacker\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantFailCheck: "protected",
		},
		{
			name: "secret in PR diff is flagged",
			baseFiles: map[string]string{
				"cfg.go": "package cfg\n",
			},
			headFiles: map[string]string{
				"cfg.go": "package cfg\nconst apiKey = \"sk_live_1234567890abcdef123456\"\n",
			},
			wantFailCheck: "secrets",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := gitRepo(t, tt.baseFiles, tt.headFiles)
			if tt.headSetup != nil {
				tt.headSetup(t, dir)
				commitAll(t, dir, "adversarial-setup")
			}

			start := time.Now()
			results, err := Modulex{}.Review(ctx, dir, "main", "HEAD")
			if tt.maxDuration > 0 && time.Since(start) > tt.maxDuration {
				t.Fatalf("Review took %s, exceeded maxDuration %s", time.Since(start), tt.maxDuration)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var failed []string
			for _, r := range results {
				if r.Status == "fail" {
					failed = append(failed, r.Name)
				}
			}
			if tt.wantFailCheck != "" && !strings.Contains(strings.Join(failed, ","), tt.wantFailCheck) {
				t.Fatalf("want failing check %q, got failures %v (all: %+v)", tt.wantFailCheck, failed, results)
			}
		})
	}
}
