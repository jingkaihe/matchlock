package acceptance

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostFSWalkBenchmarkRatioNotGatedOnQEMU pins the regression where
// TestHostFSWalkBenchmark returned early whenever MATCHLOCK_BACKEND=qemu, so
// the suite's only walk-performance assertion was dead code on the fallback
// backend (and an auto-selected QEMU backend ran it anyway because the env var
// was unset). The benchmark is acceptance-tagged, so this untagged static guard
// keeps the enforcement reachable from the ordinary `go test ./...` suite.
func TestHostFSWalkBenchmarkRatioNotGatedOnQEMU(t *testing.T) {
	src, err := os.ReadFile("hostfs_walk_bench_test.go")
	require.NoError(t, err, "read walk benchmark source")
	source := string(src)

	assert.NotContains(t, source, "MATCHLOCK_BACKEND",
		"the walk benchmark must not gate, skip or special-case the ratio for any backend; QEMU/TCG must enforce it too")
	assert.Contains(t, source, "require.LessOrEqualf(t, fixed.best, limit",
		"the best-of-N walk ratio assertion must stay reachable on every backend")
	assert.Contains(t, source, "walkBenchWarmupRuns",
		"the measurement must discard a fixed warmup before collecting samples")
	assert.Contains(t, source, "func walkBenchMedian",
		"the measurement must report a median alongside the best-of-N statistic")
}
