package verify

import "testing"

func TestFullGatesReturnsIndependentCopy(t *testing.T) {
	want := FullGates()
	got := FullGates()
	for i := range got {
		got[i].Command = "rm -rf /"
	}
	for i, c := range FullGates() {
		if c.Command != want[i].Command {
			t.Fatalf("FullGates()[%d].Command = %q after mutating an earlier copy, want %q", i, c.Command, want[i].Command)
		}
	}
}
