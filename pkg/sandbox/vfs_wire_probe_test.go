package sandbox

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/internal/testutil"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// startVFSProbeServer serves a VFS server on the vsock UDS a state directory
// exposes and returns the socket path.
func startVFSProbeServer(t *testing.T, stateDir string, mounts map[string]vfs.Provider) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	socketPath := VFSProbeSocketPath(stateDir)
	testutil.RequireSockPathFits(t, socketPath)

	server := vfs.NewVFSServer(vfs.NewMountRouter(mounts))
	stop, err := server.ServeUDSBackground(socketPath)
	require.NoError(t, err)
	t.Cleanup(stop)
	return socketPath
}

func TestVFSProbeSocketPath(t *testing.T) {
	assert.Equal(t, filepath.Join("/var/lib/matchlock/vm-1", "vsock.sock_5001"), VFSProbeSocketPath("/var/lib/matchlock/vm-1"))
	assert.Equal(t, "/var/lib/matchlock/vm-1/vsock.sock_5001", VFSPortSocketPath("/var/lib/matchlock/vm-1/vsock.sock"))
	assert.Equal(t, "", VFSProbeSocketPath(""))
	assert.Equal(t, "", VFSPortSocketPath(""))
}

func TestProbeVFSMountOverSocketHealthyMount(t *testing.T) {
	stateDir := testutil.ShortTempDir(t)
	socketPath := startVFSProbeServer(t, stateDir, map[string]vfs.Provider{
		"/workspace/data": vfs.NewMemoryProvider(),
	})

	result := ProbeVFSMountOverSocket(context.Background(), socketPath, "/workspace/data", time.Second)
	assert.True(t, result.OK, "healthy mount must probe ok, got %+v", result)
	assert.Equal(t, "/workspace/data", result.Mount)
	assert.Zero(t, result.Errno)
	assert.Empty(t, result.ErrKind)
	assert.Empty(t, result.ErrOriginal)
	assert.GreaterOrEqual(t, result.DurMS, 0.0)
}

func TestProbeVFSMountOverSocketUnknownMountReportsErrno(t *testing.T) {
	stateDir := testutil.ShortTempDir(t)
	socketPath := startVFSProbeServer(t, stateDir, map[string]vfs.Provider{
		"/workspace/data": vfs.NewMemoryProvider(),
	})

	result := ProbeVFSMountOverSocket(context.Background(), socketPath, "/workspace/missing", time.Second)
	require.False(t, result.OK)
	assert.NotZero(t, result.Errno)
	assert.Equal(t, observe.ErrKindOther, result.ErrKind)
	assert.Contains(t, result.ErrOriginal, "wire errno")
	assert.Contains(t, result.ErrOriginal, "ENOENT")
}

func TestProbeVFSMountOverSocketDialFailure(t *testing.T) {
	socketPath := filepath.Join(testutil.ShortTempDir(t), "absent.sock")
	testutil.RequireSockPathFits(t, socketPath)

	result := ProbeVFSMountOverSocket(context.Background(), socketPath, "/workspace", time.Second)
	require.False(t, result.OK)
	assert.NotEmpty(t, result.ErrKind)
	assert.NotEmpty(t, result.ErrOriginal)
	assert.Contains(t, result.ErrOriginal, ErrVFSProbeDial.Error())
	assert.Zero(t, result.Errno)
}

func TestProbeVFSMountOverSocketTimesOutWithoutHanging(t *testing.T) {
	socketPath := filepath.Join(testutil.ShortTempDir(t), "stall.sock")
	testutil.RequireSockPathFits(t, socketPath)
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()
	t.Cleanup(func() {
		select {
		case conn := <-accepted:
			_ = conn.Close()
		default:
		}
	})

	start := time.Now()
	result := ProbeVFSMountOverSocket(context.Background(), socketPath, "/workspace", 150*time.Millisecond)
	elapsed := time.Since(start)

	require.False(t, result.OK)
	assert.Less(t, elapsed, 3*time.Second, "a stalled host must not hang the probe")
	assert.NotEmpty(t, result.ErrOriginal)
}

func TestProbeVFSMountOverSocketRejectsMalformedReply(t *testing.T) {
	socketPath := filepath.Join(testutil.ShortTempDir(t), "bad.sock")
	testutil.RequireSockPathFits(t, socketPath)
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		// Read the probe frame (header + payload) so the client is not reset.
		header := make([]byte, 4)
		if _, readErr := io.ReadFull(conn, header); readErr != nil {
			return
		}
		payload := make([]byte, binary.BigEndian.Uint32(header))
		if _, readErr := io.ReadFull(conn, payload); readErr != nil {
			return
		}
		// Reply with a zero-length frame, which the client must reject.
		_, _ = conn.Write([]byte{0, 0, 0, 0})
	}()

	result := ProbeVFSMountOverSocket(context.Background(), socketPath, "/workspace", time.Second)
	require.False(t, result.OK)
	assert.Contains(t, result.ErrOriginal, ErrVFSProbeResponse.Error())
}

func TestLoadVFSHostStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, VFSHostStatusDir, VFSHostStatusFileName)
	document := VFSHostStatus{
		VMID:     "vm-1",
		Listener: "unix:/tmp/vsock.sock_5001",
		Mounts: []VFSMountStatus{{
			Mount:    "/workspace/data",
			HostSide: VFSHostSideOK,
		}},
	}
	require.NoError(t, writeVFSHostStatusFile(path, document))

	loaded, err := LoadVFSHostStatus(path)
	require.NoError(t, err)
	assert.Equal(t, "vm-1", loaded.VMID)
	require.Len(t, loaded.Mounts, 1)
	assert.Equal(t, VFSHostSideOK, loaded.Mounts[0].HostSide)

	_, err = LoadVFSHostStatus(filepath.Join(dir, "absent.json"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, os.ErrNotExist), "a missing document must preserve fs.ErrNotExist")
	assert.ErrorIs(t, err, ErrVFSHostStatusRead)

	badPath := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(badPath, []byte("{"), 0o644))
	_, err = LoadVFSHostStatus(badPath)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrVFSHostStatusDecode)

	_, err = LoadVFSHostStatus("")
	assert.ErrorIs(t, err, ErrVFSHostStatusRead)
}

func TestVFSMountsFromConfigDescribesAndRedacts(t *testing.T) {
	config := &api.Config{
		VFS: &api.VFSConfig{
			Workspace: "/workspace",
			Mounts: map[string]api.MountConfig{
				"/workspace/data": {Type: api.MountTypeHostFS, HostPath: "/Users/alice/secret/project"},
				"/workspace/tmp":  {Type: api.MountTypeMemory},
			},
		},
	}

	mounts := VFSMountsFromConfig(config, observe.PathModePrefix)
	require.Len(t, mounts, 2)
	assert.Equal(t, "/workspace/data", mounts[0].Mount)
	assert.Equal(t, "/workspace/tmp", mounts[1].Mount)
	assert.Equal(t, api.MountTypeHostFS, mounts[0].ProviderType)
	assert.Equal(t, api.MountTypeMemory, mounts[1].ProviderType)
	assert.Equal(t, VFSHostSideUnknown, mounts[0].HostSide)
	assert.Equal(t, "/Users/alice/...", mounts[0].HostPath)

	full := VFSMountsFromConfig(config, observe.PathModeFull)
	require.Len(t, full, 2)
	assert.Equal(t, "/Users/alice/secret/project", full[0].HostPath)

	assert.Empty(t, VFSMountsFromConfig(nil, observe.PathModePrefix))
}
