package verify

import "testing"

func TestFullGatesReturnsIndependentCopy(t *testing.T) {
	got := FullGates()
	want := got[0].Command
	got[0].Command = "rm -rf /"
	if again := FullGates(); again[0].Command != want {
		t.Fatalf("FullGates()[0].Command = %q after mutating an earlier copy, want %q", again[0].Command, want)
	}
}
