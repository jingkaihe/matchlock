package net

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests qualify the plaintext (guest port 80 / ws://) interceptor path of
// HandleHTTP for a protocol upgrade. The handler is a strict HTTP/1.1 loop, so
// before the upgrade branch existed a 101 response looked like a complete,
// bodyless exchange: the head was forwarded, the upstream's first frame stayed
// in the reader, and the client's frames were parsed as HTTP requests. The
// connection stayed open and no frame ever moved — the field symptom of a
// WebSocket that handshakes and then goes silent.
//
// The fixture is a real TCP listener on 127.0.0.1 and writes the 101 head and
// its first frame in ONE Write, which is how servers actually emit a WebSocket
// handshake plus its session.created message. The interceptor's bufio.Reader
// therefore holds those frame bytes when http.ReadResponse returns, and the
// handler must hand them to the relay rather than discard them.

const httpUpgradeRequestHead = "GET /realtime HTTP/1.1\r\n" +
	"Host: 127.0.0.1\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
	"Sec-WebSocket-Version: 13\r\n" +
	"\r\n"

// httpUpgradeResponseHead is the head a real WebSocket server sends for that
// key (RFC 6455's example digest). The relay never interprets it; it forwards
// the head verbatim and then stops being an HTTP proxy.
const httpUpgradeResponseHead = "HTTP/1.1 101 Switching Protocols\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n" +
	"\r\n"

// httpUpgradeServerFrame is a 17-byte unmasked text frame (FIN|text, payload
// length 15, payload "session.created"): the server's first post-upgrade
// message, normally coalesced with the 101.
var httpUpgradeServerFrame = append([]byte{0x81, 0x0f}, []byte("session.created")...)

// httpUpgradeServerFrame2 is a second unmasked text frame written only after
// the relay is running.
var httpUpgradeServerFrame2 = append([]byte{0x81, 0x05}, []byte("later")...)

// httpUpgradeClientFrame is a masked text frame as a browser sends it
// (FIN|text, mask bit set, payload length 5, mask, five masked bytes).
var httpUpgradeClientFrame = []byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58}

// httpUpgradeFixture is a real upstream listener that hands every accepted
// connection to the test, so the test drives the upstream side of the
// interceptor explicitly.
type httpUpgradeFixture struct {
	addr  string
	port  int
	conns chan net.Conn
}

func newHTTPUpgradeFixture(t *testing.T) *httpUpgradeFixture {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	fixture := &httpUpgradeFixture{
		addr:  ln.Addr().String(),
		port:  port,
		conns: make(chan net.Conn, 4),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fixture.conns <- conn
		}
	}()
	return fixture
}

// accept waits for the dialed upstream connection. The accept loop above queues
// connections, so the interceptor may dial before the test gets here.
func (f *httpUpgradeFixture) accept(t *testing.T) net.Conn {
	t.Helper()

	select {
	case conn := <-f.conns:
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	case <-time.After(5 * time.Second):
		require.Fail(t, "the interceptor never dialed the upstream fixture")
		return nil
	}
}

// newUpgradeHTTPInterceptor returns an HTTP interceptor whose policy allows
// loopback and whose dial seam always connects to the fixture, counting dials
// so a test can prove an upgraded connection was not pooled.
func newUpgradeHTTPInterceptor(t *testing.T, fixture *httpUpgradeFixture) (*HTTPInterceptor, chan api.Event, *atomic.Int32) {
	t.Helper()

	pol := policy.NewEngine(&api.NetworkConfig{AllowedHosts: []string{"127.0.0.1"}})
	events := make(chan api.Event, 8)
	interceptor := NewHTTPInterceptor(pol, events, nil)

	var dials atomic.Int32
	interceptor.dial = func(network, _ string) (net.Conn, error) {
		dials.Add(1)
		return net.Dial(network, fixture.addr)
	}
	return interceptor, events, &dials
}

// readUpgradeHead consumes one HTTP head from r, leaving any coalesced bytes in
// the reader — the state the handler's readers are in after parsing a message.
func readUpgradeHead(t *testing.T, r *bufio.Reader, wire net.Conn) string {
	t.Helper()

	require.NoError(t, wire.SetReadDeadline(time.Now().Add(2*time.Second)))
	defer func() { _ = wire.SetReadDeadline(time.Time{}) }()

	var head strings.Builder
	for !strings.HasSuffix(head.String(), "\r\n\r\n") {
		line, err := r.ReadString('\n')
		require.NoError(t, err, "reading HTTP head from %q", head.String())
		head.WriteString(line)
		require.Less(t, head.Len(), 8*1024, "no complete HTTP head arrived")
	}
	return head.String()
}

// readUpstreamRequest consumes the request the interceptor forwarded upstream.
// The interceptor writes it as its own message, so it must be read before the
// test can observe post-upgrade bytes on that connection.
func readUpstreamRequest(t *testing.T, r *bufio.Reader) *http.Request {
	t.Helper()

	req, err := http.ReadRequest(r)
	require.NoError(t, err, "reading the request the interceptor forwarded upstream")
	return req
}

// readUpgradeBytes reads exactly n bytes from r (a reader that may already hold
// buffered bytes), failing the test instead of hanging when the relay died.
func readUpgradeBytes(t *testing.T, r io.Reader, wire net.Conn, n int) []byte {
	t.Helper()

	require.NoError(t, wire.SetReadDeadline(time.Now().Add(2*time.Second)))
	defer func() { _ = wire.SetReadDeadline(time.Time{}) }()

	buf := make([]byte, n)
	read, err := io.ReadFull(r, buf)
	require.NoError(t, err, "waiting for %d byte(s) from the upgraded connection", n)
	return buf[:read]
}

// writeUpgradeBytes writes all of b to conn, which blocks on a net.Pipe until
// the interceptor reads it.
func writeUpgradeBytes(t *testing.T, conn net.Conn, b []byte) {
	t.Helper()

	_, err := conn.Write(b)
	require.NoError(t, err)
}

// TestHTTPInterceptor_UpgradeRelay_HTTP is the ws:// regression: a 101 response
// must turn HandleHTTP into a transparent byte relay, forwarding the head, the
// frame coalesced with it and every later frame in both directions, without
// closing the idle connection or returning it to the upstream pool.
func TestHTTPInterceptor_UpgradeRelay_HTTP(t *testing.T) {
	fixture := newHTTPUpgradeFixture(t)
	interceptor, events, dials := newUpgradeHTTPInterceptor(t, fixture)

	guestSide, interceptorSide := net.Pipe()
	t.Cleanup(func() {
		_ = guestSide.Close()
		_ = interceptorSide.Close()
	})
	go interceptor.HandleHTTP(interceptorSide, "127.0.0.1", fixture.port)

	guestReader := bufio.NewReader(guestSide)
	writeUpgradeBytes(t, guestSide, []byte(httpUpgradeRequestHead))

	upstream := fixture.accept(t)
	upstreamReader := bufio.NewReader(upstream)
	req := readUpstreamRequest(t, upstreamReader)
	assert.Equal(t, "/realtime", req.URL.Path, "the handshake request must be forwarded as-is")
	assert.Equal(t, "websocket", req.Header.Get("Upgrade"))

	// One write: 101 head + the first frame. The frame lands in the
	// interceptor's upstream reader, past the head http.ReadResponse parses.
	writeUpgradeBytes(t, upstream, append([]byte(httpUpgradeResponseHead), httpUpgradeServerFrame...))

	head := readUpgradeHead(t, guestReader, guestSide)
	assert.Contains(t, head, "101 Switching Protocols", "the guest must see the upgrade status")
	assert.Contains(t, head, "Upgrade: websocket", "the upgrade header must be forwarded")
	assert.Contains(t, head, "Connection: Upgrade", "the connection upgrade token must be forwarded")

	// The coalesced frame must arrive with no guest traffic at all: the client
	// is not obliged to send anything before the server's first message.
	assert.Equal(t, httpUpgradeServerFrame,
		readUpgradeBytes(t, guestReader, guestSide, len(httpUpgradeServerFrame)),
		"the server frame coalesced with the 101 must reach the guest without client traffic")

	// Client frames after the upgrade are raw bytes, not HTTP requests.
	writeUpgradeBytes(t, guestSide, httpUpgradeClientFrame)
	assert.Equal(t, httpUpgradeClientFrame,
		readUpgradeBytes(t, upstreamReader, upstream, len(httpUpgradeClientFrame)),
		"the guest's masked frame must reach the upstream byte-for-byte")

	// And the upstream may keep sending.
	writeUpgradeBytes(t, upstream, httpUpgradeServerFrame2)
	assert.Equal(t, httpUpgradeServerFrame2,
		readUpgradeBytes(t, guestReader, guestSide, len(httpUpgradeServerFrame2)),
		"a frame written by the upstream after the handshake must reach the guest")

	// An idle upgraded connection is normal (nothing may happen for minutes):
	// the interceptor must not have closed it, so a read times out instead of
	// reporting EOF.
	require.NoError(t, guestSide.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, err := guestReader.ReadByte()
	var timeoutErr net.Error
	require.ErrorAs(t, err, &timeoutErr, "an idle upgraded connection must stay open, got %v", err)
	assert.True(t, timeoutErr.Timeout(), "expected a read timeout on the idle upgrade, got %v", err)
	_ = guestSide.SetReadDeadline(time.Time{})

	// Observability must not regress: the upgraded request is still a network
	// event, with the 101 status the upstream returned.
	select {
	case ev := <-events:
		require.NotNil(t, ev.Network, "the upgrade must emit a network event")
		assert.Equal(t, http.StatusSwitchingProtocols, ev.Network.StatusCode,
			"the network event must record the 101 status")
		assert.Equal(t, http.MethodGet, ev.Network.Method)
		assert.Equal(t, "127.0.0.1", ev.Network.Host)
	case <-time.After(2 * time.Second):
		t.Fatal("no network event was emitted for the upgraded request")
	}

	// A later request to the same host must dial a fresh upstream connection:
	// the upgraded connection was handed to the relay, so putting it back in
	// the pool would write the next request onto the WebSocket stream.
	secondGuest, secondInterceptorSide := net.Pipe()
	t.Cleanup(func() {
		_ = secondGuest.Close()
		_ = secondInterceptorSide.Close()
	})
	go interceptor.HandleHTTP(secondInterceptorSide, "127.0.0.1", fixture.port)

	secondGuestReader := bufio.NewReader(secondGuest)
	writeUpgradeBytes(t, secondGuest, []byte("GET /after HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"))

	secondUpstream := fixture.accept(t)
	secondUpstreamReader := bufio.NewReader(secondUpstream)
	_, err = http.ReadRequest(secondUpstreamReader)
	require.NoError(t, err, "the second request must arrive on a fresh upstream connection")
	_, err = io.WriteString(secondUpstream, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	require.NoError(t, err)

	resp, err := http.ReadResponse(secondGuestReader, nil)
	require.NoError(t, err, "the second request must still be served after an upgrade")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "ok", string(body))
	assert.Equal(t, int32(2), dials.Load(),
		"the upgraded connection must never be reused for a later request")
}

// TestHTTPInterceptor_UpgradeRelay_HTTP_GuestFrameCoalescedWithHandshake covers
// the mirror buffered-prefix case: a client that flushes its first WebSocket
// frame together with the handshake leaves that frame inside the interceptor's
// guest reader when the 101 is processed. Dropping it makes the server never
// see the client's first message even though the upgrade works.
func TestHTTPInterceptor_UpgradeRelay_HTTP_GuestFrameCoalescedWithHandshake(t *testing.T) {
	fixture := newHTTPUpgradeFixture(t)
	interceptor, _, _ := newUpgradeHTTPInterceptor(t, fixture)

	guestSide, interceptorSide := net.Pipe()
	t.Cleanup(func() {
		_ = guestSide.Close()
		_ = interceptorSide.Close()
	})
	go interceptor.HandleHTTP(interceptorSide, "127.0.0.1", fixture.port)

	guestReader := bufio.NewReader(guestSide)
	// One write: handshake request + the client's first frame.
	writeUpgradeBytes(t, guestSide, append([]byte(httpUpgradeRequestHead), httpUpgradeClientFrame...))

	upstream := fixture.accept(t)
	upstreamReader := bufio.NewReader(upstream)
	req := readUpstreamRequest(t, upstreamReader)
	assert.Equal(t, "websocket", req.Header.Get("Upgrade"),
		"the handshake request must be forwarded before the upgrade")
	writeUpgradeBytes(t, upstream, []byte(httpUpgradeResponseHead))

	head := readUpgradeHead(t, guestReader, guestSide)
	require.Contains(t, head, "101 Switching Protocols")

	assert.Equal(t, httpUpgradeClientFrame,
		readUpgradeBytes(t, upstreamReader, upstream, len(httpUpgradeClientFrame)),
		"the frame coalesced with the guest handshake must reach the upstream")
}
