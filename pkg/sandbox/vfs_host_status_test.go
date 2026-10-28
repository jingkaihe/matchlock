package sandbox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

type vfsHostStatusFixture struct {
	sandbox    *Sandbox
	server     *vfs.VFSServer
	stateDir   string
	hostRoot   string
	missingDir string
}

// newVFSHostStatusFixture builds a minimal sandbox with a memory mount, a
// healthy host_fs mount and a host_fs mount whose root does not exist. It never
// creates a VM, so the status surfaces can be exercised directly.
func newVFSHostStatusFixture(t *testing.T, mode observe.PathMode) *vfsHostStatusFixture {
	t.Helper()
	baseDir := t.TempDir()
	mgr := state.NewManagerWithDir(baseDir)

	hostRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostRoot, "file.txt"), []byte("x"), 0o644))
	missingDir := filepath.Join(t.TempDir(), "missing")

	router := vfs.NewMountRouter(map[string]vfs.Provider{
		"/guest/mem":  vfs.NewMemoryProvider(),
		"/guest/host": vfs.NewRealFSProvider(hostRoot),
		"/guest/bad":  vfs.NewRealFSProvider(missingDir),
	})
	server := vfs.NewVFSServer(router)

	config := &api.Config{
		ID: "vm-status-test",
		VFS: &api.VFSConfig{Mounts: map[string]api.MountConfig{
			"/guest/mem":  {Type: api.MountTypeMemory},
			"/guest/host": {Type: api.MountTypeHostFS, HostPath: hostRoot},
			"/guest/bad":  {Type: api.MountTypeHostFS, HostPath: missingDir},
		}},
	}
	sb := &Sandbox{
		id:          "vm-status-test",
		config:      config,
		vfsServer:   server,
		stateMgr:    mgr,
		logPaths:    mode,
		vfsListener: "vsock:3:5001",
	}
	return &vfsHostStatusFixture{
		sandbox:    sb,
		server:     server,
		stateDir:   mgr.Dir("vm-status-test"),
		hostRoot:   hostRoot,
		missingDir: missingDir,
	}
}

func (f *vfsHostStatusFixture) statusPath() string {
	return filepath.Join(f.stateDir, "vfs", "host-status.json")
}

// TestVFSStatusPersistsEveryConfiguredMountWithHostSide is acceptance criteria 2
// and 3: the snapshot is serialized to <vm dir>/vfs/host-status.json and lists
// every configured mount with a host_side field.
func TestVFSStatusPersistsEveryConfiguredMountWithHostSide(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)

	status := fixture.sandbox.VFSStatus()
	assert.Equal(t, "vm-status-test", status.VMID)
	assert.Equal(t, "vsock:3:5001", status.Listener)
	assert.NotEmpty(t, status.GeneratedAt)
	assert.Greater(t, status.Resources.NOFILELimit, uint64(0))

	raw, err := os.ReadFile(fixture.statusPath())
	require.NoError(t, err)

	// Decode into a generic document so a missing documented key is caught even
	// if the Go struct gained it.
	var document map[string]any
	require.NoError(t, json.Unmarshal(raw, &document))
	assert.Equal(t, "vm-status-test", document["vm_id"])
	assert.Equal(t, "vsock:3:5001", document["listener"])

	mounts, ok := document["mounts"].([]any)
	require.True(t, ok, "document must carry a mounts array")
	require.Len(t, mounts, 3)

	seen := make(map[string]map[string]any, len(mounts))
	for _, entry := range mounts {
		mount, ok := entry.(map[string]any)
		require.True(t, ok)
		guestPath, _ := mount["mount"].(string)
		require.NotEmpty(t, guestPath)
		_, hasHostSide := mount["host_side"]
		assert.True(t, hasHostSide, "mount %s must carry host_side", guestPath)
		assert.Equal(t, VFSHostSideUnknown, mount["host_side"])
		seen[guestPath] = mount
	}
	assert.Contains(t, seen, "/guest/mem")
	assert.Contains(t, seen, "/guest/host")
	assert.Contains(t, seen, "/guest/bad")

	// Host paths are redacted in the default prefix mode; guest paths stay
	// complete so the CLI can match them against the VM configuration.
	hostEntry := seen["/guest/host"]
	assert.Equal(t, "host_fs", hostEntry["provider_type"])
	assert.NotEqual(t, fixture.hostRoot, hostEntry["host_path"])
	assert.NotContains(t, hostEntry["host_path"], filepath.Join("matchlock", "nope"))

	fullFixture := newVFSHostStatusFixture(t, observe.PathModeFull)
	fullStatus := fullFixture.sandbox.VFSStatus()
	for _, mount := range fullStatus.Mounts {
		if mount.Mount == "/guest/host" {
			assert.Equal(t, fullFixture.hostRoot, mount.HostPath,
				"--log-paths=full keeps the complete host path")
		}
	}
}

// TestProbeVFSMountsPersistsPerMountResults is acceptance criteria 1 and 2: a
// probe result (including a failing mount's err_kind/err_original) is
// serialized for every configured mount.
func TestProbeVFSMountsPersistsPerMountResults(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)

	status, err := fixture.sandbox.ProbeVFSMounts(context.Background())
	require.NoError(t, err)

	byMount := make(map[string]VFSMountStatus, len(status.Mounts))
	for _, mount := range status.Mounts {
		byMount[mount.Mount] = mount
	}
	require.Len(t, byMount, 3)

	for _, guestPath := range []string{"/guest/mem", "/guest/host"} {
		mount := byMount[guestPath]
		assert.True(t, mount.Probed)
		assert.Equal(t, VFSHostSideOK, mount.HostSide, "mount %s: %+v", guestPath, mount)
		assert.Empty(t, mount.ErrKind)
		assert.Empty(t, mount.ErrOriginal)
	}

	bad := byMount["/guest/bad"]
	assert.True(t, bad.Probed)
	assert.Equal(t, VFSHostSideError, bad.HostSide)
	assert.NotZero(t, bad.Errno)
	assert.NotEmpty(t, bad.ErrKind)
	assert.NotEmpty(t, bad.ErrOriginal)
	assert.Contains(t, bad.ErrOriginal, fixture.missingDir)

	raw, err := os.ReadFile(fixture.statusPath())
	require.NoError(t, err)
	var persisted VFSHostStatus
	require.NoError(t, json.Unmarshal(raw, &persisted))
	require.Len(t, persisted.Mounts, 3)
	persistedByMount := make(map[string]VFSMountStatus, len(persisted.Mounts))
	for _, mount := range persisted.Mounts {
		persistedByMount[mount.Mount] = mount
	}
	assert.Equal(t, VFSHostSideOK, persistedByMount["/guest/mem"].HostSide)
	assert.Equal(t, VFSHostSideOK, persistedByMount["/guest/host"].HostSide)
	assert.Equal(t, VFSHostSideError, persistedByMount["/guest/bad"].HostSide)
	assert.NotEmpty(t, persistedByMount["/guest/bad"].ErrKind)
	assert.NotEmpty(t, persistedByMount["/guest/bad"].ErrOriginal)
	assert.GreaterOrEqual(t, persisted.Counters.Requests, uint64(3),
		"probes are counted as normal dispatches")
}

// TestVFSStatusWriteIsAtomic proves the document is replaced with temp+rename:
// during the rename the target still holds the previous complete document and
// the temporary file holds the new one.
func TestVFSStatusWriteIsAtomic(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)
	target := fixture.statusPath()

	previous := VFSHostStatus{VMID: "previous-document"}
	require.NoError(t, writeVFSHostStatusFile(target, previous))
	next := VFSHostStatus{VMID: "next-document"}

	originalRename := vfsHostStatusRename
	defer func() { vfsHostStatusRename = originalRename }()

	renameObserved := false
	vfsHostStatusRename = func(oldPath, newPath string) error {
		renameObserved = true
		assert.Equal(t, target, newPath)

		current, err := os.ReadFile(newPath)
		require.NoError(t, err)
		var currentDoc VFSHostStatus
		require.NoError(t, json.Unmarshal(current, &currentDoc))
		assert.Equal(t, "previous-document", currentDoc.VMID,
			"the target must not be partially written before the rename")

		staged, err := os.ReadFile(oldPath)
		require.NoError(t, err)
		var stagedDoc VFSHostStatus
		require.NoError(t, json.Unmarshal(staged, &stagedDoc))
		assert.Equal(t, "next-document", stagedDoc.VMID,
			"the new document must be fully staged before the rename")

		return originalRename(oldPath, newPath)
	}

	require.NoError(t, writeVFSHostStatusFile(target, next))
	require.True(t, renameObserved)

	raw, err := os.ReadFile(target)
	require.NoError(t, err)
	var finalDoc VFSHostStatus
	require.NoError(t, json.Unmarshal(raw, &finalDoc))
	assert.Equal(t, "next-document", finalDoc.VMID)

	matches, err := filepath.Glob(filepath.Join(filepath.Dir(target), ".host-status-*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, matches, "temporary files must not be left behind")
}

// TestFailedRenameKeepsPreviousDocument proves a failed atomic replacement
// leaves the previous complete document intact and removes the staged file.
func TestFailedRenameKeepsPreviousDocument(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)
	target := fixture.statusPath()

	previous := VFSHostStatus{VMID: "previous-document"}
	require.NoError(t, writeVFSHostStatusFile(target, previous))

	originalRename := vfsHostStatusRename
	defer func() { vfsHostStatusRename = originalRename }()
	sentinel := errors.New("rename refused")
	vfsHostStatusRename = func(oldPath, newPath string) error {
		return sentinel
	}

	err := writeVFSHostStatusFile(target, VFSHostStatus{VMID: "next-document"})
	require.ErrorIs(t, err, sentinel)

	raw, err := os.ReadFile(target)
	require.NoError(t, err)
	var kept VFSHostStatus
	require.NoError(t, json.Unmarshal(raw, &kept))
	assert.Equal(t, "previous-document", kept.VMID, "the previous document must stay valid")

	matches, err := filepath.Glob(filepath.Join(filepath.Dir(target), ".host-status-*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, matches)
}

// TestUnwritableStatusPathNeverFailsTheCaller is acceptance criterion 2's second
// half: an unwritable write path is swallowed while the returned snapshot stays
// valid JSON.
func TestUnwritableStatusPathNeverFailsTheCaller(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)

	// Replace the status directory with a regular file so even a root-run test
	// gets ENOTDIR instead of EACCES.
	statusDir := filepath.Join(fixture.stateDir, "vfs")
	require.NoError(t, os.MkdirAll(statusDir, 0o755))
	require.NoError(t, os.RemoveAll(statusDir))
	require.NoError(t, os.WriteFile(statusDir, []byte("not a directory"), 0o644))

	status := fixture.sandbox.VFSStatus()
	assert.Len(t, status.Mounts, 3, "the in-memory snapshot is unaffected by a write failure")
	encoded, err := json.Marshal(status)
	require.NoError(t, err)
	var roundTripped map[string]any
	require.NoError(t, json.Unmarshal(encoded, &roundTripped))

	// The internal write reports the failure; the public surfaces do not.
	require.Error(t, fixture.sandbox.persistVFSHostStatus(status))

	probed, err := fixture.sandbox.ProbeVFSMounts(context.Background())
	require.NoError(t, err, "a write failure must not surface through ProbeVFSMounts")
	assert.Len(t, probed.Mounts, 3)
}

// TestVFSHostStatusRefreshesOnSessionTransitions wires the sandbox observer to
// a real VFS connection: the persisted document reports the open session and
// then its closed/lost transition, which is the mount state the CLI needs.
func TestVFSHostStatusRefreshesOnSessionTransitions(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)
	fixture.server.SetSessionObserver(fixture.sandbox.onVFSSessionChange)

	client, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.server.HandleConnection(serverConn)
	}()

	writeHostStatusRequest(t, client, vfs.VFSRequest{Op: vfs.OpGetattr, Path: "/guest/mem"})
	require.Equal(t, int32(0), readHostStatusResponse(t, client).Err)

	openDoc := readHostStatusDocument(t, fixture.statusPath())
	mem := mountStatusByPath(t, openDoc, "/guest/mem")
	require.Equal(t, vfs.SessionStateOpen, mem.SessionState)
	assert.NotEmpty(t, mem.Session)

	require.NoError(t, client.Close())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("VFS session handler did not finish")
	}

	closedDoc := readHostStatusDocument(t, fixture.statusPath())
	mem = mountStatusByPath(t, closedDoc, "/guest/mem")
	assert.Equal(t, vfs.SessionStateClosed, mem.SessionState)
	assert.GreaterOrEqual(t, mem.Requests, uint64(1),
		"the close transition must capture the session request count")
	assert.GreaterOrEqual(t, closedDoc.Counters.SessionsLost, uint64(1))
	require.NotEmpty(t, closedDoc.Sessions)
	assert.Equal(t, vfs.SessionStateClosed, closedDoc.Sessions[0].State)

	// The session transition schedules the background host-side probe; wait for
	// it and assert the persisted document reports a REAL host side (this is the
	// regression coverage for the document that only ever reported unknown).
	require.Eventually(t, fixture.sandbox.vfsProbe.idle, 10*time.Second, 10*time.Millisecond,
		"the background host probe must finish")
	probedDoc := readHostStatusDocument(t, fixture.statusPath())
	for _, guestPath := range []string{"/guest/mem", "/guest/host"} {
		mount := mountStatusByPath(t, probedDoc, guestPath)
		assert.True(t, mount.Probed, "mount %s must be probed by the sandbox path", guestPath)
		assert.Equal(t, VFSHostSideOK, mount.HostSide,
			"a served mount must never serialize host_side=unknown, got %+v", mount)
	}
	bad := mountStatusByPath(t, probedDoc, "/guest/bad")
	assert.True(t, bad.Probed)
	assert.Equal(t, VFSHostSideError, bad.HostSide)
	assert.NotEmpty(t, bad.ErrKind)
}

// TestVFSHostStatusRecordsFUSEDaemonRoots covers the mount beneath the
// workspace shape: the guest starts ONE daemon at the workspace in the default
// layout, so the document must record that root as the mount's daemon root.
// The inspect CLI needs it to find the daemon-level guest status document.
func TestVFSHostStatusRecordsFUSEDaemonRoots(t *testing.T) {
	hostRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostRoot, "file.txt"), []byte("x"), 0o644))

	config := &api.Config{
		ID: "vm-daemon-root",
		VFS: &api.VFSConfig{
			Workspace: "/workspace",
			Mounts: map[string]api.MountConfig{
				"/workspace/sub": {Type: api.MountTypeHostFS, HostPath: hostRoot},
			},
		},
	}
	mgr := state.NewManagerWithDir(t.TempDir())
	sb := NewVFSStatusSandbox(
		"vm-daemon-root",
		config,
		vfs.NewMountRouter(map[string]vfs.Provider{"/workspace/sub": vfs.NewRealFSProvider(hostRoot)}),
		mgr,
		"vsock:3:5001",
		observe.PathModePrefix,
	)

	status := sb.VFSStatus()
	require.Equal(t, []string{"/workspace"}, status.FUSEDaemonRoots)
	require.Len(t, status.Mounts, 1)
	assert.Equal(t, "/workspace", status.Mounts[0].DaemonRoot,
		"a mount beneath the workspace is served by the workspace daemon")

	raw, err := os.ReadFile(sb.VFSHostStatusPath())
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(raw, &document))
	roots, ok := document["fuse_daemon_roots"].([]any)
	require.True(t, ok, "the document must carry the daemon roots")
	assert.Equal(t, []any{"/workspace"}, roots)
	mounts := document["mounts"].([]any)
	mount := mounts[0].(map[string]any)
	assert.Equal(t, "/workspace", mount["daemon_root"])

	// Exact destinations give each destination its own daemon root.
	exactConfig := &api.Config{VFS: &api.VFSConfig{
		ExactDestinations: true,
		Workspace:         "/workspace",
		Mounts: map[string]api.MountConfig{
			"/opt/project":   {Type: api.MountTypeHostFS, HostPath: hostRoot},
			"/workspace/sub": {Type: api.MountTypeHostFS, HostPath: hostRoot},
		},
	}}
	daemonRoots := VFSDaemonRoots(exactConfig)
	require.ElementsMatch(t, []string{"/workspace", "/opt/project"}, daemonRoots)
	assert.Equal(t, "/opt/project", VFSDaemonRootForMount(daemonRoots, "/opt/project"),
		"an exact destination is served by its own daemon")
	assert.Equal(t, "/workspace", VFSDaemonRootForMount(daemonRoots, "/workspace/sub"))
	assert.Empty(t, VFSDaemonRootForMount(daemonRoots, "/elsewhere/dir"),
		"a path outside every daemon root has no owning daemon")
}

// TestVFSStatusWithoutStateManagerIsSafe keeps the diagnostic surfaces usable
// for a bare Sandbox value.
func TestVFSStatusWithoutStateManagerIsSafe(t *testing.T) {
	sb := &Sandbox{id: "vm-no-state"}
	assert.Empty(t, sb.VFSHostStatusPath())
	assert.Empty(t, sb.VFSStatus().Mounts)
	_, err := sb.ProbeVFSMounts(context.Background())
	require.NoError(t, err)
}

func readHostStatusDocument(t *testing.T, path string) VFSHostStatus {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc VFSHostStatus
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc
}

func mountStatusByPath(t *testing.T, doc VFSHostStatus, guestPath string) VFSMountStatus {
	t.Helper()
	for _, mount := range doc.Mounts {
		if mount.Mount == guestPath {
			return mount
		}
	}
	t.Fatalf("mount %s missing from document %+v", guestPath, doc.Mounts)
	return VFSMountStatus{}
}

func writeHostStatusRequest(t *testing.T, conn net.Conn, req vfs.VFSRequest) {
	t.Helper()
	payload, err := cbor.Marshal(req)
	require.NoError(t, err)
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	_, err = conn.Write(append(header[:], payload...))
	require.NoError(t, err)
}

func readHostStatusResponse(t *testing.T, conn net.Conn) vfs.VFSResponse {
	t.Helper()
	var header [4]byte
	_, err := io.ReadFull(conn, header[:])
	require.NoError(t, err)
	payload := make([]byte, binary.BigEndian.Uint32(header[:]))
	_, err = io.ReadFull(conn, payload)
	require.NoError(t, err)
	var resp vfs.VFSResponse
	require.NoError(t, cbor.Unmarshal(payload, &resp))
	return resp
}

// TestVFSHostStatusDocumentHasNoAbsoluteHostPathByDefault guards the redaction
// contract for the persisted document.
func TestVFSHostStatusDocumentHasNoAbsoluteHostPathByDefault(t *testing.T) {
	fixture := newVFSHostStatusFixture(t, observe.PathModePrefix)
	status := fixture.sandbox.VFSStatus()
	for _, mount := range status.Mounts {
		if mount.HostPath == "" {
			continue
		}
		assert.NotEqual(t, fixture.hostRoot, mount.HostPath)
		assert.False(t, strings.HasSuffix(mount.HostPath, "/"),
			"prefix mode appends ... only when it dropped components: %q", mount.HostPath)
	}
}
