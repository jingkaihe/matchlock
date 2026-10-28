package guestfused

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newFusedTestSink returns an enabled file-backed recorder plus its path. The
// file is written by the sink's own asynchronous writer, so tests must call
// sink.Close() (which flushes) before reading the records.
func newFusedTestSink(t *testing.T) (*observe.Sink, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: fusedEventLevel})
	t.Cleanup(func() { _ = sink.Close() })
	return sink, path
}

// readFusedEvents decodes every JSONL record the sink wrote.
func readFusedEvents(t *testing.T, path string) []observe.Event {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var events []observe.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var event observe.Event
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		events = append(events, event)
	}
	return events
}

// eventsByName filters decoded records by event name.
func eventsByName(events []observe.Event, name string) []observe.Event {
	var out []observe.Event
	for _, event := range events {
		if event.Event == name {
			out = append(out, event)
		}
	}
	return out
}

// brokenPeerClient returns a client whose peer is already closed, so every
// request fails at the transport level (EPIPE/EOF) exactly like a lost VFS
// session. The peer is closed before the client can send anything, which keeps
// the failure deterministic.
func brokenPeerClient(t *testing.T) *VFSClient {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	client := newVFSClient(fds[0])
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, syscall.Close(fds[1]))
	return client
}

func guestGetattr(t *testing.T, client *VFSClient, basePath string) syscall.Errno {
	t.Helper()
	root := &VFSRoot{client: client, basePath: basePath}
	var out fuse.AttrOut
	return root.Getattr(context.Background(), nil, &out)
}

// TestSessionLostLatchedOnceAndStillReturnsEIO locks the core US-010 contract:
// the first transport failure emits exactly one session_lost record carrying a
// real error kind (and the counters/op that make it diagnosable), later
// failures only increment counters, and every FUSE operation still returns the
// unchanged syscall.EIO.
func TestSessionLostLatchedOnceAndStillReturnsEIO(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	client := brokenPeerClient(t)

	require.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))
	require.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))

	require.NoError(t, sink.Close())

	events := readFusedEvents(t, path)
	lost := eventsByName(events, observe.EventSessionLost)
	require.Len(t, lost, 1, "the first failure is latched: exactly one session_lost record")

	record := lost[0]
	assert.Equal(t, observe.SideGuest, record.Side)
	assert.Equal(t, observe.ComponentFused, record.Component)
	assert.Equal(t, "getattr", record.Op)
	assert.Equal(t, fusedOpName(OpGetattr), record.Op)
	assert.NotEmpty(t, record.ErrKind)
	assert.True(t, observe.ValidErrKind(record.ErrKind), "unexpected err_kind %q", record.ErrKind)
	assert.NotEmpty(t, record.ErrOriginal)
	require.NotNil(t, record.Counters)
	// The record is emitted on the first failure, so it carries the state at that
	// moment: one request, one error, and the latched session loss.
	assert.Equal(t, uint64(1), record.Counters.Requests)
	assert.Equal(t, uint64(1), record.Counters.Errors)
	assert.Equal(t, uint64(1), record.Counters.SessionsLost)

	// The counters keep counting after the latch, but no second record appears.
	stats := client.Stats()
	assert.Equal(t, uint64(2), stats.Requests)
	assert.Equal(t, uint64(2), stats.Errors)
	assert.Equal(t, uint64(2), stats.ErrorsByOp["getattr"])
	assert.Equal(t, uint64(1), stats.SessionsLost)
}

// TestFusedCountersCountEveryRequestAndFailingOp proves the always-on counters:
// the total request counter advances for successful and failed requests, and a
// failing operation is attributed to its operation name.
func TestFusedCountersCountEveryRequestAndFailingOp(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- serveNRequests(fds[1], 1, func(*VFSRequest) error { return nil })
	}()

	client := newVFSClient(fds[0])
	t.Cleanup(func() { _ = client.Close() })

	require.Equal(t, syscall.Errno(0), guestGetattr(t, client, "/workspace"))
	stats := client.Stats()
	assert.Equal(t, uint64(1), stats.Requests)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, uint64(0), stats.ErrorsByOp["getattr"])

	// The single-request server has closed the peer by now.
	require.NoError(t, <-done)

	require.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))
	require.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))

	stats = client.Stats()
	assert.Equal(t, uint64(3), stats.Requests, "every request is counted, including successful ones")
	assert.Equal(t, uint64(2), stats.Errors)
	assert.Equal(t, uint64(2), stats.ErrorsByOp["getattr"])
	assert.Equal(t, uint64(1), stats.SessionsLost, "the session loss is latched")
	assert.Zero(t, stats.ErrorsByOp["lookup"])
}

// fakeVsockAddr is a vsock address for a socketpair connection: unit tests
// cannot create AF_VSOCK sockets, so the guest-local resolver is stubbed with
// the same identity the host-side connection reports as its peer.
type fakeVsockAddr struct {
	cid  uint32
	port uint32
}

func (a fakeVsockAddr) Network() string { return "vsock" }
func (a fakeVsockAddr) String() string  { return fmt.Sprintf("%d:%d", a.cid, a.port) }

// peerAddrConn overrides the socketpair connection's addresses so the host VFS
// server observes a vsock peer exactly as it would in a real guest.
type peerAddrConn struct {
	net.Conn
	remote net.Addr
	local  net.Addr
}

func (c *peerAddrConn) RemoteAddr() net.Addr { return c.remote }
func (c *peerAddrConn) LocalAddr() net.Addr  { return c.local }

// TestGuestAndHostRecordsCorrelateOnSession proves the host/guest correlation
// contract: the guest's session_lost record carries the same "cid:port" session
// key the host VFS server records for the peer of the same connection.
func TestGuestAndHostRecordsCorrelateOnSession(t *testing.T) {
	const (
		guestCID  = uint32(3)
		guestPort = uint32(4242)
	)

	hostSink, hostPath := newFusedTestSink(t)
	guestSink, guestPath := newFusedTestSink(t)
	restore := setFusedEventSink(guestSink)
	defer restore()

	// The guest reports its own local address via getsockname; stub it for the
	// AF_UNIX socketpair with the identity the host will observe as the peer.
	previousLocalFn := fusedLocalPeerAddrFn
	fusedLocalPeerAddrFn = func(int) fusedPeer { return fusedPeer{CID: guestCID, Port: guestPort} }
	defer func() { fusedLocalPeerAddrFn = previousLocalFn }()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)

	file := os.NewFile(uintptr(fds[1]), "host-vfs")
	hostConn, err := net.FileConn(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	remote := &peerAddrConn{
		Conn:   hostConn,
		remote: fakeVsockAddr{cid: guestCID, port: guestPort},
		local:  fakeVsockAddr{cid: 2, port: 5001},
	}

	server := vfs.NewVFSServer(vfs.NewMemoryProvider())
	server.SetEventSink(hostSink)

	hostDone := make(chan struct{})
	go func() {
		server.HandleConnection(remote)
		close(hostDone)
	}()

	client := newVFSClient(fds[0])
	t.Cleanup(func() { _ = client.Close() })
	require.Equal(t, "3:4242", client.session, "guest session key must be cid:port")

	resp, err := client.Request(&VFSRequest{Op: OpGetattr, Path: "/"})
	require.NoError(t, err)
	require.Equal(t, int32(0), resp.Err)

	// Drop the host side of the connection: the next guest operation fails and
	// the guest latches one session_lost record.
	require.NoError(t, remote.Close())
	require.Equal(t, syscall.EIO, guestGetattr(t, client, "/"))

	<-hostDone
	require.NoError(t, hostSink.Close())
	require.NoError(t, guestSink.Close())

	hostEvents := readFusedEvents(t, hostPath)
	hostOpen := eventsByName(hostEvents, observe.EventSessionOpen)
	require.Len(t, hostOpen, 1)
	require.NotEmpty(t, hostOpen[0].Session)

	guestEvents := readFusedEvents(t, guestPath)
	guestLost := eventsByName(guestEvents, observe.EventSessionLost)
	require.Len(t, guestLost, 1)

	assert.Equal(t, hostOpen[0].Session, guestLost[0].Session,
		"host and guest records for one connection must share the session key")
	assert.Equal(t, "3:4242", guestLost[0].Session)
}

// TestFusedPeerSessionCorrelationKeys is the regression test for the guest half
// of the darwin correlation defect: getsockname on a connected vsock socket
// reports VMADDR_CID_ANY, so the guest used to emit "4294967295:<port>" while
// the host emitted "". The guest must replace that with the real CID, and fall
// back to the documented port-only form (which the host also emits) when the
// local CID ioctl is unavailable.
func TestFusedPeerSessionCorrelationKeys(t *testing.T) {
	assert.Equal(t, "3:4242", fusedPeer{CID: 3, Port: 4242}.session())
	assert.Equal(t, "4242", fusedPeer{CID: observe.VMAddrCIDAny, Port: 4242}.session(),
		"VMADDR_CID_ANY must never leak into a record as 4294967295")
	assert.Equal(t, "4242", fusedPeer{Port: 4242}.session(),
		"an unresolved CID falls back to the port-only key")
	assert.Empty(t, fusedPeer{}.session())
}

// TestIoctlLocalCIDOnNonVsockFdIsUnsupported proves the CID ioctl is fail-safe
// on a non-vsock descriptor (unit tests only have AF_UNIX socketpairs): the
// error is reported so fusedLocalCID tries the /dev/vsock device and, failing
// that, leaves the caller on the documented port-only key. Instrumentation must
// never fail a request.
func TestIoctlLocalCIDOnNonVsockFdIsUnsupported(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
	})
	var cid uint32
	assert.Error(t, ioctlLocalCID(fds[0], &cid))
	assert.Zero(t, cid)
}

// TestNoBareEIOInMain is the static half of "EIO preserved": every former bare
// syscall.EIO return site now routes through the fail helper (which still
// returns syscall.EIO), and main.go no longer contains a bare syscall.EIO.
func TestNoBareEIOInMain(t *testing.T) {
	src, err := os.ReadFile("main.go")
	require.NoError(t, err)
	source := string(src)

	assert.NotContains(t, source, "syscall.EIO",
		"every EIO return must go through the fail helper so the failing op is visible")
	assert.GreaterOrEqual(t, strings.Count(source, ".fail("), 32,
		"all former bare-EIO sites must call the fail helper")
}

// TestBrokenSinkDoesNotChangeOperationResult proves logging can never break an
// operation: a recorder whose target is unusable (its parent is a regular file,
// which fails even as root) still leaves the FUSE reply exactly syscall.EIO and
// counts the sink errors instead of returning them.
func TestBrokenSinkDoesNotChangeOperationResult(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(parent, []byte("x"), 0644))

	broken := observe.NewSink(observe.Options{
		Path:  filepath.Join(parent, "events.jsonl"),
		Level: fusedEventLevel,
	})
	t.Cleanup(func() { _ = broken.Close() })
	restore := setFusedEventSink(broken)
	defer restore()

	client := brokenPeerClient(t)
	assert.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))
	assert.Equal(t, syscall.EIO, guestGetattr(t, client, "/workspace"))

	// Close flushes and stops the writer, which is when a broken target's write
	// failures become observable in Stats.
	require.NoError(t, broken.Close())
	stats := broken.Stats()
	assert.Greater(t, stats.Errors, uint64(0), "sink write failures are counted, not returned")
	assert.NotEmpty(t, stats.LastError)
}
