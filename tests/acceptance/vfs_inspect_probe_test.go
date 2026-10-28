//go:build acceptance

package acceptance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/pkg/sdk"
	"github.com/stretchr/testify/require"
)

// vfsInspectProbeWorkspace is the guest workspace of the tester's repro shape.
const vfsInspectProbeWorkspace = "/workspace"

// vfsInspectProbeMountEntry is the subset of `inspect --probe-mounts` output
// these tests assert on.
type vfsInspectProbeMountEntry struct {
	Mount            string `json:"mount"`
	HostSide         string `json:"host_side"`
	Probe            string `json:"probe"`
	GuestSession     string `json:"guest_session"`
	GuestSource      string `json:"guest_source"`
	GuestStatusMount string `json:"guest_status_mount"`
	DaemonRoot       string `json:"daemon_root"`
}

// vfsInspectProbeWaitMount polls `matchlock inspect <id> --probe-mounts` until
// guestMount is reported with a healthy host side and guest session, returning
// the entry it observed. The host-side probe is asynchronous (it is scheduled by
// a VFS session transition), so polling is the documented way to wait for it.
func vfsInspectProbeWaitMount(t *testing.T, vmID, guestMount string) vfsInspectProbeMountEntry {
	t.Helper()
	var last vfsInspectProbeMountEntry
	require.Eventually(t, func() bool {
		stdout, stderr, code := runCLIWithTimeout(t, vfsDropExecTimeout, "inspect", vmID, "--probe-mounts")
		if code != 0 {
			t.Logf("inspect --probe-mounts failed (%d): %s", code, stderr)
			return false
		}
		var doc struct {
			Probe struct {
				Mounts []vfsInspectProbeMountEntry `json:"mounts"`
			} `json:"probe"`
		}
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Logf("decode inspect output: %v (stdout: %s)", err, stdout)
			return false
		}
		for _, mount := range doc.Probe.Mounts {
			if mount.Mount != guestMount {
				continue
			}
			last = mount
			return mount.HostSide == "ok" && mount.GuestSession == "ok"
		}
		t.Logf("mount %s missing from inspect output: %s", guestMount, stdout)
		return false
	}, 60*time.Second, 500*time.Millisecond,
		"inspect --probe-mounts never reported mount %s healthy; last entry: %+v", guestMount, last)
	return last
}

// TestInspectProbeMountsReportsHealthyWorkspaceSubmount is the end-to-end
// regression test for the tester-reported shape
// `--workspace <ws> -v <host>:sub:host_fs` WITHOUT exact destinations.
//
// In that layout a single guest-fused daemon rooted at the workspace writes ONE
// status document (sha256(workspace)), while inspect used to look up
// sha256(workspace/sub), found nothing and reported guest_session=unknown /
// missing_status_file for a perfectly healthy mount. Inspect must fall back to
// the owning daemon's document and report the mount healthy, naming the
// document it read.
func TestInspectProbeMountsReportsHealthyWorkspaceSubmount(t *testing.T) {
	t.Parallel()

	hostDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "readme.txt"), []byte("sub-payload"), 0o644), "seed submount")

	var vmID string
	t.Cleanup(func() { vfsDropFallbackRemove(t, vmID) })

	client := launchWithBuilderTimeout(t, sdk.New("alpine:latest").
		WithWorkspace(vfsInspectProbeWorkspace).
		MountHostDir(vfsInspectProbeWorkspace+"/sub", hostDir), 2*time.Minute)
	vmID = client.VMID()
	require.NotEmpty(t, vmID, "sandbox launch returned no VM id")

	// Read through the mount: this both proves it serves and attributes the host
	// VFS session (whose transition schedules the host-side probe).
	assertVFSDropReadOK(t, client, vfsInspectProbeWorkspace+"/sub/readme.txt", "sub-payload")

	sub := vfsInspectProbeWaitMount(t, vmID, vfsInspectProbeWorkspace+"/sub")
	require.Equal(t, "ok", sub.HostSide)
	require.Equal(t, "ok", sub.GuestSession,
		"a healthy mount beneath the workspace must report an ok guest session, got source=%q detail=%q",
		sub.GuestSource, sub.GuestStatusMount)
	require.Equal(t, vfsInspectProbeWorkspace, sub.GuestStatusMount,
		"the report must name the daemon-level document it read")
	require.Equal(t, vfsInspectProbeWorkspace, sub.DaemonRoot,
		"the mount beneath the workspace is served by the workspace daemon")
}
