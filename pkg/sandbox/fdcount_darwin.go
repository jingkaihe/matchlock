//go:build darwin

package sandbox

import "os"

// countOpenFDs reports how many file descriptors the process currently has
// open. Darwin exposes them as entries in /dev/fd. The count is an
// approximation used only for diagnostics; it never affects sandbox
// behaviour.
//
// It deliberately uses Open+Readdirnames instead of os.ReadDir: fdescfs
// entries are live file descriptors, and os.ReadDir's per-entry stat can race
// with the descriptor it just opened on a busy process ("fstatat /dev/fd: bad
// file descriptor"). Readdirnames only reads the directory names, which is all
// the diagnostic count needs.
func countOpenFDs() (int, error) {
	dir, err := os.Open("/dev/fd")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return 0, err
	}
	return len(names), nil
}
