package rpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// vfsDiagnosticVM is a VM stub that additionally implements the additive VFS
// diagnostic interfaces. The embedded mockVM only implements the base VM
// interface, which is what proves the methods are optional.
type vfsDiagnosticVM struct {
	mockVM

	stats sandbox.VFSStats

	droppedMounts []string
	dropInfo      vfs.SessionInfo
	dropErr       error
}

func (m *vfsDiagnosticVM) VFSStats() sandbox.VFSStats { return m.stats }

func (m *vfsDiagnosticVM) VFSDropSession(mount string) (vfs.SessionInfo, error) {
	m.droppedMounts = append(m.droppedMounts, mount)
	if m.dropErr != nil {
		return vfs.SessionInfo{}, m.dropErr
	}
	return m.dropInfo, nil
}

func newVFSDiagnosticRPC(t *testing.T, vm VM) *testRPC {
	t.Helper()
	rpc := newTestRPCWithFactory(func(ctx context.Context, config *api.Config) (VM, error) {
		return vm, nil
	})
	rpc.send("create", 1, map[string]string{"image": "alpine:latest"})
	msg := rpc.read()
	require.Nil(t, msg.Error, "create failed: %+v", msg.Error)
	return rpc
}

// TestVFSStatsRPCReturnsCounters is acceptance criterion 1: a fake VM that
// implements the optional interface returns every documented counter field.
func TestVFSStatsRPCReturnsCounters(t *testing.T) {
	vm := &vfsDiagnosticVM{
		mockVM: mockVM{id: "vm-vfs-stats"},
		stats: sandbox.VFSStats{
			VFSStats: vfs.VFSStats{
				Requests:     11,
				Errors:       2,
				SessionsOpen: 1,
				SessionsLost: 3,
				Ops: map[string]vfs.OpStats{
					"getattr": {Requests: 7, Errors: 1},
					"read":    {Requests: 4, Errors: 1},
				},
				ErrorsByKind: map[string]uint64{"eof": 2},
			},
			Dropped: 4,
		},
	}

	rpc := newVFSDiagnosticRPC(t, vm)
	defer rpc.close()

	rpc.send("vfs_stats", 2, nil)
	msg := rpc.read()
	require.Nil(t, msg.Error, "vfs_stats failed: %+v", msg.Error)

	var document map[string]any
	require.NoError(t, json.Unmarshal(msg.Result, &document))

	assert.Equal(t, float64(11), document["requests"])
	assert.Equal(t, float64(2), document["errors"])
	assert.Equal(t, float64(1), document["sessions_open"])
	assert.Equal(t, float64(3), document["sessions_lost"])
	assert.Equal(t, float64(4), document["dropped"])

	ops, ok := document["ops"].(map[string]any)
	require.True(t, ok, "ops must be a per-op object: %s", msg.Result)
	getattr, ok := ops["getattr"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(7), getattr["requests"])
	assert.Equal(t, float64(1), getattr["errors"])

	kinds, ok := document["errors_by_kind"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(2), kinds["eof"])
}

// TestVFSDiagnosticRPCUnsupportedOnPlainVM is acceptance criterion 1's second
// half: a VM that does not implement the optional interfaces gets a clear
// method-not-supported error instead of a panic or a generic method-not-found.
func TestVFSDiagnosticRPCUnsupportedOnPlainVM(t *testing.T) {
	vm := &mockVM{id: "vm-plain"}

	rpc := newVFSDiagnosticRPC(t, vm)
	defer rpc.close()

	rpc.send("vfs_stats", 2, nil)
	msg := rpc.read()
	require.NotNil(t, msg.Error, "vfs_stats must fail for a VM without support")
	assert.Equal(t, ErrCodeInvalidRequest, msg.Error.Code)
	assert.Contains(t, msg.Error.Message, "vfs_stats")
	assert.Contains(t, msg.Error.Message, "not supported")

	rpc.send("vfs_drop_session", 3, map[string]string{"mount": "/guest/repo"})
	msg = rpc.read()
	require.NotNil(t, msg.Error, "vfs_drop_session must fail for a VM without support")
	assert.Equal(t, ErrCodeInvalidRequest, msg.Error.Code)
	assert.Contains(t, msg.Error.Message, "vfs_drop_session")
	assert.Contains(t, msg.Error.Message, "not supported")
}

// TestVFSDropSessionRPCClosesKnownMount is acceptance criterion 2: the known
// mount is passed through and the closed session snapshot reports the
// diagnostic close reason.
func TestVFSDropSessionRPCClosesKnownMount(t *testing.T) {
	vm := &vfsDiagnosticVM{
		mockVM: mockVM{id: "vm-vfs-drop"},
		dropInfo: vfs.SessionInfo{
			ID:          7,
			Session:     "3:5001",
			Mount:       "/guest/repo",
			State:       vfs.SessionStateClosed,
			CloseReason: "diagnostic",
			Requests:    9,
			Errors:      1,
		},
	}

	rpc := newVFSDiagnosticRPC(t, vm)
	defer rpc.close()

	rpc.send("vfs_drop_session", 2, map[string]string{"mount": "/guest/repo"})
	msg := rpc.read()
	require.Nil(t, msg.Error, "vfs_drop_session failed: %+v", msg.Error)

	var result struct {
		ID          uint64 `json:"id"`
		Session     string `json:"session"`
		Mount       string `json:"mount"`
		State       string `json:"state"`
		CloseReason string `json:"close_reason"`
		Requests    uint64 `json:"requests"`
		Errors      uint64 `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(msg.Result, &result))
	assert.Equal(t, uint64(7), result.ID)
	assert.Equal(t, "3:5001", result.Session)
	assert.Equal(t, "/guest/repo", result.Mount)
	assert.Equal(t, vfs.SessionStateClosed, result.State)
	assert.Equal(t, "diagnostic", result.CloseReason)
	assert.Equal(t, uint64(9), result.Requests)
	assert.Equal(t, uint64(1), result.Errors)

	assert.Equal(t, []string{"/guest/repo"}, vm.droppedMounts)
}

// TestVFSDropSessionRPCUnknownMountMentionsPath is acceptance criterion 2's
// second half: an unknown mount path is the only error case and the message
// names the requested path.
func TestVFSDropSessionRPCUnknownMountMentionsPath(t *testing.T) {
	vm := &vfsDiagnosticVM{
		mockVM:  mockVM{id: "vm-vfs-drop-unknown"},
		dropErr: errx.With(vfs.ErrSessionNotFound, ": %s", "/guest/nope"),
	}

	rpc := newVFSDiagnosticRPC(t, vm)
	defer rpc.close()

	rpc.send("vfs_drop_session", 2, map[string]string{"mount": "/guest/nope"})
	msg := rpc.read()
	require.NotNil(t, msg.Error)
	assert.Equal(t, ErrCodeVMFailed, msg.Error.Code)
	assert.Contains(t, msg.Error.Message, "vfs session not found")
	assert.Contains(t, msg.Error.Message, "/guest/nope")
}

// TestVFSDropSessionRPCRequiresMount keeps an empty mount a caller error and
// avoids touching the backend at all.
func TestVFSDropSessionRPCRequiresMount(t *testing.T) {
	vm := &vfsDiagnosticVM{mockVM: mockVM{id: "vm-vfs-drop-empty"}}

	rpc := newVFSDiagnosticRPC(t, vm)
	defer rpc.close()

	rpc.send("vfs_drop_session", 2, map[string]string{"mount": "   "})
	msg := rpc.read()
	require.NotNil(t, msg.Error)
	assert.Equal(t, ErrCodeInvalidParams, msg.Error.Code)
	assert.Contains(t, msg.Error.Message, "mount is required")
	assert.Empty(t, vm.droppedMounts)
}
