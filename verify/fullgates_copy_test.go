package verify

import "testing"

func TestFullGatesReturnsIndependentCopy(t *testing.T) {
	want := FullGates()
	got := FullGates()
	for i := range got {
		got[i].Command = "rm -rf /"
	}
	again := FullGates()
	if len(again) != len(want) {
		t.Fatalf("len(FullGates()) = %d after mutating an earlier copy, want %d", len(again), len(want))
	}
	for i, c := range again {
		if c.Command != want[i].Command {
			t.Fatalf("FullGates()[%d].Command = %q after mutating an earlier copy, want %q", i, c.Command, want[i].Command)
		}
	}
}
