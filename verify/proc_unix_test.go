//go:build unix

package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A cancelled command must return promptly and take its grandchildren with
// it, not wait for them to finish on their own.
func TestRunCommand_CancelKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "survived")
	// sh forks the sleep (it is not the last command), so sleep is a
	// grandchild of runCommand's process.
	command := "sleep 2; touch " + marker + "; true"

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runCommand(ctx, command, dir)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("runCommand succeeded after its context ended")
	}
	if elapsed >= time.Second {
		t.Fatalf("runCommand waited %v for a grandchild after its context ended", elapsed)
	}

	time.Sleep(2500 * time.Millisecond)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("grandchild kept running after cancellation")
	}
}

func TestTailBuffer(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		limit  int
		want   string
	}{
		{name: "under limit", writes: []string{"ab", "cd"}, limit: 10, want: "abcd"},
		{name: "spill across writes", writes: []string{"abcdef", "gh"}, limit: 4, want: "efgh"},
		{name: "single write over limit", writes: []string{strings.Repeat("x", 6) + "yz"}, limit: 2, want: "yz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &tailBuffer{limit: tt.limit}
			for _, w := range tt.writes {
				if n, err := b.Write([]byte(w)); err != nil || n != len(w) {
					t.Fatalf("Write(%q) = %d, %v", w, n, err)
				}
			}
			if got := b.String(); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
