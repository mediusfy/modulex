//go:build !unix

package verify

import "os/exec"

// killProcessGroupOnCancel keeps exec's default cancellation (killing the
// direct child only) on platforms without process groups; runCommand's
// WaitDelay still bounds how long it waits for output afterwards.
func killProcessGroupOnCancel(*exec.Cmd) {
	// Nothing to set up: there is no process group to kill here.
}

// killProcessGroup is a no-op where there are no process groups.
func killProcessGroup(*exec.Cmd) (bool, error) { return false, nil }
