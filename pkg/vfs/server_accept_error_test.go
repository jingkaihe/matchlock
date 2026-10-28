package vfs

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

type acceptScriptListener struct {
	err error
}

func (l *acceptScriptListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *acceptScriptListener) Close() error              { return nil }
func (l *acceptScriptListener) Addr() net.Addr {
	return acceptStubAddr{value: "3:5001"}
}

type acceptStubAddr struct{ value string }

func (a acceptStubAddr) Network() string { return "vsock" }
func (a acceptStubAddr) String() string  { return a.value }

type recordedAcceptError struct {
	VMID        string `json:"vm_id"`
	Side        string `json:"side"`
	Component   string `json:"component"`
	Event       string `json:"event"`
	ErrKind     string `json:"err_kind"`
	ErrOriginal string `json:"err_original"`
}

// TestVFSServerServeRecordsAcceptError covers the linux/QEMU listener path:
// Serve still returns the same accept error, but now also emits an accept_error
// record carrying the VM id and the original error.
func TestVFSServerServeRecordsAcceptError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	server := NewVFSServer(NewMemoryProvider())
	server.SetEventSink(sink)
	server.SetVMID("vm-listen-test")

	acceptErr := &net.OpError{Op: "accept", Net: "vsock", Err: os.ErrDeadlineExceeded}
	err := server.Serve(&acceptScriptListener{err: acceptErr})
	require.ErrorIs(t, err, acceptErr)

	require.NoError(t, sink.Close())
	raw, readErr := os.ReadFile(path)
	require.NoError(t, readErr)

	var records []recordedAcceptError
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record recordedAcceptError
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		records = append(records, record)
	}
	require.Len(t, records, 1)
	assert.Equal(t, "vm-listen-test", records[0].VMID)
	assert.Equal(t, observe.SideHost, records[0].Side)
	assert.Equal(t, observe.ComponentVFS, records[0].Component)
	assert.Equal(t, observe.EventAcceptError, records[0].Event)
	assert.Equal(t, observe.ErrKindOther, records[0].ErrKind)
	assert.Contains(t, records[0].ErrOriginal, "i/o timeout")
}

// TestVFSServerServeSuppressesCleanAcceptClose proves a normal listener close
// is not recorded as an accept error.
func TestVFSServerServeSuppressesCleanAcceptClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	server := NewVFSServer(NewMemoryProvider())
	server.SetEventSink(sink)

	err := server.Serve(&acceptScriptListener{err: net.ErrClosed})
	require.ErrorIs(t, err, net.ErrClosed)

	require.NoError(t, sink.Close())
	raw, readErr := os.ReadFile(path)
	if !os.IsNotExist(readErr) {
		require.NoError(t, readErr)
		assert.Empty(t, strings.TrimSpace(string(raw)), "a clean close must emit no accept_error")
	}
}
