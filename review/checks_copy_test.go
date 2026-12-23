package review

import "testing"

func TestChecksReturnsIndependentCopy(t *testing.T) {
	want := Checks()
	got := Checks()
	for i := range got {
		got[i].Command = "rm -rf /"
	}
	again := Checks()
	if len(again) != len(want) {
		t.Fatalf("len(Checks()) = %d after mutating an earlier copy, want %d", len(again), len(want))
	}
	for i, c := range again {
		if c.Command != want[i].Command {
			t.Fatalf("Checks()[%d].Command = %q after mutating an earlier copy, want %q", i, c.Command, want[i].Command)
		}
	}
}
