package guestfused

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withFusedStatusDir points the status recorder at a test directory and
// restores the production path afterwards.
func withFusedStatusDir(t *testing.T, dir string) {
	t.Helper()
	previous := fusedStatusDirFn
	fusedStatusDirFn = func() string { return dir }
	t.Cleanup(func() { fusedStatusDirFn = previous })
}

// readFusedStatusRecord decodes a status document from disk.
func readFusedStatusRecord(t *testing.T, path string) FusedStatusRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var record FusedStatusRecord
	require.NoError(t, json.Unmarshal(data, &record))
	return record
}

// TestFusedStatusTransitionsOKToLost locks the status-document lifecycle: no
// file exists before the mount transition, the document is ok after mount
// completion, and the first failed operation turns it into lost with the real
// error and operation recorded. Later failures keep refreshing the lost state.
func TestFusedStatusTransitionsOKToLost(t *testing.T) {
	dir := t.TempDir()
	withFusedStatusDir(t, dir)

	const mount = "/workspace"
	statusPath := FusedStatusPath(mount)
	recorder := newFusedStatusRecorder(mount)

	_, err := os.Stat(statusPath)
	require.ErrorIs(t, err, os.ErrNotExist, "no status document exists before the mount transition")

	recorder.mountSucceeded()
	okRecord := readFusedStatusRecord(t, statusPath)
	assert.Equal(t, mount, okRecord.Mount)
	assert.Equal(t, fusedStatusStateOK, okRecord.State)
	assert.Empty(t, okRecord.LastError)
	assert.Empty(t, okRecord.LastOp)
	assert.Zero(t, okRecord.Requests)
	since, err := time.Parse(time.RFC3339, okRecord.Since)
	require.NoError(t, err)
	assert.Equal(t, time.UTC, since.Location(), "since must be RFC3339 UTC")

	client := brokenPeerClient(t)
	client.status = recorder
	require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))

	lostRecord := readFusedStatusRecord(t, statusPath)
	assert.Equal(t, mount, lostRecord.Mount)
	assert.Equal(t, fusedStatusStateLost, lostRecord.State)
	assert.NotEmpty(t, lostRecord.LastError, "a lost document must explain the session loss")
	assert.Equal(t, fusedOpName(OpGetattr), lostRecord.LastOp)
	assert.GreaterOrEqual(t, lostRecord.Requests, uint64(1))
	lostSince, err := time.Parse(time.RFC3339, lostRecord.Since)
	require.NoError(t, err)
	assert.False(t, lostSince.Before(since), "the lost transition time must not move backwards")

	// The session_lost event is latched, but the status document keeps tracking
	// the most recent failure and request count on the same lost state.
	require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))
	updated := readFusedStatusRecord(t, statusPath)
	assert.Equal(t, fusedStatusStateLost, updated.State)
	assert.Equal(t, lostRecord.Since, updated.Since, "repeated failures do not re-latch the transition time")
	assert.Equal(t, fusedOpName(OpGetattr), updated.LastOp)
	assert.GreaterOrEqual(t, updated.Requests, lostRecord.Requests)
}

// TestFusedStatusWritesAreAtomic proves readers keep seeing the previous
// complete document until the new one is renamed into place.
func TestFusedStatusWritesAreAtomic(t *testing.T) {
	dir := t.TempDir()
	withFusedStatusDir(t, dir)

	const mount = "/workspace"
	recorder := newFusedStatusRecorder(mount)
	recorder.mountSucceeded()

	statusPath := FusedStatusPath(mount)
	before, err := os.ReadFile(statusPath)
	require.NoError(t, err)

	previousRename := fusedStatusRename
	renameSawPrevious := false
	fusedStatusRename = func(oldpath, newpath string) error {
		current, err := os.ReadFile(statusPath)
		require.NoError(t, err)
		require.Equal(t, string(before), string(current),
			"a reader must see the previous complete document while the replacement is being written")
		renameSawPrevious = true
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() { fusedStatusRename = previousRename })

	recorder.recordFailure(fusedOpName(OpGetattr), errors.New("read vsock: connection reset by peer"), 3)
	assert.True(t, renameSawPrevious, "the atomic rename path must be exercised")

	after := readFusedStatusRecord(t, statusPath)
	assert.Equal(t, fusedStatusStateLost, after.State)
	assert.Contains(t, after.LastError, "connection reset by peer")
}

// TestFusedStatusWriteFailuresDoNotChangeOperationResult covers an unusable
// status directory (its parent is a regular file, which fails even as root) and
// a failing rename: both leave the FUSE reply exactly syscall.EIO.
func TestFusedStatusWriteFailuresDoNotChangeOperationResult(t *testing.T) {
	t.Run("unwritable status directory", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "not-a-directory")
		require.NoError(t, os.WriteFile(parent, []byte("x"), 0o644))
		withFusedStatusDir(t, filepath.Join(parent, "vfs-status"))

		const mount = "/workspace"
		recorder := newFusedStatusRecorder(mount)
		recorder.mountSucceeded()

		client := brokenPeerClient(t)
		client.status = recorder
		require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))
		require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))

		_, err := os.Stat(FusedStatusPath(mount))
		require.Error(t, err, "no status document can be written under an unusable directory")
	})

	t.Run("rename failure", func(t *testing.T) {
		dir := t.TempDir()
		withFusedStatusDir(t, dir)

		previousRename := fusedStatusRename
		fusedStatusRename = func(string, string) error { return errors.New("rename failed") }
		t.Cleanup(func() { fusedStatusRename = previousRename })

		const mount = "/workspace"
		recorder := newFusedStatusRecorder(mount)
		recorder.mountSucceeded()

		client := brokenPeerClient(t)
		client.status = recorder
		require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))
		require.Equal(t, syscall.EIO, guestGetattr(t, client, mount))

		_, err := os.Stat(FusedStatusPath(mount))
		require.ErrorIs(t, err, os.ErrNotExist)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "a failed rename must not leave temporary documents behind")
	})
}

// TestFusedStatusNamingHelpers locks the shared naming rule: the mount id is
// deterministic per path, distinct across paths, and the status directory is
// outside the mount so it stays readable when the mount returns EIO.
func TestFusedStatusNamingHelpers(t *testing.T) {
	id := FusedStatusMountID("/workspace")
	assert.Equal(t, id, FusedStatusMountID("/workspace"), "the same mount path always yields the same id")
	assert.NotEqual(t, id, FusedStatusMountID("/workspace/other"), "different mount paths yield different ids")
	assert.Regexp(t, "^[0-9a-f]{"+strconv.Itoa(fusedStatusMountIDLength)+"}$", id)

	path := FusedStatusPath("/workspace")
	assert.Equal(t, filepath.Join(FusedStatusDir(), id+".json"), path)
	assert.True(t, strings.HasSuffix(path, ".json"))

	const mount = "/workspace"
	rel, err := filepath.Rel(mount, FusedStatusDir())
	require.NoError(t, err)
	assert.True(t, rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)),
		"status directory %q must not be inside mount %q", FusedStatusDir(), mount)
}
