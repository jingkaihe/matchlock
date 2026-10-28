package vfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failOpenWith installs an injectable host open that always fails with err, so
// a resource failure can be driven deterministically without manipulating
// process-wide limits.
func failOpenWith(p *RealFSProvider, err error) {
	p.hostOpen = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
		return nil, err
	}
}

func TestRealFSProviderCountsEMFILEOpenFailure(t *testing.T) {
	p := NewRealFSProvider(t.TempDir())
	require.NoError(t, p.rootErr)
	t.Cleanup(func() { _ = p.Close() })

	injected := &os.PathError{Op: "open", Path: "/mnt/file.txt", Err: syscall.EMFILE}
	failOpenWith(p, injected)

	_, err := p.Open("/file.txt", os.O_RDONLY, 0)
	require.Error(t, err)
	assert.Same(t, injected, err, "the caller must receive the unchanged error")

	stats := p.ResourceStats()
	assert.Equal(t, uint64(1), stats.EMFILE)
	assert.Equal(t, uint64(0), stats.ENOSPC)
	assert.Equal(t, uint64(1), stats.Errors)
	assert.Equal(t, uint64(1), stats.Opens)
	assert.Equal(t, uint64(1), stats.ErrorsByOp["open"])
}

func TestRealFSProviderCountsENOSPCFailure(t *testing.T) {
	p := NewRealFSProvider(t.TempDir())
	require.NoError(t, p.rootErr)
	t.Cleanup(func() { _ = p.Close() })

	injected := &os.PathError{Op: "open", Path: "/mnt/file.txt", Err: syscall.ENOSPC}
	failOpenWith(p, injected)

	_, err := p.Create("/file.txt", 0o644)
	require.Error(t, err)
	assert.Same(t, injected, err, "the caller must receive the unchanged error")

	stats := p.ResourceStats()
	assert.Equal(t, uint64(1), stats.ENOSPC)
	assert.Equal(t, uint64(0), stats.EMFILE)
	assert.Equal(t, uint64(1), stats.Errors)
	assert.Equal(t, uint64(1), stats.Opens)
	assert.Equal(t, uint64(1), stats.ErrorsByOp["create"])
}

func TestRealFSProviderCountsSuccessfulOpen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data"), 0o644))
	p := NewRealFSProvider(dir)
	require.NoError(t, p.rootErr)
	t.Cleanup(func() { _ = p.Close() })

	h, err := p.Open("/file.txt", os.O_RDONLY, 0)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	stats := p.ResourceStats()
	assert.Equal(t, uint64(1), stats.Opens)
	assert.Equal(t, uint64(0), stats.Errors)
	assert.Empty(t, stats.ErrorsByOp)
}

func TestRealFSProviderCountsHandleErrors(t *testing.T) {
	dir := t.TempDir()
	p := NewRealFSProvider(dir)
	require.NoError(t, p.rootErr)
	t.Cleanup(func() { _ = p.Close() })

	h, err := p.Create("/file.txt", 0o644)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	_, err = h.Write([]byte("x"))
	require.Error(t, err)

	stats := p.ResourceStats()
	assert.Equal(t, uint64(1), stats.ErrorsByOp["handle_write"])
	assert.GreaterOrEqual(t, stats.Errors, uint64(1))
}

func TestResourceStatsForwardedThroughWrappers(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data"), 0o644))
	real := NewRealFSProvider(dir)
	require.NoError(t, real.rootErr)
	t.Cleanup(func() { _ = real.Close() })

	hooks := NewHookEngine(nil)
	t.Cleanup(hooks.Close)
	readonly := NewReadonlyProvider(real)
	router := NewMountRouter(map[string]Provider{"/data": readonly})
	wrapped := NewInterceptProvider(router, hooks)

	h, err := wrapped.Open("/data/file.txt", os.O_RDONLY, 0)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	for name, provider := range map[string]Provider{
		"real":      real,
		"readonly":  readonly,
		"router":    router,
		"intercept": wrapped,
	} {
		stats, ok := ResourceStatsOf(provider)
		require.True(t, ok, "%s provider must forward resource stats", name)
		assert.Equal(t, uint64(1), stats.Opens, "%s provider must report the shared open counter", name)
	}
}

func TestResourceStatsOfProviderWithoutCounters(t *testing.T) {
	stats, ok := ResourceStatsOf(NewMemoryProvider())
	assert.False(t, ok)
	assert.Equal(t, ProviderResourceStats{}, stats)
}

func TestRealFSProviderResourceStatsNilReceiver(t *testing.T) {
	var p *RealFSProvider
	assert.Equal(t, ProviderResourceStats{}, p.ResourceStats())
}
