//go:build acceptance

package acceptance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	guestfused "github.com/jingkaihe/matchlock/internal/guestruntime/fused"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/sdk"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVFSDropSessionObservability proves end to end that a lost VFS session is
// diagnosable without changing the failure behaviour.
//
// The VFS phase-0 instrumentation exists because a real guest lost one of two
// host_fs FUSE mounts: every operation on that mount returned EIO forever while
// the sibling mount and the host VFS server stayed healthy. Nothing logged the
// lost session, so diagnosing it required hand-written vsock probes.
//
// This test reproduces that state deterministically with the additive
// vfs_drop_session debug RPC and asserts the visibility contract:
//
//  1. the host event timeline (<vm dir>/logs/events.jsonl) records a
//     session_close with the diagnostic reason for the dropped mount;
//  2. the guest console (<vm dir>/logs/vm.log) records exactly one latched
//     session_lost with an err_kind for the same mount;
//  3. the dropped mount still returns EIO, exactly as before the change;
//  4. the guest status document for the dropped mount reports lost;
//  5. the sibling mount, `matchlock exec` and the VM stay healthy.
//
// The mounts use exact destinations so each one is served by its own guest FUSE
// daemon and therefore has its own VFS session (which is what confines a lost
// session to one mount, and what the incident VM used).
const (
	vfsDropGuestMount = "/opt/ml-vfs-drop"
	vfsKeepGuestMount = "/opt/ml-vfs-keep"
)

// vfsDropExecTimeout bounds one guest shell command. It is deliberately large:
// under the QEMU TCG fallback a single exec can take tens of seconds.
const vfsDropExecTimeout = 120 * time.Second

func TestVFSDropSessionObservability(t *testing.T) {
	t.Parallel()

	dropHost := t.TempDir()
	keepHost := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dropHost, "drop.txt"), []byte("drop-payload"), 0644), "seed dropped mount")
	require.NoError(t, os.WriteFile(filepath.Join(keepHost, "keep.txt"), []byte("keep-payload"), 0644), "seed sibling mount")

	// Register the cleanup before launching so it runs AFTER the SDK's own
	// close/remove (t.Cleanup is LIFO) and can reap a VM left behind when a
	// constrained harness cannot reconcile nftables.
	var vmID string
	t.Cleanup(func() { vfsDropFallbackRemove(t, vmID) })

	client := launchWithBuilderTimeout(t, sdk.New("alpine:latest").
		WithExactDestinations().
		MountHostDir(vfsDropGuestMount, dropHost).
		MountHostDir(vfsKeepGuestMount, keepHost), 2*time.Minute)
	vmID = client.VMID()
	require.NotEmpty(t, vmID, "sandbox launch returned no VM id")

	// Both mounts must serve before the drop; these reads also attribute the
	// host-side VFS sessions to their guest mount paths, which is what the
	// diagnostic drop targets.
	assertVFSDropReadOK(t, client, vfsDropGuestMount+"/drop.txt", "drop-payload")
	assertVFSDropReadOK(t, client, vfsKeepGuestMount+"/keep.txt", "keep-payload")

	stateMgr := state.NewManager()
	hostEventsPath := filepath.Join(stateMgr.Dir(vmID), "logs", "events.jsonl")
	// Read exactly the console the operator gets from `matchlock log`: the
	// state resolver picks QEMU's <id>-serial.log from the persisted backend.
	guestLogPath := stateMgr.ConsoleLogPath(vmID)

	// The deterministic trigger: close the host side of the dropped mount's
	// session on purpose. This is the only behavioural input of the test.
	dropCtx, dropCancel := context.WithTimeout(context.Background(), vfsDropExecTimeout)
	defer dropCancel()
	dropped, err := client.VFSDropSession(dropCtx, vfsDropGuestMount)
	require.NoError(t, err, "VFSDropSession")
	require.Equal(t, vfsDropGuestMount, dropped.Mount, "the drop must target the requested mount")
	require.Equal(t, "closed", dropped.State)
	require.Equal(t, observe.ReasonDiagnostic, dropped.CloseReason, "a diagnostic drop must record its reason")

	// (3) The broken mount keeps returning EIO exactly as before the change.
	dropRead := vfsDropExec(t, client, "cat '"+vfsDropGuestMount+"/drop.txt'")
	require.NotEqual(t, 0, dropRead.ExitCode, "a read on the dropped mount must fail (stdout: %q)", dropRead.Stdout)
	assert.Truef(t, vfsDropIsInputOutputError(dropRead.Stderr),
		"the dropped mount must return EIO, stderr: %q", strings.TrimSpace(dropRead.Stderr))

	// (5) The sibling mount, an ordinary exec and the VM stay healthy.
	assertVFSDropReadOK(t, client, vfsKeepGuestMount+"/keep.txt", "keep-payload")
	execOut, execErr, execCode := runCLIWithTimeout(t, vfsDropExecTimeout, "exec", vmID, "--", "echo", "still-alive")
	require.Equalf(t, 0, execCode, "matchlock exec must stay healthy: stdout=%s stderr=%s", execOut, execErr)
	assert.Contains(t, execOut, "still-alive")
	listOut, listErr, listCode := runCLIWithTimeout(t, 60*time.Second, "list")
	require.Equalf(t, 0, listCode, "matchlock list failed: %s", listErr)
	assert.Contains(t, listOut, vmID, "the VM must remain registered")

	// (4) The guest status document for the dropped mount reports lost, and the
	// sibling mount's document still reports ok.
	droppedStatus := vfsDropReadGuestStatus(t, client, vfsDropGuestMount)
	assert.Equal(t, guestfused.FusedStatusStateLost, droppedStatus.State, "the dropped mount status must report lost")
	assert.Equal(t, vfsDropGuestMount, droppedStatus.Mount)
	assert.NotEmpty(t, droppedStatus.LastOp, "a lost status document must name the failing operation")
	assert.NotEmpty(t, droppedStatus.LastError, "a lost status document must carry the last error")
	keepStatus := vfsDropReadGuestStatus(t, client, vfsKeepGuestMount)
	assert.Equal(t, guestfused.FusedStatusStateOK, keepStatus.State, "the sibling mount status must stay ok")

	// (1) The host timeline records the deliberate close with its mount.
	hostClose := vfsDropWaitHostSessionClose(t, hostEventsPath, vfsDropGuestMount)
	assert.Equal(t, observe.SideHost, hostClose.Side)
	assert.Equal(t, observe.ComponentVFS, hostClose.Component)
	assert.Equal(t, observe.ReasonDiagnostic, hostClose.Reason)
	assert.Truef(t, observe.ValidErrKind(hostClose.ErrKind),
		"the host close record must classify its cause, got %q", hostClose.ErrKind)
	require.NotNil(t, hostClose.Counters, "the host close record must carry the counter snapshot")
	assert.GreaterOrEqual(t, hostClose.Counters.SessionsLost, uint64(1), "the lost-session counter must reflect the drop")
	assert.GreaterOrEqual(t, hostClose.Counters.Requests, uint64(1), "the session must have served the pre-drop reads")

	// The additive diagnostic counters agree with the records.
	statsCtx, statsCancel := context.WithTimeout(context.Background(), vfsDropExecTimeout)
	defer statsCancel()
	stats, err := client.VFSStats(statsCtx)
	require.NoError(t, err, "VFSStats")
	assert.GreaterOrEqual(t, stats.SessionsLost, uint64(1), "vfs_stats must report the lost session")

	// (2) The guest emitted exactly one latched session_lost with an err_kind.
	guestLost := vfsDropWaitGuestSessionLost(t, guestLogPath)
	assert.Equal(t, observe.SideGuest, guestLost.Side)
	assert.Equal(t, observe.ComponentFused, guestLost.Component)
	assert.Truef(t, observe.ValidErrKind(guestLost.ErrKind),
		"the guest session_lost record must classify the real error, got %q", guestLost.ErrKind)
	assert.NotEmpty(t, guestLost.Op, "the guest session_lost record must name the failing operation")
	assert.NotEmpty(t, guestLost.ErrOriginal, "the guest session_lost record must carry the raw error")
	require.NotNil(t, guestLost.Counters, "the guest session_lost record must carry the counter snapshot")
	assert.Equal(t, uint64(1), guestLost.Counters.SessionsLost, "the guest loss is latched to exactly one record")

	// The host and guest records for the dropped connection must join on the
	// same session key. On a vsock transport the host derives the guest's
	// cid:port from the peer ports (Virtualization.framework) or the peer address
	// (QEMU/AF_VSOCK), and the guest resolves its real CID with
	// IOCTL_VM_SOCKETS_GET_LOCAL_CID. The Firecracker UDS transport is the
	// documented exception: its host key is the socket path while the guest reports
	// cid:port.
	require.NotEmpty(t, hostClose.Session, "the host close record must carry a session key")
	require.NotEmpty(t, guestLost.Session, "the guest session_lost record must carry a session key")
	if !strings.Contains(hostClose.Session, "/") {
		require.Equal(t, hostClose.Session, guestLost.Session,
			"host and guest records for one connection must correlate on the same cid:port key")
	} else {
		t.Logf("Firecracker UDS transport: host session key is a socket path (%q), guest key is %q",
			hostClose.Session, guestLost.Session)
	}

	// The exact-destination shape stays diagnosable: inspect reports the healthy
	// sibling as ok on both sides (its own daemon's status document).
	vfsDropAssertHealthySiblingInspect(t, vmID)
}

// vfsDropAssertHealthySiblingInspect verifies the exact-destination shape stays
// diagnosable: after the deliberate drop of one mount, `inspect --probe-mounts`
// must still report the healthy sibling as ok on both sides, including the
// guest status document of its own daemon.
func vfsDropAssertHealthySiblingInspect(t *testing.T, vmID string) {
	t.Helper()
	sibling := vfsInspectProbeWaitMount(t, vmID, vfsKeepGuestMount)
	require.Equal(t, "ok", sibling.HostSide)
	require.Equal(t, "ok", sibling.GuestSession)
	require.Equal(t, vfsKeepGuestMount, sibling.GuestStatusMount,
		"an exact-destination mount has its own status document")
}

// vfsDropExec runs one guest command with the acceptance exec timeout.
func vfsDropExec(t *testing.T, client *sdk.Client, command string) *sdk.ExecResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), vfsDropExecTimeout)
	defer cancel()

	result, err := client.Exec(ctx, command)
	require.NoErrorf(t, err, "exec %q", command)
	return result
}

// assertVFSDropReadOK requires a read on a still-healthy mount to succeed.
func assertVFSDropReadOK(t *testing.T, client *sdk.Client, guestPath, want string) {
	t.Helper()
	result := vfsDropExec(t, client, "cat '"+guestPath+"'")
	require.Equalf(t, 0, result.ExitCode, "read of %s must succeed (stderr: %s)", guestPath, strings.TrimSpace(result.Stderr))
	assert.Equal(t, want, strings.TrimSpace(result.Stdout))
}

// vfsDropIsInputOutputError reports whether the guest command failed with EIO.
// The exact wording differs between busybox applets ("I/O error") and a plain
// errno rendering ("Input/output error"), so both are accepted.
func vfsDropIsInputOutputError(stderr string) bool {
	lowered := strings.ToLower(stderr)
	return strings.Contains(lowered, "i/o error") || strings.Contains(lowered, "input/output error")
}

// vfsDropReadGuestStatus reads one guest mount status document over the exec
// relay. The status directory lives outside every FUSE mount, so it stays
// readable exactly when the mount does not.
func vfsDropReadGuestStatus(t *testing.T, client *sdk.Client, guestMount string) guestfused.FusedStatusRecord {
	t.Helper()
	statusPath := guestfused.FusedStatusPath(guestMount)
	result := vfsDropExec(t, client, "cat '"+statusPath+"'")
	require.Equalf(t, 0, result.ExitCode, "read guest status %s failed (stderr: %s)", statusPath, strings.TrimSpace(result.Stderr))

	var record guestfused.FusedStatusRecord
	require.NoErrorf(t, json.Unmarshal([]byte(result.Stdout), &record), "decode guest status %s: %s", statusPath, result.Stdout)
	return record
}

// vfsDropWaitHostSessionClose polls the host event timeline until the deliberate
// close record for guestMount appears. The sink writes asynchronously, so the
// record may land slightly after the drop RPC returns.
func vfsDropWaitHostSessionClose(t *testing.T, path, guestMount string) observe.Event {
	t.Helper()
	var found []observe.Event
	deadline := time.Now().Add(60 * time.Second)
	for {
		found = nil
		for _, event := range vfsDropReadEvents(t, path) {
			if event.Event == observe.EventSessionClose &&
				event.Component == observe.ComponentVFS &&
				event.Reason == observe.ReasonDiagnostic &&
				event.Mount == guestMount {
				found = append(found, event)
			}
		}
		if len(found) > 0 {
			// The record is latched per session; a short settle window makes the
			// "exactly one diagnostic close" assertion meaningful.
			time.Sleep(500 * time.Millisecond)
			found = found[:0]
			for _, event := range vfsDropReadEvents(t, path) {
				if event.Event == observe.EventSessionClose &&
					event.Component == observe.ComponentVFS &&
					event.Reason == observe.ReasonDiagnostic &&
					event.Mount == guestMount {
					found = append(found, event)
				}
			}
			require.Lenf(t, found, 1, "expected exactly one diagnostic session_close for %s", guestMount)
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no diagnostic session_close for %s in %s; records: %+v", guestMount, path, vfsDropReadEvents(t, path))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// vfsDropWaitGuestSessionLost polls the guest console until exactly one latched
// session_lost record exists and stays unique.
func vfsDropWaitGuestSessionLost(t *testing.T, path string) observe.Event {
	t.Helper()
	var found []observe.Event
	deadline := time.Now().Add(90 * time.Second)
	for {
		found = nil
		for _, event := range vfsDropReadEvents(t, path) {
			if event.Event == observe.EventSessionLost && event.Component == observe.ComponentFused {
				found = append(found, event)
			}
		}
		if len(found) > 0 {
			// The guest loss is latched with an atomic CAS, so no second record
			// can follow; wait briefly anyway so a duplicate would be caught.
			time.Sleep(time.Second)
			found = found[:0]
			for _, event := range vfsDropReadEvents(t, path) {
				if event.Event == observe.EventSessionLost && event.Component == observe.ComponentFused {
					found = append(found, event)
				}
			}
			require.Lenf(t, found, 1, "expected exactly one guest session_lost record in %s", path)
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no guest session_lost record in %s; console tail: %s", path, vfsDropTail(t, path))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// vfsDropReadEvents parses the JSONL records out of a possibly-mixed log file.
// The guest console interleaves plain boot text with the record lines, and the
// final line can be a partial write, so unparseable lines are skipped.
func vfsDropReadEvents(t *testing.T, path string) []observe.Event {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		require.NoErrorf(t, err, "read %s", path)
	}

	var events []observe.Event
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event observe.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		events = append(events, event)
	}
	return events
}

// vfsDropTail returns the last few console lines for a failure message.
func vfsDropTail(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return "<unreadable: " + err.Error() + ">"
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	return strings.Join(lines, " | ")
}

// vfsDropFallbackRemove reaps a VM the SDK cleanup could not remove. It is
// best-effort: a cleanup problem must never mask the test's own assertion.
func vfsDropFallbackRemove(t *testing.T, vmID string) {
	t.Helper()
	if vmID == "" {
		return
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		if out, _, _ := runCLI(t, "list"); !strings.Contains(out, vmID) {
			return
		}
		_, _, _ = runCLI(t, "rm", vmID)
		if out, _, _ := runCLI(t, "list"); !strings.Contains(out, vmID) {
			return
		}
		// Under a NoNewPrivs sandbox `matchlock rm` cannot reconcile nftables;
		// state.Manager.Remove bypasses the reconciler (the documented workaround).
		if err := state.NewManager().Remove(vmID); err != nil {
			t.Logf("fallback state.Remove(%s): %v", vmID, err)
		} else if out, _, _ := runCLI(t, "list"); !strings.Contains(out, vmID) {
			return
		}
		if time.Now().After(deadline) {
			t.Logf("VM %s is still listed after the fallback removal", vmID)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
