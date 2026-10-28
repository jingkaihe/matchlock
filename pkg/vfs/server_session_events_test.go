package vfs

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/internal/testutil"
)

// recordedSessionEvent is the subset of the shared observe.Event schema these
// tests assert on. Decoding into a small local struct keeps the assertions
// readable and fails if a documented field disappears.
type recordedSessionEvent struct {
	TS          string            `json:"ts"`
	Side        string            `json:"side"`
	Component   string            `json:"component"`
	Event       string            `json:"event"`
	Session     string            `json:"session"`
	Reason      string            `json:"reason"`
	ErrKind     string            `json:"err_kind"`
	ErrOriginal string            `json:"err_original"`
	Counters    *observe.Counters `json:"counters"`
}

type sessionEventFixture struct {
	server *VFSServer
	sink   *observe.Sink
	path   string
}

func newSessionEventFixture(t *testing.T) *sessionEventFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	server := NewVFSServer(NewMemoryProvider())
	server.SetEventSink(sink)
	return &sessionEventFixture{server: server, sink: sink, path: path}
}

// events flushes the sink and returns every record written to the JSONL file.
func (f *sessionEventFixture) events(t *testing.T) []recordedSessionEvent {
	t.Helper()
	require.NoError(t, f.sink.Close())
	raw, err := os.ReadFile(f.path)
	require.NoError(t, err)

	var records []recordedSessionEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec recordedSessionEvent
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "record line %q", line)
		records = append(records, rec)
	}
	return records
}

func waitHandleReturn(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("HandleConnection did not return")
	}
}

// startSession wires a net.Pipe to HandleConnection, returning the client half
// and a channel closed when the handler returns.
func startSession(t *testing.T, server *VFSServer) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, handler := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleConnection(handler)
	}()
	return client, done
}

func writeVFSFrame(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	_, err := conn.Write(header[:])
	require.NoError(t, err)
	_, err = conn.Write(payload)
	require.NoError(t, err)
}

func writeVFSRequest(t *testing.T, conn net.Conn, req VFSRequest) {
	t.Helper()
	payload, err := cbor.Marshal(req)
	require.NoError(t, err)
	writeVFSFrame(t, conn, payload)
}

func readVFSFrame(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	var header [4]byte
	_, err := io.ReadFull(conn, header[:])
	require.NoError(t, err)
	size := binary.BigEndian.Uint32(header[:])
	payload := make([]byte, size)
	_, err = io.ReadFull(conn, payload)
	require.NoError(t, err)
	return payload
}

func readVFSResponse(t *testing.T, conn net.Conn) VFSResponse {
	t.Helper()
	var resp VFSResponse
	require.NoError(t, cbor.Unmarshal(readVFSFrame(t, conn), &resp))
	return resp
}

func findSessionEvents(records []recordedSessionEvent, name string) []recordedSessionEvent {
	var matches []recordedSessionEvent
	for _, rec := range records {
		if rec.Event == name {
			matches = append(matches, rec)
		}
	}
	return matches
}

func requireSingleSessionClose(t *testing.T, records []recordedSessionEvent) recordedSessionEvent {
	t.Helper()
	opens := findSessionEvents(records, observe.EventSessionOpen)
	closes := findSessionEvents(records, observe.EventSessionClose)
	require.Len(t, closes, 1, "exactly one session_close record per connection")
	require.Len(t, opens, 1, "exactly one session_open record per connection")

	open := opens[0]
	closing := closes[0]
	assert.Equal(t, observe.SideHost, open.Side)
	assert.Equal(t, observe.ComponentVFS, open.Component)
	assert.Equal(t, observe.SideHost, closing.Side)
	assert.Equal(t, observe.ComponentVFS, closing.Component)
	assert.NotEmpty(t, open.Session, "session_open must carry a connection-derived session")
	assert.Equal(t, open.Session, closing.Session, "session_open/close must correlate")
	assert.NotEmpty(t, closing.ErrOriginal, "session_close must carry the original error")
	assert.NotEmpty(t, open.TS, "records must be timestamped")
	return closing
}

// TestVFSServerSessionCloseRecordOnEOFBeforeHeader covers the incident case:
// the peer disappears between requests. Before this instrumentation the handler
// returned silently and nothing was logged.
func TestVFSServerSessionCloseRecordOnEOFBeforeHeader(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, done := startSession(t, fixture.server)
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, observe.ReasonReadHeader, closing.Reason)
	assert.Equal(t, observe.ErrKindEOF, closing.ErrKind)
}

// TestVFSServerSessionCloseRecordOnEOFMidBody covers a peer that sends a length
// header and then dies before the body arrives.
func TestVFSServerSessionCloseRecordOnEOFMidBody(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, done := startSession(t, fixture.server)
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], 64)
	_, err := client.Write(header[:])
	require.NoError(t, err)
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, observe.ReasonReadBody, closing.Reason)
	assert.Equal(t, observe.ErrKindEOF, closing.ErrKind)
}

// TestVFSServerSessionCloseRecordOnMalformedCBOR covers a payload that decodes
// to an invalid VFS request.
func TestVFSServerSessionCloseRecordOnMalformedCBOR(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, done := startSession(t, fixture.server)
	// 0xff is the CBOR "break" code, invalid as a standalone top-level item.
	writeVFSFrame(t, client, []byte{0xff})
	waitHandleReturn(t, done)
	require.NoError(t, client.Close())

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, observe.ReasonCBORDecode, closing.Reason)
	assert.Equal(t, observe.ErrKindCBOR, closing.ErrKind)
	assert.Contains(t, closing.ErrOriginal, "cbor")
}

// TestVFSServerSessionCloseRecordOnCleanPeerClose covers a peer that completes
// a request/response exchange and then closes cleanly. The close record must
// still be emitted (reason read_header, err_kind eof).
func TestVFSServerSessionCloseRecordOnCleanPeerClose(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, done := startSession(t, fixture.server)
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/"})
	resp := readVFSResponse(t, client)
	require.Equal(t, int32(0), resp.Err, "protocol must behave exactly as before")
	require.NotNil(t, resp.Stat)
	assert.True(t, resp.Stat.IsDir)

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, observe.ReasonReadHeader, closing.Reason)
	assert.Equal(t, observe.ErrKindEOF, closing.ErrKind)
}

// TestVFSServerSessionCloseRecordExactlyOncePerConnection runs several
// connections through one instrumented server and asserts one close record
// each, with no duplicates.
func TestVFSServerSessionCloseRecordExactlyOncePerConnection(t *testing.T) {
	fixture := newSessionEventFixture(t)

	const connections = 3
	for i := 0; i < connections; i++ {
		client, done := startSession(t, fixture.server)
		require.NoError(t, client.Close())
		waitHandleReturn(t, done)
	}

	records := fixture.events(t)
	opens := findSessionEvents(records, observe.EventSessionOpen)
	closes := findSessionEvents(records, observe.EventSessionClose)
	assert.Len(t, opens, connections)
	assert.Len(t, closes, connections)
	for _, rec := range append(opens, closes...) {
		assert.NotEmpty(t, rec.Session)
	}
}

// stubAddr and fixedAddrConn let the tests prove the session identifier is
// derived from the connection's remote address (the vsock cid:port shape the
// guest runtime logs for the same connection).
type stubAddr struct {
	network string
	value   string
}

func (a stubAddr) Network() string { return a.network }
func (a stubAddr) String() string  { return a.value }

type fixedAddrConn struct {
	net.Conn
	remote net.Addr
	local  net.Addr
}

func (c fixedAddrConn) RemoteAddr() net.Addr { return c.remote }
func (c fixedAddrConn) LocalAddr() net.Addr  { return c.local }

func TestConnSessionID(t *testing.T) {
	assert.Equal(t, "3:5001", connSessionID(fixedAddrConn{
		remote: stubAddr{network: "vsock", value: "3:5001"},
	}))
	assert.Equal(t, "/tmp/vfs.sock", connSessionID(fixedAddrConn{
		remote: stubAddr{network: "unix", value: "/tmp/vfs.sock"},
	}))
	assert.Equal(t, "2:5001", connSessionID(fixedAddrConn{
		local: stubAddr{network: "vsock", value: "2:5001"},
	}), "a connection without a remote address falls back to its local address")
	assert.Empty(t, connSessionID(fixedAddrConn{}))
	assert.Empty(t, connSessionID(nil))
}

// TestConnSessionIDRejectsUnnamedUnixPeer is the regression test for the Linux
// Firecracker UDS transport: an accepted AF_UNIX connection whose peer never
// bound a name has the placeholder RemoteAddr "@", so the key must fall through
// to the listener's socket path instead of recording a useless "@".
func TestConnSessionIDRejectsUnnamedUnixPeer(t *testing.T) {
	assert.Equal(t, "/tmp/vfs.sock", connSessionID(fixedAddrConn{
		remote: stubAddr{network: "unix", value: "@"},
		local:  stubAddr{network: "unix", value: "/tmp/vfs.sock"},
	}), "the bare @ unnamed-peer placeholder must fall through to the listener path")

	assert.Equal(t, "@some-name", connSessionID(fixedAddrConn{
		remote: stubAddr{network: "unix", value: "@some-name"},
	}), "a real abstract socket name must be preserved")

	assert.Empty(t, connSessionID(fixedAddrConn{
		remote: stubAddr{network: "unix", value: "@"},
		local:  stubAddr{network: "unix", value: "@"},
	}), "when every candidate is degenerate the key stays empty rather than fake")
}

// TestConnSessionIDFromRealUnixListener exercises the real kernel address shape
// rather than a hand-rolled conn: on Linux an unnamed AF_UNIX peer renders as
// the single character "@" while the listener side carries the bound path.
func TestConnSessionIDFromRealUnixListener(t *testing.T) {
	socketPath := filepath.Join(testutil.ShortTempDir(t), "vfs.sock")
	testutil.RequireSockPathFits(t, socketPath)

	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()

	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn
	}()

	client, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	var server net.Conn
	select {
	case server = <-accepted:
	case err := <-acceptErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out accepting the unix connection")
	}
	defer func() { _ = server.Close() }()

	// Linux is where the kernel/Go combo rewrites the unnamed peer path to "@".
	// Other platforms leave it empty, which the empty-address fallback already
	// handles; the key assertion below still holds there.
	if runtime.GOOS == "linux" {
		require.Equal(t, "@", server.RemoteAddr().String(),
			"the unnamed AF_UNIX peer must render as the degenerate @ placeholder")
	}
	assert.Equal(t, socketPath, connSessionID(server),
		"an unnamed unix peer must fall through to the listener's socket path")
}

// TestVFSServerUDSRecordsListenerPathSessionKey covers the production Firecracker
// path end to end: ServeUDSBackground -> Accept -> HandleConnection ->
// Sessions() must record the listener socket path, never the bare "@".
func TestVFSServerUDSRecordsListenerPathSessionKey(t *testing.T) {
	socketPath := filepath.Join(testutil.ShortTempDir(t), "vfs.sock")
	testutil.RequireSockPathFits(t, socketPath)

	server := NewVFSServer(NewMemoryProvider())
	stop, err := server.ServeUDSBackground(socketPath)
	require.NoError(t, err)
	defer stop()

	client, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.Eventually(t, func() bool {
		return len(server.Sessions()) == 1
	}, 10*time.Second, 10*time.Millisecond, "the accepted UDS connection must register a session")

	assert.Equal(t, socketPath, server.Sessions()[0].Session,
		"the Firecracker UDS host session key must be the listener socket path")
}

// peerPortConn is a Virtualization.framework-style connection: its addresses are
// an unnamed socketpair, and the virtio peer ports are the only usable identity.
type peerPortConn struct {
	fixedAddrConn
	sourcePort      uint32
	destinationPort uint32
}

func (c peerPortConn) SourcePort() uint32      { return c.sourcePort }
func (c peerPortConn) DestinationPort() uint32 { return c.destinationPort }

// TestConnSessionIDFromPeerPorts is the regression test for the darwin
// correlation defect: the host recorded "" for a vz connection because it only
// looked at unnamed socketpair addresses, while the guest recorded
// "<ANY>:<port>". The peer ports must produce the same cid:port the guest
// derives, and an unnamed address must not make the key empty.
func TestConnSessionIDFromPeerPorts(t *testing.T) {
	// This is the exact shape measured in the incident VM: the guest ephemeral
	// port is 606787328 and the listener port is 5001, with no address names.
	conn := peerPortConn{sourcePort: 606787328, destinationPort: 5001}
	assert.Equal(t, "3:606787328", connSessionID(conn))

	// A zero source port falls through to the address path.
	assert.Equal(t, "3:5001", connSessionID(peerPortConn{
		fixedAddrConn: fixedAddrConn{remote: stubAddr{network: "vsock", value: "3:5001"}},
	}))

	// An unnamed socketpair address without peer ports stays visibly empty
	// instead of being reported as a usable (empty) key.
	assert.Empty(t, connSessionID(fixedAddrConn{
		remote: stubAddr{network: "unix", value: ""},
		local:  stubAddr{network: "unix", value: ""},
	}))
}

// TestVFSServerSessionRecordsCorrelateOnPeerPorts drives a real handler over a
// VZ-style connection and asserts the host record carries the cid:port key the
// guest derives for the same connection.
func TestVFSServerSessionRecordsCorrelateOnPeerPorts(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, raw := net.Pipe()
	handler := peerPortConn{fixedAddrConn: fixedAddrConn{Conn: raw}, sourcePort: 4242, destinationPort: 5001}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.server.HandleConnection(handler)
	}()

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, "3:4242", closing.Session)
	assert.Equal(t, observe.ReasonReadHeader, closing.Reason)
}

// TestVFSServerSessionRecordsCarryConnectionIdentity drives a real handler over
// a connection whose RemoteAddr reports a vsock address and asserts the records
// carry that same cid:port.
func TestVFSServerSessionRecordsCarryConnectionIdentity(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, raw := net.Pipe()
	handler := fixedAddrConn{
		Conn:   raw,
		remote: stubAddr{network: "vsock", value: "3:5001"},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.server.HandleConnection(handler)
	}()

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	closing := requireSingleSessionClose(t, fixture.events(t))
	assert.Equal(t, "3:5001", closing.Session)
	assert.Equal(t, observe.ReasonReadHeader, closing.Reason)
}

func TestVFSServerSetEventSinkNilIsNoop(t *testing.T) {
	server := NewVFSServer(NewMemoryProvider())
	server.SetEventSink(nil)

	client, done := startSession(t, server)
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/"})
	resp := readVFSResponse(t, client)
	require.Equal(t, int32(0), resp.Err)
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
}

// probeSessionResult is the protocol outcome of one scripted session. It is
// used to compare an instrumented server against one whose sink is broken.
type probeSessionResult struct {
	missingErr   int32
	createErr    int32
	createHandle uint64
	writeErr     int32
	written      uint32
	readErr      int32
	readData     string
	releaseErr   int32
}

func runProbeSession(t *testing.T, server *VFSServer) probeSessionResult {
	t.Helper()

	client, done := startSession(t, server)

	var result probeSessionResult
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/missing"})
	result.missingErr = readVFSResponse(t, client).Err

	writeVFSRequest(t, client, VFSRequest{Op: OpCreate, Path: "/probe.txt", Mode: 0644})
	create := readVFSResponse(t, client)
	result.createErr = create.Err
	result.createHandle = create.Handle

	writeVFSRequest(t, client, VFSRequest{
		Op:     OpWrite,
		Handle: create.Handle,
		Data:   []byte("hello"),
		Offset: 0,
	})
	writeResp := readVFSResponse(t, client)
	result.writeErr = writeResp.Err
	result.written = writeResp.Written

	writeVFSRequest(t, client, VFSRequest{
		Op:     OpRead,
		Handle: create.Handle,
		Size:   16,
		Offset: 0,
	})
	readResp := readVFSResponse(t, client)
	result.readErr = readResp.Err
	result.readData = string(readResp.Data)

	writeVFSRequest(t, client, VFSRequest{Op: OpRelease, Handle: create.Handle})
	result.releaseErr = readVFSResponse(t, client).Err

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
	return result
}

// TestVFSServerBrokenEventSinkDoesNotChangeResponses proves instrumentation
// can never affect correctness: a sink whose file cannot even be opened
// (its parent is a regular file, which fails even as root) yields exactly the
// same request/response results as a healthy sink.
func TestVFSServerBrokenEventSinkDoesNotChangeResponses(t *testing.T) {
	healthy := newSessionEventFixture(t)
	want := runProbeSession(t, healthy.server)
	require.NoError(t, healthy.sink.Close())

	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	brokenSink := observe.NewSink(observe.Options{
		Path: filepath.Join(blocker, "events.jsonl"),
	})
	brokenServer := NewVFSServer(NewMemoryProvider())
	brokenServer.SetEventSink(brokenSink)

	got := runProbeSession(t, brokenServer)
	require.NoError(t, brokenSink.Close())

	assert.Equal(t, want, got, "a broken sink must not change any response")
	assert.Equal(t, int32(0), got.createErr)
	assert.NotZero(t, got.createHandle)
	assert.Equal(t, uint32(len("hello")), got.written)
	assert.Equal(t, "hello", got.readData)
	assert.Greater(t, brokenSink.Stats().Errors, uint64(0),
		"the sink must actually have failed to write, not silently no-op")
}

// TestVFSServerClosedEventSinkDoesNotChangeResponses covers the "closed sink"
// variant: records emitted after Close are dropped, but the protocol is
// unaffected.
func TestVFSServerClosedEventSinkDoesNotChangeResponses(t *testing.T) {
	baseline := newSessionEventFixture(t)
	want := runProbeSession(t, baseline.server)
	require.NoError(t, baseline.sink.Close())

	closedSink := observe.NewSink(observe.Options{Path: filepath.Join(t.TempDir(), "events.jsonl")})
	require.NoError(t, closedSink.Close())
	closedServer := NewVFSServer(NewMemoryProvider())
	closedServer.SetEventSink(closedSink)

	got := runProbeSession(t, closedServer)
	assert.Equal(t, want, got)
}

// TestVFSServerSessionRecordsWithoutMountOrProviderPaths guards the redaction
// contract for these records: session lifecycle records carry no raw absolute
// path at all, only the mount-independent session identity.
func TestVFSServerSessionRecordsWithoutMountOrProviderPaths(t *testing.T) {
	fixture := newSessionEventFixture(t)

	client, done := startSession(t, fixture.server)
	writeVFSRequest(t, client, VFSRequest{Op: OpMkdir, Path: "/guest", Mode: 0755})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)
	writeVFSRequest(t, client, VFSRequest{Op: OpCreate, Path: "/guest/absolute-path.txt", Mode: 0644})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	for _, rec := range fixture.events(t) {
		assert.NotContains(t, rec.Session, "/guest/absolute-path.txt")
	}
}
