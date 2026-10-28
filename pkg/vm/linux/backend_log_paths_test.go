//go:build linux

package linux

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vm"
)

func firecrackerBootArgsForLogPaths(t *testing.T, mode observe.PathMode) string {
	t.Helper()

	m := &LinuxMachine{
		id: "vm-log-paths",
		config: &vm.VMConfig{
			ID:         "vm-log-paths",
			CPUs:       1,
			MemoryMB:   512,
			NoNetwork:  true,
			KernelPath: "/kernel",
			RootfsPath: "/rootfs",
			LogPaths:   mode,
		},
	}

	cfg := decodeFirecrackerConfigForTest(t, m.generateFirecrackerConfig())
	return cfg.BootSource.BootArgs
}

func TestFirecrackerBootArgsAnnounceLogPathsMode(t *testing.T) {
	for _, mode := range []observe.PathMode{observe.PathModeFull, observe.PathModeHash} {
		args := firecrackerBootArgsForLogPaths(t, mode)
		assert.Contains(t, args, observe.LogPathsKernelArg+string(mode))
	}
}

func TestFirecrackerBootArgsOmitDefaultLogPathsMode(t *testing.T) {
	for _, mode := range []observe.PathMode{"", observe.PathModePrefix, observe.PathMode("bogus")} {
		args := firecrackerBootArgsForLogPaths(t, mode)
		assert.NotContains(t, args, observe.LogPathsKernelArg,
			"default/invalid mode must leave the command line byte-identical, mode=%q", mode)
	}
}

func TestFirecrackerBootArgsLogPathsPlacedOnce(t *testing.T) {
	args := firecrackerBootArgsForLogPaths(t, observe.PathModeHash)
	require.Equal(t, 1, countSubstring(args, observe.LogPathsKernelArg))
}

func countSubstring(haystack, needle string) int {
	count := 0
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			count++
		}
	}
	return count
}
