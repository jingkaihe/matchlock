package sandbox

import (
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// newVFSDiagnosticsFixture builds a bare Sandbox around a real VFS server with
// two memory mounts. It never creates a VM, so the diagnostic surfaces can be
// exercised directly (and the two mounts let a test prove a drop is scoped).
func newVFSDiagnosticsFixture(t *testing.T) (*Sandbox, *vfs.VFSServer) {
	t.Helper()
	mgr := state.NewManagerWithDir(t.TempDir())
	server := vfs.NewVFSServer(vfs.NewMountRouter(map[string]vfs.Provider{
		"/guest/repo": vfs.NewMemoryProvider(),
		"/guest/data": vfs.NewMemoryProvider(),
	}))
	sb := &Sandbox{
		id: "vm-vfs-diagnostics",
		config: &api.Config{
			ID: "vm-vfs-diagnostics",
			VFS: &api.VFSConfig{Mounts: map[string]api.MountConfig{
				"/guest/repo": {Type: api.MountTypeMemory},
				"/guest/data": {Type: api.MountTypeMemory},
			}},
		},
		vfsServer: server,
		stateMgr:  mgr,
		logPaths:  observe.PathModePrefix,
	}
	return sb, server
}

// startVFSDiagnosticSession wires a client to the server's connection handler and
// returns the client side plus a channel closed when the handler returns.
func startVFSDiagnosticSession(t *testing.T, server *vfs.VFSServer) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleConnection(serverConn)
	}()
	return client, done
}

func waitVFSHandlerDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("VFS session handler did not finish after the diagnostic drop")
	}
}

func sessionForMount(t *testing.T, sessions []vfs.SessionInfo, mount string) vfs.SessionInfo {
	t.Helper()
	for _, info := range sessions {
		if info.Mount == mount {
			return info
		}
	}
	t.Fatalf("no session reported for mount %q (have %+v)", mount, sessions)
	return vfs.SessionInfo{}
}

// TestVFSStatsReportsAlwaysOnCounters proves the sandbox diagnostic surface
// carries the always-on server counters and the sink dropped counter.
func TestVFSStatsReportsAlwaysOnCounters(t *testing.T) {
	sb, server := newVFSDiagnosticsFixture(t)

	repoClient, repoDone := startVFSDiagnosticSession(t, server)
	defer func() {
		_ = repoClient.Close()
		waitVFSHandlerDone(t, repoDone)
	}()

	writeHostStatusRequest(t, repoClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readHostStatusResponse(t, repoClient).Err)

	writeHostStatusRequest(t, repoClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/repo/missing"})
	require.NotZero(t, readHostStatusResponse(t, repoClient).Err)

	stats := sb.VFSStats()
	assert.GreaterOrEqual(t, stats.Requests, uint64(2))
	assert.GreaterOrEqual(t, stats.Errors, uint64(1))
	assert.Equal(t, uint64(1), stats.SessionsOpen)
	assert.Equal(t, uint64(0), stats.SessionsLost)
	require.Contains(t, stats.Ops, "getattr")
	assert.GreaterOrEqual(t, stats.Ops["getattr"].Requests, uint64(2))
	assert.GreaterOrEqual(t, stats.Ops["getattr"].Errors, uint64(1))
	assert.NotEmpty(t, stats.ErrorsByKind)
	assert.Equal(t, uint64(0), stats.Dropped)
}

// TestVFSStatsReportsSinkDropped proves the dropped counter is wired from the
// host event sink. Emitting on a closed sink deterministically counts a drop.
func TestVFSStatsReportsSinkDropped(t *testing.T) {
	sink := observe.NewSink(observe.Options{
		Path:     filepath.Join(t.TempDir(), "events.jsonl"),
		Level:    slog.LevelDebug,
		QueueLen: 4,
	})
	require.NoError(t, sink.Close())
	sink.Emit(observe.NewEvent(nil))
	require.Equal(t, uint64(1), sink.Dropped())

	sb := &Sandbox{
		id:        "vm-vfs-dropped",
		vfsServer: vfs.NewVFSServer(vfs.NewMemoryProvider()),
		eventSink: sink,
	}
	assert.Equal(t, uint64(1), sb.VFSStats().Dropped)
}

// TestVFSDropSessionIsScopedAndPreservesErrno covers acceptance criterion 3: a
// drop closes exactly the addressed mount with the diagnostic reason, the other
// mount's session keeps serving with the same errno mapping, and no sandbox
// request path is otherwise changed.
func TestVFSDropSessionIsScopedAndPreservesErrno(t *testing.T) {
	sb, server := newVFSDiagnosticsFixture(t)

	repoClient, repoDone := startVFSDiagnosticSession(t, server)
	defer func() { _ = repoClient.Close() }()
	dataClient, dataDone := startVFSDiagnosticSession(t, server)
	defer func() {
		_ = dataClient.Close()
		waitVFSHandlerDone(t, dataDone)
	}()

	// Attribute both sessions to their mounts.
	writeHostStatusRequest(t, repoClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readHostStatusResponse(t, repoClient).Err)
	writeHostStatusRequest(t, dataClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readHostStatusResponse(t, dataClient).Err)

	// The errno mapping for a failing request is captured before the drop so
	// the same request can be compared afterwards.
	writeHostStatusRequest(t, repoClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/repo/missing"})
	repoMissingErrno := readHostStatusResponse(t, repoClient).Err
	require.NotZero(t, repoMissingErrno)

	writeHostStatusRequest(t, dataClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/data/missing"})
	beforeDropErrno := readHostStatusResponse(t, dataClient).Err
	require.NotZero(t, beforeDropErrno)

	sessions := server.Sessions()
	require.Len(t, sessions, 2)
	require.Equal(t, vfs.SessionStateOpen, sessionForMount(t, sessions, "/guest/data").State)

	info, err := sb.VFSDropSession("/guest/repo")
	require.NoError(t, err)
	assert.Equal(t, "/guest/repo", info.Mount)
	assert.Equal(t, vfs.SessionStateClosed, info.State)
	assert.Equal(t, observe.ReasonDiagnostic, info.CloseReason)
	assert.GreaterOrEqual(t, info.Requests, uint64(1))

	// The handler for the dropped mount finishes as a peer disconnect would.
	waitVFSHandlerDone(t, repoDone)

	// Other mounts remain open and still serve exactly as before the drop.
	sessions = server.Sessions()
	assert.Equal(t, vfs.SessionStateClosed, sessionForMount(t, sessions, "/guest/repo").State)
	assert.Equal(t, vfs.SessionStateOpen, sessionForMount(t, sessions, "/guest/data").State)

	writeHostStatusRequest(t, dataClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readHostStatusResponse(t, dataClient).Err)

	writeHostStatusRequest(t, dataClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/data/missing"})
	assert.Equal(t, beforeDropErrno, readHostStatusResponse(t, dataClient).Err,
		"the errno mapping must be unchanged by a diagnostic drop")

	// The dropped client observes a closed transport, which is the failure the
	// guest maps to its unchanged EIO (it never sees a new errno).
	_, writeErr := repoClient.Write([]byte{0, 0, 0, 1, 0})
	assert.Error(t, writeErr)

	// The dropped mount's errno mapping is unchanged: a fresh host-side
	// dispatch of the same failing path returns the same errno as before the
	// drop, and the mount is still healthy on its host side.
	droppedProbe := server.Probe("/guest/repo/missing")
	assert.Equal(t, repoMissingErrno, droppedProbe.Errno)
	assert.True(t, server.Probe("/guest/repo").OK)

	stats := sb.VFSStats()
	assert.Equal(t, uint64(1), stats.SessionsOpen)
	assert.GreaterOrEqual(t, stats.SessionsLost, uint64(1))
	assert.Equal(t, uint64(0), stats.ErrorsByKind[observe.ErrKindEMFILE])
}

// TestVFSDropSessionUnknownMountNamesPath keeps an unknown mount path the only
// error case and names the requested path.
func TestVFSDropSessionUnknownMountNamesPath(t *testing.T) {
	sb, _ := newVFSDiagnosticsFixture(t)

	_, err := sb.VFSDropSession("/guest/nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/guest/nope")
	assert.ErrorIs(t, err, vfs.ErrSessionNotFound)
}

// TestVFSDiagnosticsZeroSandboxIsSafe keeps the diagnostic surfaces usable on
// a bare Sandbox value (and a nil receiver).
func TestVFSDiagnosticsZeroSandboxIsSafe(t *testing.T) {
	var nilSandbox *Sandbox
	assert.Equal(t, VFSStats{}, nilSandbox.VFSStats())
	_, err := nilSandbox.VFSDropSession("/guest/repo")
	require.Error(t, err)
	assert.ErrorIs(t, err, vfs.ErrSessionNotFound)
	assert.Contains(t, err.Error(), "/guest/repo")

	bare := &Sandbox{id: "vm-bare"}
	assert.Equal(t, VFSStats{}, bare.VFSStats())
}

// TestVFSSessionSnapshotExposesRegistry keeps the SIGUSR1 dump data source
// wired: the sandbox reports the always-on registry snapshot and the host event
// sink, and both stay nil-safe.
func TestVFSSessionSnapshotExposesRegistry(t *testing.T) {
	sb, server := newVFSDiagnosticsFixture(t)

	repoClient, repoDone := startVFSDiagnosticSession(t, server)
	defer func() {
		_ = repoClient.Close()
		waitVFSHandlerDone(t, repoDone)
	}()
	dataClient, dataDone := startVFSDiagnosticSession(t, server)
	defer func() {
		_ = dataClient.Close()
		waitVFSHandlerDone(t, dataDone)
	}()

	writeHostStatusRequest(t, repoClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readHostStatusResponse(t, repoClient).Err)
	writeHostStatusRequest(t, dataClient, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readHostStatusResponse(t, dataClient).Err)

	sessions := sb.VFSSessions()
	require.Len(t, sessions, 2)
	mounts := map[string]bool{}
	for _, info := range sessions {
		mounts[info.Mount] = true
		assert.Equal(t, vfs.SessionStateOpen, info.State)
	}
	assert.True(t, mounts["/guest/repo"], "sessions must be attributed to their mounts: %+v", sessions)
	assert.True(t, mounts["/guest/data"], "sessions must be attributed to their mounts: %+v", sessions)

	assert.Nil(t, sb.VFSEventSink(), "a fixture without a sink reports none")

	sink := observe.NewSink(observe.Options{Path: filepath.Join(t.TempDir(), "events.jsonl")})
	t.Cleanup(func() { _ = sink.Close() })
	sb.eventSink = sink
	assert.Same(t, sink, sb.VFSEventSink())

	var nilSandbox *Sandbox
	assert.Nil(t, nilSandbox.VFSSessions())
	assert.Nil(t, nilSandbox.VFSEventSink())
	bare := &Sandbox{id: "vm-bare"}
	assert.Nil(t, bare.VFSSessions())
	assert.Nil(t, bare.VFSEventSink())
}
