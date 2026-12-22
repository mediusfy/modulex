//go:build !unix

package verify

import "os/exec"

// killProcessTreeOnCancel keeps exec's default cancellation (killing the
// direct child) on platforms without process groups; runCommand's
// WaitDelay still bounds how long it waits for output afterwards.
func killProcessTreeOnCancel(*exec.Cmd) {}
