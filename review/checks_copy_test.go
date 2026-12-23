package review

import "testing"

func TestChecksReturnsIndependentCopy(t *testing.T) {
	want := Checks()
	got := Checks()
	for i := range got {
		got[i].Command = "rm -rf /"
	}
	for i, c := range Checks() {
		if c.Command != want[i].Command {
			t.Fatalf("Checks()[%d].Command = %q after mutating an earlier copy, want %q", i, c.Command, want[i].Command)
		}
	}
}
