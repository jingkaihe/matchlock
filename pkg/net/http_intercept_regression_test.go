package net

import (
	"bufio"
	"crypto/tls"
	"fmt"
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

// These tests lock the non-upgrade behaviour of the HTTP/HTTPS interceptor while
// a 101 relay exists alongside it: an ordinary HTTP/1.1 exchange must still reuse
// its pooled upstream connection, an SSE response must still be forwarded
// incrementally, and an upgrade attempt to a host the policy refuses must still
// be answered with 403 before any upstream contact. They are deliberately
// self-contained (their own fixtures and helpers) so they describe the
// pre-existing contract rather than anything the upgrade work introduced.

// regressionUpstream is a real loopback TCP listener that hands every accepted
// connection to the test. It counts accepts so a test can prove the interceptor
// reused its pooled connection instead of dialing a second one.
type regressionUpstream struct {
	addr    string
	port    int
	conns   chan net.Conn
	accepts atomic.Int32
}

func newRegressionUpstream(t *testing.T) *regressionUpstream {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	upstream := &regressionUpstream{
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
			upstream.accepts.Add(1)
			upstream.conns <- conn
		}
	}()
	return upstream
}

// accept waits for one dialed upstream connection and closes it at test end.
func (u *regressionUpstream) accept(t *testing.T) net.Conn {
	t.Helper()

	select {
	case conn := <-u.conns:
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	case <-time.After(5 * time.Second):
		require.Fail(t, "the interceptor never dialed the upstream fixture")
		return nil
	}
}

// newRegressionInterceptor returns an interceptor whose policy allows loopback
// only and whose dial seam connects to the fixture, counting dials.
func newRegressionInterceptor(t *testing.T, allowedHosts []string, caPool *CAPool, upstream *regressionUpstream) (*HTTPInterceptor, chan api.Event, *atomic.Int32) {
	t.Helper()

	pol := policy.NewEngine(&api.NetworkConfig{AllowedHosts: allowedHosts})
	events := make(chan api.Event, 8)
	interceptor := NewHTTPInterceptor(pol, events, caPool)

	var dials atomic.Int32
	interceptor.dial = func(network, _ string) (net.Conn, error) {
		dials.Add(1)
		if upstream == nil {
			return nil, fmt.Errorf("no upstream fixture in this test")
		}
		return net.Dial(network, upstream.addr)
	}
	return interceptor, events, &dials
}

// newRegressionGuestPipe returns the guest end of the intercepted connection
// and the interceptor end HandleHTTP runs on. Both pipe ends are closed at test
// end; a tls.Conn wrapped around the guest end is never closed (its Close can
// block flushing close_notify into a pipe nobody reads).
func newRegressionGuestPipe(t *testing.T) (guest, interceptorSide net.Conn) {
	t.Helper()

	guest, interceptorSide = net.Pipe()
	t.Cleanup(func() {
		_ = guest.Close()
		_ = interceptorSide.Close()
	})
	return guest, interceptorSide
}

// regressionWrite writes s to conn and clears the write deadline afterwards.
// net.Pipe writes block until the other side reads, so a bounded deadline turns
// a dead relay into a test failure instead of a hung run.
func regressionWrite(t *testing.T, conn net.Conn, s string) {
	t.Helper()

	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(5*time.Second)))
	defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	_, err := io.WriteString(conn, s)
	require.NoError(t, err)
}

// regressionResponse is the part of a response a read helper returns.
type regressionResponse struct {
	StatusCode int
	Body       string
}

// readRegressionResponse consumes one complete HTTP response (head plus
// Content-Length body) from r. r must be the same reader across responses: a
// bufio.Reader over a pipe may hold bytes of the following response.
func readRegressionResponse(t *testing.T, r *bufio.Reader, wire net.Conn) regressionResponse {
	t.Helper()

	require.NoError(t, wire.SetReadDeadline(time.Now().Add(5*time.Second)))
	defer func() { _ = wire.SetReadDeadline(time.Time{}) }()

	resp, err := http.ReadResponse(r, nil)
	require.NoError(t, err, "reading the interceptor's response")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "reading the response body")
	require.NoError(t, resp.Body.Close())
	return regressionResponse{StatusCode: resp.StatusCode, Body: string(body)}
}

// regressionReadEvent consumes one complete server-sent event (lines up to the
// terminating blank line) and returns its joined data payload. Head lines are
// skipped, so it can be called right after the request write: the status line
// and headers are discarded and only the events are returned.
func regressionReadEvent(t *testing.T, r *bufio.Reader, wire net.Conn) string {
	t.Helper()

	require.NoError(t, wire.SetReadDeadline(time.Now().Add(2*time.Second)))
	defer func() { _ = wire.SetReadDeadline(time.Time{}) }()

	var data []string
	for {
		line, err := r.ReadString('\n')
		require.NoError(t, err, "reading an event-stream line")
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if len(data) > 0 {
				return strings.Join(data, "\n")
			}
			// Head/body separator, or a leading blank line.
			continue
		}
		if strings.HasPrefix(trimmed, "data:") {
			data = append(data, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
		}
	}
}

// TestHTTPInterceptor_KeepAliveReusesUpstreamConnection locks the ordinary
// HTTP/1.1 path: two sequential requests on one guest connection with no
// Connection: close on either side must both be served over the SAME upstream
// connection, i.e. HandleHTTP returns the connection to upstreamConnPool and
// pops it again (pkg/net/http.go:277-282).
func TestHTTPInterceptor_KeepAliveReusesUpstreamConnection(t *testing.T) {
	upstream := newRegressionUpstream(t)
	interceptor, _, dials := newRegressionInterceptor(t, []string{"127.0.0.1"}, nil, upstream)

	guest, interceptorSide := newRegressionGuestPipe(t)
	go interceptor.HandleHTTP(interceptorSide, "127.0.0.1", upstream.port)

	guestReader := bufio.NewReader(guest)

	regressionWrite(t, guest, "GET /one HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	upstreamConn := upstream.accept(t)
	upstreamReader := bufio.NewReader(upstreamConn)

	require.NoError(t, upstreamConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	first, err := http.ReadRequest(upstreamReader)
	require.NoError(t, err, "the first request must reach the upstream")
	assert.Equal(t, "/one", first.URL.Path)

	_, err = io.WriteString(upstreamConn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nfirst")
	require.NoError(t, err)

	firstResp := readRegressionResponse(t, guestReader, guest)
	assert.Equal(t, http.StatusOK, firstResp.StatusCode)
	assert.Equal(t, "first", firstResp.Body, "the first body must be relayed intact")

	// No Connection: close on either side, so HandleHTTP pools the upstream
	// connection and the second request must come back on that same conn.
	regressionWrite(t, guest, "GET /two HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	require.NoError(t, upstreamConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	second, err := http.ReadRequest(upstreamReader)
	require.NoError(t, err, "the second request must reuse the pooled upstream connection")
	assert.Equal(t, "/two", second.URL.Path)

	_, err = io.WriteString(upstreamConn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 6\r\n\r\nsecond")
	require.NoError(t, err)

	secondResp := readRegressionResponse(t, guestReader, guest)
	assert.Equal(t, http.StatusOK, secondResp.StatusCode)
	assert.Equal(t, "second", secondResp.Body, "the second body must be relayed intact")

	assert.Equal(t, int32(1), upstream.accepts.Load(),
		"keep-alive must serve both requests over one upstream connection")
	assert.Equal(t, int32(1), dials.Load(),
		"the second request must not open a new upstream connection")
}

// TestHTTPInterceptor_SSEStreamsIncrementally locks the streaming path: a
// text/event-stream response is forwarded chunk by chunk
// (writeResponseHeadersAndStreamBody, pkg/net/http.go:538-571), so the first
// event reaches the guest while the upstream is still holding the second. If
// the interceptor buffered the whole body, this test would block on the first
// event until the fixture's second write was released.
func TestHTTPInterceptor_SSEStreamsIncrementally(t *testing.T) {
	upstream := newRegressionUpstream(t)
	interceptor, _, _ := newRegressionInterceptor(t, []string{"127.0.0.1"}, nil, upstream)

	releaseSecond := make(chan struct{})
	fixtureDone := make(chan struct{})

	guest, interceptorSide := newRegressionGuestPipe(t)
	go interceptor.HandleHTTP(interceptorSide, "127.0.0.1", upstream.port)

	guestReader := bufio.NewReader(guest)
	regressionWrite(t, guest, "GET /events HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	upstreamConn := upstream.accept(t)
	upstreamReader := bufio.NewReader(upstreamConn)
	require.NoError(t, upstreamConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	req, err := http.ReadRequest(upstreamReader)
	require.NoError(t, err, "the SSE request must reach the upstream")
	assert.Equal(t, "/events", req.URL.Path)

	// The fixture holds the second event until the test releases it, which is
	// what makes "the first event arrived early" provable.
	go func() {
		defer close(fixtureDone)
		_, _ = io.WriteString(upstreamConn,
			"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\n\r\ndata: one\n\n")
		<-releaseSecond
		_, _ = io.WriteString(upstreamConn, "data: two\n\n")
		_ = upstreamConn.Close()
	}()

	assert.Equal(t, "one", regressionReadEvent(t, guestReader, guest),
		"the first event must reach the guest before the upstream writes the second")

	// Nothing else may be pending yet: the fixture is still blocked, so a read
	// must time out rather than deliver a buffered second event.
	require.NoError(t, guest.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	_, err = guestReader.ReadString('\n')
	var timeoutErr net.Error
	require.ErrorAs(t, err, &timeoutErr, "the idle event stream must not deliver a second event early, got %v", err)
	assert.True(t, timeoutErr.Timeout(), "expected a read timeout while the upstream holds event two, got %v", err)
	_ = guest.SetReadDeadline(time.Time{})

	close(releaseSecond)

	assert.Equal(t, "two", regressionReadEvent(t, guestReader, guest),
		"the second event must arrive once the upstream writes it")

	select {
	case <-fixtureDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the fixture never finished serving the event stream")
	}

	// The upstream closed the stream, so the interceptor ends the exchange and
	// closes the guest connection: the guest sees EOF, not a hang.
	require.NoError(t, guest.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = guestReader.ReadString('\n')
	require.ErrorIs(t, err, io.EOF, "the guest must see EOF once the event stream ends")
}

// TestHTTPInterceptor_BlockedUpgradeRequestNeverDials locks the policy contract
// for the plaintext path: an upgrade attempt to a host that is not allowlisted
// is refused before any upstream contact, exactly like an ordinary request. The
// upgrade branch must never become a bypass of the allowlist check.
func TestHTTPInterceptor_BlockedUpgradeRequestNeverDials(t *testing.T) {
	const blockedHost = "203.0.113.99"

	interceptor, events, dials := newRegressionInterceptor(t, []string{"127.0.0.1"}, nil, nil)

	guest, interceptorSide := newRegressionGuestPipe(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		interceptor.HandleHTTP(interceptorSide, blockedHost, 80)
	}()

	guestReader := bufio.NewReader(guest)
	regressionWrite(t, guest, "GET /ws HTTP/1.1\r\n"+
		"Host: "+blockedHost+"\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
		"Sec-WebSocket-Version: 13\r\n"+
		"\r\n")

	resp := readRegressionResponse(t, guestReader, guest)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode,
		"a blocked upgrade request must be answered with 403, not upgraded")
	assert.Contains(t, resp.Body, "Blocked by policy")
	assert.Zero(t, dials.Load(), "a blocked upgrade request must never dial upstream")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleHTTP did not return after refusing the upgrade request")
	}

	select {
	case ev := <-events:
		require.NotNil(t, ev.Network, "the refusal must emit a network event")
		assert.True(t, ev.Network.Blocked, "the refusal must be recorded as blocked")
		assert.Equal(t, blockedHost, ev.Network.Host)
	default:
		t.Fatal("no blocked network event was emitted for the upgrade attempt")
	}
}

// TestHTTPInterceptor_BlockedUpgradeRequestNeverDialsHTTPS is the TLS half of
// the policy lock: an upgrade attempt over an intercepted TLS session to a
// non-allowlisted host must never reach the upstream. The HTTPS path answers a
// policy block by closing the guest connection (it writes no 403 on that path),
// so the assertion is that nothing is dialed and no upgrade head is forwarded.
func TestHTTPInterceptor_BlockedUpgradeRequestNeverDialsHTTPS(t *testing.T) {
	const blockedHost = "203.0.113.99"

	caPool, err := NewCAPool()
	require.NoError(t, err)

	interceptor, events, dials := newRegressionInterceptor(t, []string{"127.0.0.1"}, caPool, nil)

	guest, interceptorSide := newRegressionGuestPipe(t)
	// Bound every read/write on this pipe: the interceptor closes it as soon as
	// the policy refuses, and a closed net.Pipe makes SetDeadline itself fail,
	// so the deadline is installed before the handler starts.
	require.NoError(t, guest.SetDeadline(time.Now().Add(5*time.Second)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		interceptor.HandleHTTPS(interceptorSide, blockedHost, 443)
	}()

	tlsGuest := tls.Client(guest, &tls.Config{ServerName: blockedHost, InsecureSkipVerify: true})
	require.NoError(t, tlsGuest.Handshake())

	// The refusal lands before the handler ever reads the request, so the write
	// must run concurrently: net.Pipe writes are synchronous and the
	// interceptor's deferred tls.Conn.Close() would otherwise deadlock with it.
	upgradeRequest := "GET /ws HTTP/1.1\r\n" +
		"Host: " + blockedHost + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"\r\n"
	go func() { _, _ = io.WriteString(tlsGuest, upgradeRequest) }()

	head, err := bufio.NewReader(tlsGuest).ReadString('\n')
	require.Error(t, err, "a blocked TLS upgrade must not receive a relayed response, got %q", head)
	assert.Empty(t, head, "no response head may be forwarded for a blocked TLS upgrade")
	assert.Zero(t, dials.Load(), "a blocked TLS upgrade must never dial upstream")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleHTTPS did not return after refusing the upgrade request")
	}

	select {
	case ev := <-events:
		require.NotNil(t, ev.Network, "the refusal must emit a network event")
		assert.True(t, ev.Network.Blocked, "the refusal must be recorded as blocked")
		assert.Equal(t, blockedHost, ev.Network.Host)
	default:
		t.Fatal("no blocked network event was emitted for the TLS upgrade attempt")
	}
}
