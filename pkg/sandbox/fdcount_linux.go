//go:build linux

package sandbox

import "os"

// countOpenFDs reports how many file descriptors the process currently has
// open. Linux exposes them as entries in /proc/self/fd. The directory read
// itself briefly holds one descriptor, so the count is an approximation used
// only for diagnostics; it never affects sandbox behaviour.
func countOpenFDs() (int, error) {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, err
	}
	return len(entries), nil
}
