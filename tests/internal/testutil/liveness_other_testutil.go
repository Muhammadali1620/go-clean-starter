//go:build !unix

package testutil

// processAlive cannot determine liveness on this platform; the janitor then relies on database age only.
func processAlive(pid int) (alive bool, known bool) {
	return false, false
}
