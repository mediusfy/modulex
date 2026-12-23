package review

import "testing"

func TestChecksReturnsIndependentCopy(t *testing.T) {
	got := Checks()
	want := got[0].Command
	got[0].Command = "rm -rf /"
	if again := Checks(); again[0].Command != want {
		t.Fatalf("Checks()[0].Command = %q after mutating an earlier copy, want %q", again[0].Command, want)
	}
}
