package vfs

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeMounts is the mount table used by the probe tests: a healthy memory
// mount, a healthy host_fs mount and a host_fs mount whose root does not exist.
func probeMounts(t *testing.T) (*MountRouter, string, string) {
	t.Helper()
	hostRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostRoot, "file.txt"), []byte("data"), 0o644))
	missingRoot := filepath.Join(t.TempDir(), "does-not-exist")

	router := NewMountRouter(map[string]Provider{
		"/guest/mem":  NewMemoryProvider(),
		"/guest/host": NewRealFSProvider(hostRoot),
		"/guest/bad":  NewRealFSProvider(missingRoot),
	})
	return router, hostRoot, missingRoot
}

// TestProbeReportsHealthyMemoryAndHostFSMounts is acceptance criterion 1: a
// host-side probe succeeds for healthy memory and host_fs mounts.
func TestProbeReportsHealthyMemoryAndHostFSMounts(t *testing.T) {
	router, _, _ := probeMounts(t)
	server := NewVFSServer(router)

	for _, mount := range []string{"/guest/mem", "/guest/host"} {
		result := server.Probe(mount)
		assert.True(t, result.OK, "mount %s should probe ok: %+v", mount, result)
		assert.Zero(t, result.Errno)
		assert.Empty(t, result.ErrKind)
		assert.Empty(t, result.ErrOriginal)
		assert.Equal(t, mount, result.Mount)
		assert.GreaterOrEqual(t, result.DurMS, 0.0)
	}

	stats := server.Stats()
	assert.Equal(t, uint64(2), stats.Ops[opName(OpGetattr)].Requests,
		"probes are normal dispatches and must be counted")
	assert.Equal(t, uint64(0), stats.Ops[opName(OpGetattr)].Errors)
}

// TestProbeReportsProviderFailureWithKindAndOriginalError is acceptance
// criterion 1: a provider configured to fail yields an error probe carrying
// err_kind and err_original, while the mapped errno stays what a guest request
// would receive.
func TestProbeReportsProviderFailureWithKindAndOriginalError(t *testing.T) {
	router, _, missingRoot := probeMounts(t)
	server := NewVFSServer(router)

	result := server.Probe("/guest/bad")
	require.False(t, result.OK)
	assert.Equal(t, int32(-int32(syscall.ENOENT)), result.Errno,
		"the probe must report the same mapped errno a guest request gets")
	assert.NotEmpty(t, result.ErrKind)
	assert.NotEmpty(t, result.ErrOriginal)
	assert.Contains(t, result.ErrOriginal, missingRoot)
	assert.Equal(t, "/guest/bad", result.Mount)

	stats := server.Stats()
	assert.Equal(t, uint64(1), stats.Ops[opName(OpGetattr)].Errors)
	assert.Equal(t, uint64(1), stats.ErrorsByKind[result.ErrKind])
}

// TestProbeDoesNotRequireALiveSession proves the probe is a fresh dispatch: it
// works with no tracked session and creates none.
func TestProbeDoesNotRequireALiveSession(t *testing.T) {
	server := NewVFSServer(NewMemoryProvider())

	result := server.Probe("/")
	assert.True(t, result.OK)
	assert.Empty(t, server.Sessions())
}

// TestProbeUnknownMountReportsENOENT locks the read-only probe behaviour for a
// path no configured mount contains.
func TestProbeUnknownMountReportsENOENT(t *testing.T) {
	router, _, _ := probeMounts(t)
	server := NewVFSServer(router)

	result := server.Probe("/elsewhere")
	require.False(t, result.OK)
	assert.Equal(t, int32(-int32(syscall.ENOENT)), result.Errno)
}

// TestProbeNilServerNeverPanics keeps the nil receiver usable for callers that
// probe a sandbox without VFS mounts.
func TestProbeNilServerNeverPanics(t *testing.T) {
	var server *VFSServer
	result := server.Probe("/guest/mem")
	assert.False(t, result.OK)
	assert.NotEmpty(t, result.ErrOriginal)
	assert.Empty(t, server.Mounts())
}

// TestMountsEnumeratesConfiguredPaths locks the mount enumeration used by the
// host status document and the CLI probe.
func TestMountsEnumeratesConfiguredPaths(t *testing.T) {
	router, _, _ := probeMounts(t)
	server := NewVFSServer(router)

	assert.Equal(t, []string{"/guest/bad", "/guest/host", "/guest/mem"}, server.Mounts())

	// A provider without a mount table reports no mounts instead of failing.
	bare := NewVFSServer(NewMemoryProvider())
	assert.Empty(t, bare.Mounts())
}

// TestMountPathsForwardThroughProviderWrappers proves the wrapper providers
// forward the mount table (and the attribution lookup) so an intercepted or
// read-only mount stays visible to diagnostics.
func TestMountPathsForwardThroughProviderWrappers(t *testing.T) {
	router, _, _ := probeMounts(t)

	readonly := NewReadonlyProvider(router)
	assert.Equal(t, []string{"/guest/bad", "/guest/host", "/guest/mem"},
		mustMounts(t, NewVFSServer(readonly)))

	assert.Equal(t, "/guest/host", readonly.MountPathForPath("/guest/host/deep/file"))

	hooks := NewHookEngine(nil)
	defer hooks.Close()
	intercepted := NewInterceptProvider(router, hooks)
	assert.Equal(t, []string{"/guest/bad", "/guest/host", "/guest/mem"},
		mustMounts(t, NewVFSServer(intercepted)))
	assert.Equal(t, "/guest/mem", intercepted.(*interceptProvider).MountPathForPath("/guest/mem/a"))
}

func mustMounts(t *testing.T, server *VFSServer) []string {
	t.Helper()
	return server.Mounts()
}

// TestSessionObserverRunsOnOpenAndClose proves the sandbox hook point fires at
// exactly the session transitions and that a panicking observer cannot change
// request handling.
func TestSessionObserverRunsOnOpenAndClose(t *testing.T) {
	server := NewVFSServer(NewMemoryProvider())

	var opens atomic.Int64
	var closes atomic.Int64
	server.SetSessionObserver(func() {
		open, _ := server.SessionCounters()
		if open == 0 {
			closes.Add(1)
			return
		}
		opens.Add(1)
	})

	client, done := startAddressedSession(t, server, "7:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/"})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)
	require.NoError(t, client.Close())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("session handler did not finish")
	}

	assert.Equal(t, int64(1), opens.Load())
	assert.Equal(t, int64(1), closes.Load())

	// A panicking observer must not break serving.
	server.SetSessionObserver(func() { panic("observer boom") })
	client2, done2 := startAddressedSession(t, server, "8:5001")
	writeVFSRequest(t, client2, VFSRequest{Op: OpGetattr, Path: "/"})
	require.Equal(t, int32(0), readVFSResponse(t, client2).Err)
	require.NoError(t, client2.Close())
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("session handler with panicking observer did not finish")
	}

	// A nil observer detaches it again without panicking.
	server.SetSessionObserver(nil)
	server.notifySessionChange()
}

// TestSessionObserverNilAndDetachedAreNoOps keeps the optional observer safe
// for an unconfigured server: no notification, no panic.
func TestSessionObserverNilAndDetachedAreNoOps(t *testing.T) {
	server := NewVFSServer(NewMemoryProvider())
	server.notifySessionChange()

	var notifications atomic.Int64
	server.SetSessionObserver(func() { notifications.Add(1) })
	server.notifySessionChange()
	require.Equal(t, int64(1), notifications.Load())

	server.SetSessionObserver(nil)
	server.notifySessionChange()
	assert.Equal(t, int64(1), notifications.Load(), "a detached observer must not run")
}
