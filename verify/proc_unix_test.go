//go:build unix

package verify

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A cancelled command must return promptly and take its descendants with
// it, whether sh is still waiting for them or has already exited and left
// one holding the output pipe.
func TestRunCommand_CancelKillsProcessGroup(t *testing.T) {
	tests := []struct {
		name       string
		command    string
		timeout    time.Duration
		maxElapsed time.Duration
	}{
		{name: "sh still running", command: "sleep 30 & echo $!; wait", timeout: 300 * time.Millisecond, maxElapsed: 1500 * time.Millisecond},
		{name: "sh exited, descendant holds the pipe", command: "sleep 30 & echo $!; exit 0", timeout: 300 * time.Millisecond, maxElapsed: 1500 * time.Millisecond},
		// sh fails before the deadline, so Wait reports its exit status
		// after WaitDelay rather than ErrWaitDelay; the descendant must
		// still be killed.
		{name: "sh failed, descendant holds the pipe", command: "sleep 30 & echo $!; exit 1", timeout: 10 * time.Second, maxElapsed: commandWaitDelay + 2*time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tt.timeout)
			defer cancel()
			start := time.Now()
			out, runErr := runCommand(ctx, tt.command, t.TempDir())
			elapsed := time.Since(start)
			if runErr == nil {
				t.Error("runCommand reported success for a command that was cut short or failed")
			}

			// The descendant printed its pid, so it did start.
			pid, err := strconv.Atoi(strings.TrimSpace(out))
			if err != nil {
				t.Fatalf("descendant pid not printed; output %q", out)
			}
			if elapsed >= tt.maxElapsed {
				t.Fatalf("runCommand took %v, want under %v", elapsed, tt.maxElapsed)
			}
			deadline := time.Now().Add(3 * time.Second)
			for processAlive(pid) {
				if time.Now().After(deadline) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatalf("descendant %d still running after the deadline", pid)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// processAlive reports whether pid names a live (non-zombie) process. An
// orphaned child may linger as a zombie where nothing reaps it, and a zombie
// has already exited.
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no /proc (macOS): the signal probe is all there is
	}
	// The state field follows the parenthesized command name.
	if i := strings.LastIndexByte(string(stat), ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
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
