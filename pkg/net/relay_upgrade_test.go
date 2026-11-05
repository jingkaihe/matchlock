package net

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests qualify the two helpers a 101 Switching Protocols response needs:
// isProtocolUpgrade (recognising the switch) and relayUpgraded (becoming a raw
// byte relay without losing the bytes each peer already got onto the wire).
//
// The buffered-prefix cases are the reason this helper exists. http.ReadResponse
// and http.ReadRequest stop at the end of the head they parsed, so a WebSocket
// handshake coalesced with its first frame leaves that frame inside the
// bufio.Reader. The relay must forward it before the raw copy starts, or the
// upgraded connection looks healthy and silently loses its first frame in each
// direction.

// Real TCP pairs are used wherever CloseWrite semantics matter (the relay
// propagates EOF as a write-side half-close, and net.Pipe has no write side).
func newUpgradeRelayPair(t *testing.T) (relaySide, peerSide *net.TCPConn) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, err := ln.Accept()
		accepted <- acceptResult{conn: conn, err: err}
	}()

	peer, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	peerSide = peer.(*net.TCPConn)
	peerSide.SetNoDelay(true)

	select {
	case res := <-accepted:
		require.NoError(t, res.err)
		relaySide = res.conn.(*net.TCPConn)
	case <-time.After(5 * time.Second):
		require.Fail(t, "tcp pair accept timed out")
	}
	relaySide.SetNoDelay(true)

	t.Cleanup(func() {
		_ = relaySide.Close()
		_ = peerSide.Close()
	})
	return relaySide, peerSide
}

// readHead consumes one HTTP head from r byte-by-byte and returns it. Whatever
// follows the head in the same segment stays buffered in r, which is exactly the
// state the interceptor's readers are in after http.ReadRequest/ReadResponse.
func readHead(t *testing.T, r *bufio.Reader, wire net.Conn) string {
	t.Helper()

	require.NoError(t, wire.SetReadDeadline(time.Now().Add(2*time.Second)),
		"arming the head read")
	defer func() { _ = wire.SetReadDeadline(time.Time{}) }()

	var head strings.Builder
	for !strings.HasSuffix(head.String(), "\r\n\r\n") {
		line, err := r.ReadString('\n')
		require.NoError(t, err, "reading head line from %q", head.String())
		head.WriteString(line)
		require.Less(t, head.Len(), 8*1024, "no complete HTTP head arrived")
	}
	return head.String()
}

func readExactly(t *testing.T, conn net.Conn, n int) []byte {
	t.Helper()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	buf := make([]byte, n)
	read, err := io.ReadFull(conn, buf)
	require.NoError(t, err)
	return buf[:read]
}

const upgradeHead = "HTTP/1.1 101 Switching Protocols\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n" +
	"\r\n"

// A raw, unmasked text frame: FIN|text opcode, payload length 16, payload.
var coalescedServerFrame = append([]byte{0x81, 0x10}, []byte("server-frame-16b")...)

// A masked client frame (as a browser sends it): FIN|text, mask bit set,
// payload length 5, four mask bytes, five masked payload bytes.
var maskedClientFrame = []byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58}

// TestIsProtocolUpgrade locks the detection rule: only a 101 ends the HTTP
// message loop, and a nil response never counts.
func TestIsProtocolUpgrade(t *testing.T) {
	upgrade := &http.Response{StatusCode: http.StatusSwitchingProtocols}
	assert.True(t, isProtocolUpgrade(upgrade), "101 Switching Protocols is a protocol upgrade")

	for _, status := range []int{
		http.StatusContinue,            // 100
		http.StatusOK,                  // 200
		http.StatusNoContent,           // 204
		http.StatusNotModified,         // 304
		http.StatusUpgradeRequired,     // 426
		http.StatusInternalServerError, // 500
		http.StatusSwitchingProtocols + 1,
	} {
		resp := &http.Response{StatusCode: status}
		assert.False(t, isProtocolUpgrade(resp), "%d must not be treated as an upgrade", status)
	}

	assert.False(t, isProtocolUpgrade(nil), "a nil response is not an upgrade")
}

// TestRelayUpgraded_UpstreamBufferedPrefixReachesGuest is the session.created
// case: the fixture writes the 101 head and its first frame in ONE segment, the
// head is consumed by the HTTP loop, and the frame is left in upstreamReader.
// It must reach the guest before the raw copy starts, without the guest sending
// anything.
func TestRelayUpgraded_UpstreamBufferedPrefixReachesGuest(t *testing.T) {
	guest, client := newUpgradeRelayPair(t)
	upstream, server := newUpgradeRelayPair(t)

	upstreamReader := bufio.NewReader(upstream)

	// One write: head + coalesced first frame.
	_, err := server.Write(append([]byte(upgradeHead), coalescedServerFrame...))
	require.NoError(t, err)

	head := readHead(t, upstreamReader, upstream)
	assert.Equal(t, upgradeHead, head, "the fixture head must be read verbatim")
	require.Equal(t, len(coalescedServerFrame), upstreamReader.Buffered(),
		"the coalesced frame must be sitting in the upstream reader after the head")

	relayDone := make(chan struct{})
	go func() {
		relayUpgraded(guest, bufio.NewReader(guest), upstream, upstreamReader)
		close(relayDone)
	}()

	got := readExactly(t, client, len(coalescedServerFrame))
	assert.Equal(t, coalescedServerFrame, got,
		"the frame coalesced with the 101 must reach the guest with no guest traffic")

	// The relay is still a two-way byte pipe afterwards.
	_, err = client.Write(maskedClientFrame)
	require.NoError(t, err)
	assert.Equal(t, maskedClientFrame, readExactly(t, server, len(maskedClientFrame)),
		"guest bytes written after the buffered prefix must reach the upstream")
}

// TestRelayUpgraded_GuestBufferedPrefixReachesUpstream is the mirror case: the
// client flushes its first frame together with the handshake request, so the
// frame is in guestReader when the 101 is processed. It must be forwarded to
// the upstream rather than dropped by the raw copy.
func TestRelayUpgraded_GuestBufferedPrefixReachesUpstream(t *testing.T) {
	guest, client := newUpgradeRelayPair(t)
	upstream, server := newUpgradeRelayPair(t)

	guestReader := bufio.NewReader(guest)

	const requestHead = "GET /ws HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"\r\n"

	// One write: handshake request + the client's first frame.
	_, err := client.Write(append([]byte(requestHead), maskedClientFrame...))
	require.NoError(t, err)

	require.Equal(t, requestHead, readHead(t, guestReader, guest))
	require.Equal(t, len(maskedClientFrame), guestReader.Buffered(),
		"the client frame must be sitting in the guest reader after the request head")

	relayDone := make(chan struct{})
	go func() {
		relayUpgraded(guest, guestReader, upstream, bufio.NewReader(upstream))
		close(relayDone)
	}()

	assert.Equal(t, maskedClientFrame, readExactly(t, server, len(maskedClientFrame)),
		"the frame coalesced with the handshake must reach the upstream")

	// And the upstream direction still works after the drained prefix.
	_, err = server.Write(coalescedServerFrame)
	require.NoError(t, err)
	assert.Equal(t, coalescedServerFrame, readExactly(t, client, len(coalescedServerFrame)))
}

// TestRelayUpgraded_RelaysLazilyWrittenFrames proves the helper does not just
// flush the prefixes and give up: frames written only after the relay started
// travel in both directions.
func TestRelayUpgraded_RelaysLazilyWrittenFrames(t *testing.T) {
	guest, client := newUpgradeRelayPair(t)
	upstream, server := newUpgradeRelayPair(t)

	relayDone := make(chan struct{})
	go func() {
		relayUpgraded(guest, bufio.NewReader(guest), upstream, bufio.NewReader(upstream))
		close(relayDone)
	}()

	// Give the relay time to be inside its copies, not merely starting up.
	time.Sleep(50 * time.Millisecond)

	_, err := client.Write(maskedClientFrame)
	require.NoError(t, err)
	assert.Equal(t, maskedClientFrame, readExactly(t, server, len(maskedClientFrame)),
		"a frame written after the relay started must reach the upstream")

	_, err = server.Write(coalescedServerFrame)
	require.NoError(t, err)
	assert.Equal(t, coalescedServerFrame, readExactly(t, client, len(coalescedServerFrame)),
		"a frame written back after the relay started must reach the guest")
}

// TestRelayUpgraded_HalfCloseStillDeliversOtherDirection proves the relay keeps
// the upgrade's half-close semantics: a client that sends its last frame and
// half-closes must still receive the server's pending bytes, and the helper
// returns only once both directions have finished.
func TestRelayUpgraded_HalfCloseStillDeliversOtherDirection(t *testing.T) {
	guest, client := newUpgradeRelayPair(t)
	upstream, server := newUpgradeRelayPair(t)

	relayDone := make(chan struct{})
	go func() {
		relayUpgraded(guest, bufio.NewReader(guest), upstream, bufio.NewReader(upstream))
		close(relayDone)
	}()

	_, err := client.Write(maskedClientFrame)
	require.NoError(t, err)
	require.NoError(t, client.CloseWrite(), "the client half-closes after its last frame")

	assert.Equal(t, maskedClientFrame, readExactly(t, server, len(maskedClientFrame)),
		"the frame sent before the half-close must still reach the upstream")

	// The upstream now answers; the guest's read side must still be open.
	_, err = server.Write(coalescedServerFrame)
	require.NoError(t, err)
	assert.Equal(t, coalescedServerFrame, readExactly(t, client, len(coalescedServerFrame)),
		"a response written after the client half-closed must still be relayed")

	select {
	case <-relayDone:
		require.Fail(t, "relayUpgraded must not return while the upstream direction is open")
	default:
	}

	require.NoError(t, server.Close())

	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		require.Fail(t, "relayUpgraded must return after both directions complete")
	}
}

// relaySpyConn records deadline and close calls so a test can prove the relay
// adds neither. CloseWrite is forwarded like *tls.Conn (the real guest and
// upstream conns both implement it) so the spy does not change relay semantics.
type relaySpyConn struct {
	net.Conn

	mu        sync.Mutex
	deadlines int
	closes    int
}

func (c *relaySpyConn) SetDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines++
	c.mu.Unlock()
	return c.Conn.SetDeadline(deadline)
}

func (c *relaySpyConn) SetReadDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines++
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(deadline)
}

func (c *relaySpyConn) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines++
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *relaySpyConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *relaySpyConn) Close() error {
	c.mu.Lock()
	c.closes++
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *relaySpyConn) counts() (deadlines, closes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadlines, c.closes
}

// TestRelayUpgraded_NoDeadlinesAndStaysOpenWhileIdle proves the upgraded relay
// never imposes a deadline and never closes either connection: an idle
// WebSocket (the normal state between events) must keep its socket open, and a
// frame sent after the idle period must still flow.
func TestRelayUpgraded_NoDeadlinesAndStaysOpenWhileIdle(t *testing.T) {
	guest, client := newUpgradeRelayPair(t)
	upstream, server := newUpgradeRelayPair(t)

	spyGuest := &relaySpyConn{Conn: guest}
	spyUpstream := &relaySpyConn{Conn: upstream}

	relayDone := make(chan struct{})
	go func() {
		relayUpgraded(spyGuest, bufio.NewReader(spyGuest), spyUpstream, bufio.NewReader(spyUpstream))
		close(relayDone)
	}()

	// Idle period: no traffic in either direction.
	time.Sleep(150 * time.Millisecond)

	for name, spy := range map[string]*relaySpyConn{"guest": spyGuest, "upstream": spyUpstream} {
		deadlines, closes := spy.counts()
		assert.Zero(t, deadlines, "%s conn must not have a deadline imposed by the relay", name)
		assert.Zero(t, closes, "%s conn must not be closed by the relay while idle", name)
	}

	select {
	case <-relayDone:
		require.Fail(t, "the idle upgraded relay must not return")
	default:
	}

	// Still usable after the idle period, both ways.
	_, err := client.Write(maskedClientFrame)
	require.NoError(t, err)
	assert.Equal(t, maskedClientFrame, readExactly(t, server, len(maskedClientFrame)))

	_, err = server.Write(coalescedServerFrame)
	require.NoError(t, err)
	assert.Equal(t, bytes.Clone(coalescedServerFrame), readExactly(t, client, len(coalescedServerFrame)))

	_ = client.Close()
	_ = server.Close()

	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		require.Fail(t, "relayUpgraded must return after both peers close")
	}

	for name, spy := range map[string]*relaySpyConn{"guest": spyGuest, "upstream": spyUpstream} {
		deadlines, closes := spy.counts()
		assert.Zero(t, deadlines, "%s conn must never have a deadline imposed by the relay", name)
		assert.Zero(t, closes, "%s conn must be closed by the caller, not the relay", name)
	}
}
