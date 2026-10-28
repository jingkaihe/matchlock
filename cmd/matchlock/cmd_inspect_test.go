package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	guestfused "github.com/jingkaihe/matchlock/internal/guestruntime/fused"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/internal/testutil"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/lifecycle"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

const inspectTestVMID = "vm-probe"

// newInspectProbeFixture builds a fixture VM state directory. It returns the
// manager, the VM state and the lifecycle record; nothing is registered in the
// state database, so the probe surfaces are exercised without a VM.
func newInspectProbeFixture(t *testing.T, config *api.Config) (*state.Manager, state.VMState, *lifecycle.Record) {
	t.Helper()
	mgr := state.NewManagerWithDir(testutil.ShortTempDir(t))
	require.NoError(t, os.MkdirAll(mgr.Dir(inspectTestVMID), 0o755))

	vmState := state.VMState{ID: inspectTestVMID, Status: "running"}
	if config != nil {
		data, err := json.Marshal(config)
		require.NoError(t, err)
		vmState.Config = data
	}
	rec := &lifecycle.Record{
		VMID:  inspectTestVMID,
		Phase: lifecycle.PhaseRunning,
		Resources: lifecycle.Resources{
			StateDir:  mgr.Dir(inspectTestVMID),
			VsockPath: filepath.Join(mgr.Dir(inspectTestVMID), sandbox.VFSVsockSocketName),
		},
	}
	return mgr, vmState, rec
}

func writeInspectHostStatus(t *testing.T, mgr *state.Manager, status sandbox.VFSHostStatus) {
	t.Helper()
	path := filepath.Join(mgr.Dir(inspectTestVMID), sandbox.VFSHostStatusDir, sandbox.VFSHostStatusFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	data, err := json.Marshal(status)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func inspectTestConfig(mounts map[string]api.MountConfig) *api.Config {
	return &api.Config{
		VFS: &api.VFSConfig{
			Workspace: "/workspace",
			Mounts:    mounts,
		},
	}
}

func startInspectVFSListener(t *testing.T, mgr *state.Manager, mounts map[string]vfs.Provider) string {
	t.Helper()
	socketPath := sandbox.VFSProbeSocketPath(mgr.Dir(inspectTestVMID))
	testutil.RequireSockPathFits(t, socketPath)
	server := vfs.NewVFSServer(vfs.NewMountRouter(mounts))
	stop, err := server.ServeUDSBackground(socketPath)
	require.NoError(t, err)
	t.Cleanup(stop)
	return socketPath
}

func guestStatusJSON(t *testing.T, mount, stateValue string) []byte {
	t.Helper()
	data, err := json.Marshal(guestfused.FusedStatusRecord{
		Mount:     mount,
		State:     stateValue,
		Since:     "2026-10-28T00:00:00Z",
		LastError: "EOF",
		LastOp:    "getattr",
		Requests:  7,
	})
	require.NoError(t, err)
	return data
}

func TestInspectProbeMountsFlagRegistered(t *testing.T) {
	flag := inspectCmd.Flags().Lookup("probe-mounts")
	require.NotNil(t, flag, "inspect must expose --probe-mounts")
	assert.Equal(t, "false", flag.DefValue, "--probe-mounts must default to off")
	assert.Contains(t, flag.Usage, "read-only")
}

// TestInspectWithoutProbeMountsKeepsTodaysShape locks the "no flag means
// byte-identical output" contract: the document has exactly the pre-probe keys.
func TestInspectWithoutProbeMountsKeepsTodaysShape(t *testing.T) {
	out := inspectOutput{
		VM: state.VMState{ID: "vm-1", Status: "running", Image: "alpine:latest"},
		Lifecycle: lifecycle.Record{
			VMID:  "vm-1",
			Phase: lifecycle.PhaseRunning,
		},
		History: []lifecycle.Record{},
	}

	got, err := renderInspectOutput(out, nil)
	require.NoError(t, err)
	baseline, err := json.MarshalIndent(out, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(baseline), string(got), "without --probe-mounts the output must be byte-identical")

	var decoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(got, &decoded))
	keys := make([]string, 0, len(decoded))
	for key := range decoded {
		keys = append(keys, key)
	}
	assert.ElementsMatch(t, []string{"vm", "lifecycle", "history"}, keys)
	assert.NotContains(t, string(got), "\"probe\"")
}

func TestInspectProbeMountsLiveProbeReportsHostSideAndGuestSession(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data":  {Type: api.MountTypeMemory},
		"/workspace/other": {Type: api.MountTypeMemory},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)
	startInspectVFSListener(t, mgr, map[string]vfs.Provider{
		"/workspace/data":  vfs.NewMemoryProvider(),
		"/workspace/other": vfs.NewMemoryProvider(),
	})
	writeInspectHostStatus(t, mgr, sandbox.VFSHostStatus{
		VMID:   inspectTestVMID,
		Mounts: sandbox.VFSMountsFromConfig(config, observe.PathModePrefix),
	})

	opts := defaultInspectProbeOptions()
	opts.guestStatusTimeout = 2 * time.Second
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		return &api.ExecResult{ExitCode: 0, Stdout: guestStatusJSON(t, "/workspace/data", guestfused.FusedStatusStateOK)}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)

	assert.Equal(t, inspectProbeSourceFile, report.HostStatusSource)
	require.Len(t, report.Mounts, 2)
	for _, mount := range report.Mounts {
		assert.Equal(t, sandbox.VFSHostSideOK, mount.HostSide, "mount %s must report a healthy host side", mount.Mount)
		assert.Equal(t, inspectProbeLive, mount.Probe, "mount %s must use a live probe", mount.Mount)
		assert.Equal(t, inspectGuestSessionOK, mount.GuestSession)
		assert.Equal(t, inspectGuestSourceStatusFile, mount.GuestSource)
		assert.Empty(t, mount.ErrKind)
	}
	assert.Equal(t, "/workspace/data", report.Mounts[0].Mount)

	var summary strings.Builder
	writeInspectProbeSummary(&summary, report)
	assert.Contains(t, summary.String(), "mount /workspace/data: host_side=ok probe=live guest_session=ok")
	assert.Contains(t, summary.String(), "mount /workspace/other: host_side=ok probe=live")
}

func TestInspectProbeMountsConfigFallbackWithoutHostStatus(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeHostFS, HostPath: "/Users/alice/secret/project"},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)
	startInspectVFSListener(t, mgr, map[string]vfs.Provider{
		"/workspace/data": vfs.NewMemoryProvider(),
	})

	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		return &api.ExecResult{ExitCode: 0, Stdout: guestStatusJSON(t, "/workspace/data", guestfused.FusedStatusStateOK)}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	assert.Equal(t, inspectProbeSourceConfig, report.HostStatusSource)
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, sandbox.VFSHostSideOK, report.Mounts[0].HostSide)
	assert.Equal(t, inspectProbeLive, report.Mounts[0].Probe)
	// Host paths stay redacted in the default mode even when derived from config.
	assert.Equal(t, "/Users/alice/...", report.Mounts[0].HostPath)
	assert.NotContains(t, report.Mounts[0].HostPath, "secret")
}

func TestInspectProbeMountsPersistedFallbackWithoutDialableListener(t *testing.T) {
	hostRoot := t.TempDir()
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeHostFS, HostPath: hostRoot},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)

	// Produce the snapshot through the REAL sandbox path: the host-side probe is
	// what makes host_side=ok reach the persisted document on backends without a
	// dialable UDS listener. A hand-built fixture hid the defect where the
	// document could only ever say "unknown".
	producer := sandbox.NewVFSStatusSandbox(
		inspectTestVMID,
		config,
		vfs.NewMountRouter(map[string]vfs.Provider{
			"/workspace/data": vfs.NewRealFSProvider(hostRoot),
		}),
		mgr,
		"",
		observe.PathModePrefix,
	)
	probed, err := producer.ProbeVFSMounts(context.Background())
	require.NoError(t, err)
	require.Len(t, probed.Mounts, 1)
	require.Equal(t, sandbox.VFSHostSideOK, probed.Mounts[0].HostSide,
		"the real probe must report a served mount as ok, got %+v", probed.Mounts[0])

	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		return &api.ExecResult{ExitCode: 1, Stderr: []byte("cat: No such file or directory\n")}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, inspectProbePersisted, report.Mounts[0].Probe)
	assert.NotEqual(t, sandbox.VFSHostSideUnknown, report.Mounts[0].HostSide,
		"a mount the host can serve must never be reported as unknown")
	assert.Equal(t, sandbox.VFSHostSideOK, report.Mounts[0].HostSide, "the persisted snapshot must be reported as persisted state")
	assert.Equal(t, inspectGuestSessionUnknown, report.Mounts[0].GuestSession)
	assert.Equal(t, inspectGuestSourceMissing, report.Mounts[0].GuestSource)
}

// TestInspectProbeMountsGuestSessionFallsBackToDaemonRoot is the regression test
// for the tester-reported shape `--workspace /tmp/ws -v /tmp/host:sub:host_fs`:
// in the default single-daemon layout the guest writes one status document for
// the workspace root, so inspect must fall back to that document instead of
// reporting missing_status_file for a perfectly healthy mount.
func TestInspectProbeMountsGuestSessionFallsBackToDaemonRoot(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/sub": {Type: api.MountTypeHostFS, HostPath: "/Users/alice/secret/project"},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)

	workspaceStatusPath := guestfused.FusedStatusPath("/workspace")
	subStatusPath := guestfused.FusedStatusPath("/workspace/sub")
	require.NotEqual(t, workspaceStatusPath, subStatusPath)

	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		switch {
		case strings.Contains(command, workspaceStatusPath):
			return &api.ExecResult{ExitCode: 0, Stdout: guestStatusJSON(t, "/workspace", guestfused.FusedStatusStateOK)}, nil
		case strings.Contains(command, subStatusPath):
			return &api.ExecResult{ExitCode: 1, Stderr: []byte("cat: No such file or directory\n")}, nil
		default:
			return &api.ExecResult{ExitCode: 1}, nil
		}
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	mount := report.Mounts[0]
	assert.Equal(t, "/workspace/sub", mount.Mount)
	assert.Equal(t, inspectGuestSessionOK, mount.GuestSession,
		"a healthy mount beneath the workspace must report ok via its daemon document")
	assert.Equal(t, inspectGuestSourceStatusFile, mount.GuestSource)
	assert.Equal(t, "/workspace", mount.GuestStatusMount,
		"the report must name the daemon document it actually read")
	assert.NotEmpty(t, mount.GuestDetail, "a daemon-level answer must say so")
	assert.Contains(t, mount.GuestDetail, "/workspace")

	var summary strings.Builder
	writeInspectProbeSummary(&summary, report)
	assert.Contains(t, summary.String(), "guest_session=ok")
	assert.Contains(t, summary.String(), "guest_status_mount=/workspace")
}

// TestInspectProbeMountsDaemonRootReportsLost covers the lost variant of the
// daemon-level fallback: one shared daemon session means every mount beneath the
// root is lost, and the report must say which document answered.
func TestInspectProbeMountsDaemonRootReportsLost(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/sub": {Type: api.MountTypeHostFS, HostPath: "/Users/alice/secret/project"},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)

	workspaceStatusPath := guestfused.FusedStatusPath("/workspace")
	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		if strings.Contains(command, workspaceStatusPath) {
			return &api.ExecResult{ExitCode: 0, Stdout: guestStatusJSON(t, "/workspace", guestfused.FusedStatusStateLost)}, nil
		}
		return &api.ExecResult{ExitCode: 1, Stderr: []byte("cat: No such file or directory\n")}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	mount := report.Mounts[0]
	assert.Equal(t, inspectGuestSessionLost, mount.GuestSession)
	assert.Equal(t, inspectGuestSourceStatusFile, mount.GuestSource)
	assert.Equal(t, "/workspace", mount.GuestStatusMount)
	assert.Equal(t, "EOF", mount.GuestLastErr)
	assert.Equal(t, "getattr", mount.GuestLastOp)
}

// TestInspectProbeMountsOldSnapshotDerivesDaemonRootFromConfig proves an older
// snapshot that predates the recorded daemon roots still gets the fallback: the
// CLI derives the owning root from the VM config instead of trusting the empty
// field.
func TestInspectProbeMountsOldSnapshotDerivesDaemonRootFromConfig(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/sub": {Type: api.MountTypeHostFS, HostPath: "/Users/alice/secret/project"},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)
	// A snapshot written before daemon roots existed: no FUSEDaemonRoots and no
	// per-mount DaemonRoot.
	writeInspectHostStatus(t, mgr, sandbox.VFSHostStatus{
		VMID: inspectTestVMID,
		Mounts: []sandbox.VFSMountStatus{{
			Mount:    "/workspace/sub",
			HostSide: sandbox.VFSHostSideUnknown,
		}},
	})

	workspaceStatusPath := guestfused.FusedStatusPath("/workspace")
	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		if strings.Contains(command, workspaceStatusPath) {
			return &api.ExecResult{ExitCode: 0, Stdout: guestStatusJSON(t, "/workspace", guestfused.FusedStatusStateOK)}, nil
		}
		return &api.ExecResult{ExitCode: 1, Stderr: []byte("cat: No such file or directory\n")}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, inspectGuestSessionOK, report.Mounts[0].GuestSession)
	assert.Equal(t, "/workspace", report.Mounts[0].GuestStatusMount)
}

func TestInspectProbeMountsLiveProbeErrorIsReported(t *testing.T) {
	config := inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeMemory},
	})
	mgr, vmState, rec := newInspectProbeFixture(t, config)
	// The listener serves a different mount, so /workspace/data is ENOENT.
	startInspectVFSListener(t, mgr, map[string]vfs.Provider{
		"/elsewhere": vfs.NewMemoryProvider(),
	})
	writeInspectHostStatus(t, mgr, sandbox.VFSHostStatus{
		VMID:   inspectTestVMID,
		Mounts: sandbox.VFSMountsFromConfig(config, observe.PathModePrefix),
	})

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, defaultInspectProbeOptions())
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, inspectProbeLive, report.Mounts[0].Probe)
	assert.Equal(t, sandbox.VFSHostSideError, report.Mounts[0].HostSide)
	assert.NotZero(t, report.Mounts[0].Errno)
	assert.NotEmpty(t, report.Mounts[0].ErrOrig)
}

func TestInspectProbeMountsReportsGuestSessionLost(t *testing.T) {
	// Use the real exec relay path: a stub relay server answers the `cat` the
	// probe issues, proving the guest status document is read over the relay.
	mgr, vmState, rec := newInspectProbeFixture(t, inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeMemory},
	}))
	execSocketPath := mgr.ExecSocketPath(inspectTestVMID)
	testutil.RequireSockPathFits(t, execSocketPath)
	expectedStatusPath := guestfused.FusedStatusPath("/workspace/data")
	startInspectStubRelay(t, execSocketPath, func(command string) (int, []byte, []byte) {
		return 0, guestStatusJSON(t, "/workspace/data", guestfused.FusedStatusStateLost), nil
	}, func(t *testing.T, command string) {
		assert.Contains(t, command, expectedStatusPath)
		assert.True(t, strings.HasPrefix(command, "cat "))
	})

	opts := defaultInspectProbeOptions()
	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	mount := report.Mounts[0]
	assert.Equal(t, inspectGuestSessionLost, mount.GuestSession)
	assert.Equal(t, inspectGuestSourceStatusFile, mount.GuestSource)
	assert.Equal(t, "EOF", mount.GuestLastErr)
	assert.Equal(t, "getattr", mount.GuestLastOp)
	assert.Equal(t, uint64(7), mount.GuestRequests)
	assert.NotEmpty(t, mount.GuestSince)
}

func TestInspectProbeMountsGuestSessionMissingIsUnknown(t *testing.T) {
	mgr, vmState, rec := newInspectProbeFixture(t, inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeMemory},
	}))
	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		return &api.ExecResult{ExitCode: 1, Stderr: []byte("cat: No such file or directory\n")}, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, inspectGuestSessionUnknown, report.Mounts[0].GuestSession)
	assert.Equal(t, inspectGuestSourceMissing, report.Mounts[0].GuestSource)
	assert.NotEmpty(t, report.Mounts[0].GuestDetail)
}

func TestInspectProbeMountsGuestSessionTimeoutIsBoundedAndUnknown(t *testing.T) {
	mgr, vmState, rec := newInspectProbeFixture(t, inspectTestConfig(map[string]api.MountConfig{
		"/workspace/one": {Type: api.MountTypeMemory},
		"/workspace/two": {Type: api.MountTypeMemory},
	}))

	timeout := 120 * time.Millisecond
	opts := defaultInspectProbeOptions()
	opts.guestStatusTimeout = timeout
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	start := time.Now()
	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 2*time.Second, "a hanging exec relay must not hang inspect")
	require.Len(t, report.Mounts, 2)
	for _, mount := range report.Mounts {
		assert.Equal(t, inspectGuestSessionUnknown, mount.GuestSession)
		assert.Equal(t, inspectGuestSourceTimeout, mount.GuestSource)
		assert.NotEmpty(t, mount.GuestDetail)
	}
}

func TestInspectProbeMountsGuestSessionNotRunningIsUnknown(t *testing.T) {
	mgr, vmState, rec := newInspectProbeFixture(t, inspectTestConfig(map[string]api.MountConfig{
		"/workspace/data": {Type: api.MountTypeMemory},
	}))
	vmState.Status = "stopped"
	opts := defaultInspectProbeOptions()
	opts.execGuest = func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error) {
		t.Fatal("a stopped VM must not dial the exec relay")
		return nil, nil
	}

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, opts)
	require.Len(t, report.Mounts, 1)
	assert.Equal(t, inspectGuestSessionUnknown, report.Mounts[0].GuestSession)
	assert.Equal(t, inspectGuestSourceNoVM, report.Mounts[0].GuestSource)
}

func TestInspectProbeMountsOutputShapeAndRedaction(t *testing.T) {
	mgr, vmState, rec := newInspectProbeFixture(t, nil)
	writeInspectHostStatus(t, mgr, sandbox.VFSHostStatus{
		VMID: inspectTestVMID,
		Mounts: []sandbox.VFSMountStatus{{
			Mount:        "/workspace/data",
			ProviderType: api.MountTypeHostFS,
			HostPath:     "/Users/alice/secret/project",
			HostSide:     sandbox.VFSHostSideUnknown,
		}},
	})

	report := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModePrefix, defaultInspectProbeOptions())
	out := inspectOutput{VM: vmState, Lifecycle: *rec, History: []lifecycle.Record{}}
	data, err := renderInspectOutput(out, &report)
	require.NoError(t, err)

	var decoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Contains(t, decoded, "probe")
	assert.Contains(t, decoded, "vm")
	assert.Contains(t, decoded, "lifecycle")
	assert.Contains(t, decoded, "history")

	var probe inspectProbeOutput
	require.NoError(t, json.Unmarshal(decoded["probe"], &probe))
	assert.Equal(t, inspectProbeSourceFile, probe.HostStatusSource)
	assert.NotContains(t, probe.HostStatusPath, "vfs/host-status.json", "prefix mode must redact the host status path")
	assert.Equal(t, guestfused.FusedStatusDir(), probe.GuestStatusDir, "guest status paths are not host paths, so they stay complete")
	require.Len(t, probe.Mounts, 1)
	assert.Equal(t, "/workspace/data", probe.Mounts[0].Mount)
	assert.Equal(t, inspectGuestSessionUnknown, probe.Mounts[0].GuestSession)

	full := buildInspectProbe(context.Background(), mgr, vmState, rec, observe.PathModeFull, defaultInspectProbeOptions())
	assert.Contains(t, full.HostStatusPath, "vfs/host-status.json")
	assert.Equal(t, "/Users/alice/secret/project", full.Mounts[0].HostPath)
	assert.Contains(t, full.StateDir, mgr.Dir(inspectTestVMID))
}

func TestInspectProbeMountsNilManagerIsSafe(t *testing.T) {
	report := buildInspectProbe(context.Background(), nil, state.VMState{ID: inspectTestVMID}, nil, observe.PathModePrefix, defaultInspectProbeOptions())
	assert.Equal(t, inspectProbeSourceNone, report.HostStatusSource)
	assert.Empty(t, report.Mounts)
}

func TestResolveInspectProbeSocketPrefersLifecyclePath(t *testing.T) {
	mgr, _, rec := newInspectProbeFixture(t, nil)
	// The socket lives next to the recorded vsock path, not in the state dir
	// the probe would otherwise guess.
	relocated := testutil.ShortTempDir(t)
	rec.Resources.VsockPath = filepath.Join(relocated, "recorded-vsock.sock")
	socketPath := sandbox.VFSPortSocketPath(rec.Resources.VsockPath)
	testutil.RequireSockPathFits(t, socketPath)
	server := vfs.NewVFSServer(vfs.NewMountRouter(map[string]vfs.Provider{"/workspace/data": vfs.NewMemoryProvider()}))
	stop, err := server.ServeUDSBackground(socketPath)
	require.NoError(t, err)
	t.Cleanup(stop)

	assert.Equal(t, socketPath, resolveInspectProbeSocket(mgr.Dir(inspectTestVMID), rec))
	assert.Empty(t, resolveInspectProbeSocket(mgr.Dir(inspectTestVMID), &lifecycle.Record{}))
}

// startInspectStubRelay serves the exec relay wire protocol (5-byte header
// followed by a JSON payload) on socketPath. assertCommand, when non-nil, is
// called with every received command.
func startInspectStubRelay(t *testing.T, socketPath string, respond func(command string) (int, []byte, []byte), assertCommand func(*testing.T, string)) {
	t.Helper()
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer conn.Close()
				header := make([]byte, 5)
				if _, readErr := io.ReadFull(conn, header); readErr != nil {
					return
				}
				payload := make([]byte, binary.BigEndian.Uint32(header[1:]))
				if _, readErr := io.ReadFull(conn, payload); readErr != nil {
					return
				}
				var req struct {
					Command string `json:"command"`
				}
				if decodeErr := json.Unmarshal(payload, &req); decodeErr != nil {
					return
				}
				if assertCommand != nil {
					assertCommand(t, req.Command)
				}
				exitCode, stdout, stderr := respond(req.Command)
				result, _ := json.Marshal(map[string]any{
					"exit_code": exitCode,
					"stdout":    stdout,
					"stderr":    stderr,
				})
				reply := make([]byte, 5)
				reply[0] = 2 // relayMsgExecResult
				binary.BigEndian.PutUint32(reply[1:], uint32(len(result)))
				if _, writeErr := conn.Write(reply); writeErr != nil {
					return
				}
				_, _ = conn.Write(result)
			}()
		}
	}()
}
