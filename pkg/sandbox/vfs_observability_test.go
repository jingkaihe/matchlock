package sandbox

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
)

// recordedHostEvent is the subset of the shared event schema these tests
// assert on. Keeping a local struct catches a missing documented field without
// coupling the test to unrelated schema additions.
type recordedHostEvent struct {
	TS            string            `json:"ts"`
	VMID          string            `json:"vm_id"`
	Side          string            `json:"side"`
	Component     string            `json:"component"`
	Event         string            `json:"event"`
	Reason        string            `json:"reason"`
	Mount         string            `json:"mount"`
	Provider      *observe.Provider `json:"provider"`
	Listener      string            `json:"listener"`
	NOFILELimit   uint64            `json:"nofile_limit"`
	NOFILECurrent uint64            `json:"nofile_cur"`
	OpenFDs       int               `json:"open_fds"`
	ErrKind       string            `json:"err_kind"`
	ErrOriginal   string            `json:"err_original"`
}

func readHostEvents(t *testing.T, path string) []recordedHostEvent {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)

	var records []recordedHostEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record recordedHostEvent
		require.NoError(t, json.Unmarshal([]byte(line), &record), "line %q", line)
		records = append(records, record)
	}
	return records
}

func TestDescribeVFSMountsRendersProviderTableAndRedactsHostPaths(t *testing.T) {
	config := &api.Config{VFS: &api.VFSConfig{Mounts: map[string]api.MountConfig{
		"/mem":     {Type: api.MountTypeMemory},
		"/data":    {Type: api.MountTypeHostFS, HostPath: "/Users/alice/projects/data"},
		"/overlay": {Type: api.MountTypeOverlay, HostPath: "/Users/alice/projects/overlay"},
	}}}

	prefix := describeVFSMounts(config, observe.PathModePrefix)
	require.Len(t, prefix, 3)
	byGuest := make(map[string]vfsMountDescription, len(prefix))
	for _, description := range prefix {
		byGuest[description.GuestPath] = description
	}
	assert.Equal(t, "memory", byGuest["/mem"].ProviderType)
	assert.Empty(t, byGuest["/mem"].HostPath)
	assert.Equal(t, "host_fs", byGuest["/data"].ProviderType)
	assert.Equal(t, "/Users/alice/...", byGuest["/data"].HostPath)
	assert.Equal(t, "overlay", byGuest["/overlay"].ProviderType)
	assert.Equal(t, "/Users/alice/...", byGuest["/overlay"].HostPath)

	for _, description := range prefix {
		assert.NotContains(t, description.HostPath, "/Users/alice/projects",
			"prefix mode must never emit the full host path")
	}

	table := formatVFSMountTable(prefix)
	assert.Contains(t, table, "guest=/mem provider=memory")
	assert.Contains(t, table, "guest=/data provider=host_fs host=/Users/alice/...")
	assert.Contains(t, table, "guest=/overlay provider=overlay host=/Users/alice/...")

	full := describeVFSMounts(config, observe.PathModeFull)
	fullByGuest := make(map[string]vfsMountDescription, len(full))
	for _, description := range full {
		fullByGuest[description.GuestPath] = description
	}
	assert.Equal(t, "/data", fullByGuest["/data"].GuestPath)
	assert.Equal(t, "/Users/alice/projects/data", fullByGuest["/data"].HostPath)

	hashed := describeVFSMounts(config, observe.PathModeHash)
	require.Len(t, hashed, 3)
	for _, description := range hashed {
		assert.NotContains(t, description.HostPath, "/Users/alice/projects")
		assert.NotContains(t, description.GuestPath, "/data")
	}
}

type scriptedListener struct {
	mu   sync.Mutex
	errs []error
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.errs) == 0 {
		return nil, net.ErrClosed
	}
	err := l.errs[0]
	l.errs = l.errs[1:]
	return nil, err
}

func (l *scriptedListener) Close() error { return nil }

func (l *scriptedListener) Addr() net.Addr { return listenerStubAddr{value: "3:5001"} }

type listenerStubAddr struct {
	value string
}

func (a listenerStubAddr) Network() string { return "vsock" }
func (a listenerStubAddr) String() string  { return a.value }

// TestServeVFSConnectionsEmitsAcceptErrorAndExitsOnClose locks the accept-loop
// contract: a non-net.ErrClosed failure produces exactly one accept_error while
// the loop keeps serving, and net.ErrClosed exits the loop without another
// record.
func TestServeVFSConnectionsEmitsAcceptErrorAndExitsOnClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})

	listener := &scriptedListener{errs: []error{
		&net.OpError{Op: "accept", Net: "vsock", Err: os.ErrDeadlineExceeded},
		net.ErrClosed,
	}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		serveVFSConnections(nil, listener, nil, sink, "vm-accept-test")
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("accept loop did not exit on net.ErrClosed")
	}

	require.NoError(t, sink.Close())
	records := readHostEvents(t, path)
	require.Len(t, records, 1)

	record := records[0]
	assert.Equal(t, "vm-accept-test", record.VMID)
	assert.Equal(t, observe.SideHost, record.Side)
	assert.Equal(t, observe.ComponentVFS, record.Component)
	assert.Equal(t, observe.EventAcceptError, record.Event)
	assert.Equal(t, observe.ErrKindOther, record.ErrKind)
	assert.Contains(t, record.ErrOriginal, "i/o timeout")
}

// TestServeVFSConnectionsSuppressesCleanClose proves a normal listener close is
// not reported as an accept error.
func TestServeVFSConnectionsSuppressesCleanClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})

	done := make(chan struct{})
	go func() {
		defer close(done)
		serveVFSConnections(nil, &scriptedListener{}, nil, sink, "vm-clean-test")
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("accept loop did not exit on net.ErrClosed")
	}

	require.NoError(t, sink.Close())
	assert.Empty(t, readHostEvents(t, path))
}

func TestReadResourceSnapshotReturnsLimitAndFDCount(t *testing.T) {
	snapshot := readResourceSnapshot()

	assert.Greater(t, snapshot.NOFILELimit, uint64(0), "RLIMIT_NOFILE must be positive")
	assert.GreaterOrEqual(t, snapshot.OpenFDs, 0, "the fd count must never be negative")
	assert.Empty(t, snapshot.OpenFDsError, "the platform fd directory must be readable")
	assert.Contains(t, snapshot.String(), "nofile_limit=")
	assert.Contains(t, snapshot.String(), "open_fds=")
}

func TestEmitVFSStartupEventsRecordsMountTableListenerAndResources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})

	mounts := []vfsMountDescription{
		{GuestPath: "/data", ProviderType: "host_fs", HostPath: "/Users/alice/..."},
		{GuestPath: "/mem", ProviderType: "memory"},
	}
	emitVFSStartupEvents(sink, "vm-startup-test", mounts, "vsock:3:5001", resourceSnapshot{
		NOFILELimit:   4096,
		NOFILECurrent: 2048,
		OpenFDs:       42,
	})

	require.NoError(t, sink.Close())
	records := readHostEvents(t, path)
	require.Len(t, records, 3)

	assert.Equal(t, observe.EventState, records[0].Event)
	assert.Equal(t, observe.ReasonMount, records[0].Reason)
	assert.Equal(t, "/data", records[0].Mount)
	require.NotNil(t, records[0].Provider)
	assert.Equal(t, "host_fs", records[0].Provider.Type)
	assert.Equal(t, "/Users/alice/...", records[0].Provider.Path)
	assert.Equal(t, "vm-startup-test", records[0].VMID)

	assert.Equal(t, observe.ReasonMount, records[1].Reason)
	assert.Equal(t, "/mem", records[1].Mount)
	require.NotNil(t, records[1].Provider)
	assert.Equal(t, "memory", records[1].Provider.Type)
	assert.Empty(t, records[1].Provider.Path)

	startup := records[2]
	assert.Equal(t, observe.ReasonStartup, startup.Reason)
	assert.Equal(t, "vsock:3:5001", startup.Listener)
	assert.Equal(t, uint64(4096), startup.NOFILELimit)
	assert.Equal(t, uint64(2048), startup.NOFILECurrent)
	assert.Equal(t, 42, startup.OpenFDs)
}

func TestDescribeVFSListenerRedactsSocketPath(t *testing.T) {
	listener := &scriptedListener{}
	assert.Equal(t, "vsock:3:5001", describeVFSListener(listener, observe.PathModePrefix))

	assert.Equal(t,
		"unix:/Users/alice/...",
		describeVFSListenerAddr("unix", "/Users/alice/matchlock/vm.sock", observe.PathModePrefix))
	assert.Equal(t,
		"unix:/Users/alice/matchlock/vm.sock",
		describeVFSListenerAddr("unix", "/Users/alice/matchlock/vm.sock", observe.PathModeFull))
}
