//go:build unix

package testutil

import (
	"errors"
	"syscall"
)

// processAlive reports whether a process with the given pid exists on this host.
// known is false when liveness cannot be determined.
func processAlive(pid int) (alive bool, known bool) {
	if pid <= 0 {
		return false, false
	}
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil:
		return true, true
	case errors.Is(err, syscall.ESRCH):
		return false, true
	case errors.Is(err, syscall.EPERM):
		// The process exists but belongs to another user.
		return true, true
	default:
		return false, false
	}
}
