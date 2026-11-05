package net

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests qualify the upstreamTLSConfig seam of HTTPInterceptor: the
// production default must keep full chain verification, and an injected seam
// carrying a test CA's RootCAs must be the config actually used for the
// upstream TLS handshake of an intercepted HTTPS session.
//
// The seam exists because HandleHTTPS dials the real upstream with
// tls.Client and default root verification, so without it a test can only
// reach a locally generated certificate by weakening verification — which is
// exactly the production behaviour these tests must not disturb.

// startTLSUpstreamFixture serves a certificate for serverName signed by pool on
// 127.0.0.1. After the handshake it answers the first HTTP request with a small
// 200 response. outcome receives the handshake/request outcome exactly once.
type tlsUpstreamFixture struct {
	addr    string
	port    int
	outcome <-chan error
}

func startTLSUpstreamFixture(t *testing.T, pool *CAPool, serverName string) *tlsUpstreamFixture {
	t.Helper()

	cert, err := pool.GetCertificate(serverName)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	tlsListener := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{*cert},
	})

	outcome := make(chan error, 1)
	go func() {
		conn, acceptErr := tlsListener.Accept()
		if acceptErr != nil {
			outcome <- fmt.Errorf("upstream accept: %w", acceptErr)
			return
		}
		defer conn.Close()

		// Accept on a tls.Listener returns before the handshake, so the
		// handshake error is what proves whether the interceptor trusted the
		// fixture's certificate.
		if handshakeErr := conn.(*tls.Conn).Handshake(); handshakeErr != nil {
			outcome <- fmt.Errorf("upstream TLS handshake: %w", handshakeErr)
			return
		}

		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			outcome <- fmt.Errorf("upstream read request: %w", readErr)
			return
		}
		_ = req.Body.Close()

		_, writeErr := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		outcome <- writeErr
	}()

	return &tlsUpstreamFixture{addr: ln.Addr().String(), port: port, outcome: outcome}
}

// newUpstreamSeamInterceptor returns an interceptor whose policy allows
// serverName, whose upstream dial goes to the fixture and whose upstream TLS
// config comes from seam (nil keeps the production default). dialed receives
// the policy-verified address the interceptor asked to dial.
func newUpstreamSeamInterceptor(t *testing.T, pool *CAPool, serverName, fixtureAddr string, seam func(string) *tls.Config) (*HTTPInterceptor, <-chan string) {
	t.Helper()

	pol := policy.NewEngine(&api.NetworkConfig{AllowedHosts: []string{serverName}})
	interceptor := NewHTTPInterceptor(pol, nil, pool)
	interceptor.upstreamTLSConfig = seam

	dialed := make(chan string, 1)
	interceptor.dial = func(network, addr string) (net.Conn, error) {
		dialed <- addr
		return net.Dial(network, fixtureAddr)
	}
	return interceptor, dialed
}

// awaitOutcome waits for the fixture's single outcome value.
func (f *tlsUpstreamFixture) awaitOutcome(t *testing.T) error {
	t.Helper()

	select {
	case err := <-f.outcome:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("upstream fixture produced no outcome within 10s")
		return nil
	}
}

// requireDialedFixturePort asserts the interceptor dialed the policy-verified
// address for the fixture's port (the fixture listens on 127.0.0.1).
func requireDialedFixturePort(t *testing.T, dialed <-chan string, fixture *tlsUpstreamFixture) {
	t.Helper()

	select {
	case addr := <-dialed:
		assert.True(t, strings.HasSuffix(addr, ":"+strconv.Itoa(fixture.port)),
			"interceptor must dial the fixture port, got %q", addr)
	case <-time.After(10 * time.Second):
		t.Fatal("interceptor never dialed an upstream")
	}
}

// TestDefaultUpstreamTLSConfig_KeepsVerification locks the production default:
// the upstream leg keeps verifying the chain against the host trust store and
// sends the guest's SNI hostname, exactly as the previous inline literal did.
func TestDefaultUpstreamTLSConfig_KeepsVerification(t *testing.T) {
	cfg := defaultUpstreamTLSConfig("api.example.test")

	require.NotNil(t, cfg)
	assert.Equal(t, "api.example.test", cfg.ServerName,
		"the upstream SNI must be the guest's requested hostname")
	assert.False(t, cfg.InsecureSkipVerify,
		"the production upstream config must never skip certificate verification")
	assert.Nil(t, cfg.RootCAs,
		"the production upstream config must use the host trust store, not a test pool")
}

// TestNewHTTPInterceptor_InstallsDefaultUpstreamTLSConfig proves the
// constructor installs the default seam rather than leaving it nil, so a normal
// interceptor resolves to the production config.
func TestNewHTTPInterceptor_InstallsDefaultUpstreamTLSConfig(t *testing.T) {
	interceptor := NewHTTPInterceptor(policy.NewEngine(&api.NetworkConfig{}), nil, nil)

	require.NotNil(t, interceptor.upstreamTLSConfig,
		"NewHTTPInterceptor must install the default upstream TLS config seam")

	cfg := interceptor.upstreamTLSConfigFor("secure.example.test")
	require.NotNil(t, cfg)
	assert.Equal(t, "secure.example.test", cfg.ServerName)
	assert.False(t, cfg.InsecureSkipVerify)
}

// TestHTTPInterceptorUpstreamTLSConfigFor_NilSeamFallsBack proves a zero-value
// interceptor (nil seam) falls back to the production default instead of
// panicking on a nil function call.
func TestHTTPInterceptorUpstreamTLSConfigFor_NilSeamFallsBack(t *testing.T) {
	interceptor := &HTTPInterceptor{}

	var cfg *tls.Config
	require.NotPanics(t, func() {
		cfg = interceptor.upstreamTLSConfigFor("fallback.example.test")
	})

	require.NotNil(t, cfg)
	assert.Equal(t, "fallback.example.test", cfg.ServerName)
	assert.False(t, cfg.InsecureSkipVerify)
}

// TestHTTPInterceptorUpstreamTLSConfigFor_HonorsSeam proves an injected seam is
// actually consulted, not bypassed by the default.
func TestHTTPInterceptorUpstreamTLSConfigFor_HonorsSeam(t *testing.T) {
	called := ""
	interceptor := &HTTPInterceptor{
		upstreamTLSConfig: func(serverName string) *tls.Config {
			called = serverName
			return &tls.Config{ServerName: serverName + ".seam"}
		},
	}

	cfg := interceptor.upstreamTLSConfigFor("seam.example.test")

	assert.Equal(t, "seam.example.test", called, "the seam must receive the SNI hostname")
	require.NotNil(t, cfg)
	assert.Equal(t, "seam.example.test.seam", cfg.ServerName,
		"HandleHTTPS must use the injected config verbatim")
}

// TestHTTPInterceptorHTTPS_UpstreamTLSConfigSeam_TrustsInjectedRootCAs is the
// end-to-end qualification: an intercepted HTTPS session completes its upstream
// TLS handshake against a locally generated certificate only because the
// injected seam supplies that CA as RootCAs.
func TestHTTPInterceptorHTTPS_UpstreamTLSConfigSeam_TrustsInjectedRootCAs(t *testing.T) {
	pool, err := NewCAPool()
	require.NoError(t, err)

	fixture := startTLSUpstreamFixture(t, pool, "localhost")

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pool.CACertPEM()),
		"the test CA must be usable as an upstream root")

	interceptor, dialed := newUpstreamSeamInterceptor(t, pool, "localhost", fixture.addr,
		func(serverName string) *tls.Config {
			return &tls.Config{ServerName: serverName, RootCAs: roots}
		})

	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	go interceptor.HandleHTTPS(server, "localhost", fixture.port)

	// The guest trusts the interceptor's MITM CA (the same pool), so the
	// guest-facing handshake verifies like a real client would.
	guest := tls.Client(client, &tls.Config{ServerName: "localhost", RootCAs: roots})
	require.NoError(t, guest.Handshake(), "guest-facing MITM handshake must succeed")

	_, err = guest.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)

	_ = guest.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(guest), nil)
	require.NoError(t, err, "the intercepted session must relay the upstream response")
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "ok", string(body),
		"the response body must come from the locally generated upstream fixture")

	require.NoError(t, fixture.awaitOutcome(t),
		"the upstream fixture handshake and response must succeed with the injected roots")
	requireDialedFixturePort(t, dialed, fixture)
}

// TestDefaultUpstreamTLSConfig_RejectsUntrustedLocalCA is the control for the
// test above: the production default (host trust store) rejects the very same
// locally generated upstream certificate, so the end-to-end success can only
// come from the injected RootCAs.
func TestDefaultUpstreamTLSConfig_RejectsUntrustedLocalCA(t *testing.T) {
	pool, err := NewCAPool()
	require.NoError(t, err)

	fixture := startTLSUpstreamFixture(t, pool, "localhost")

	raw, err := net.Dial("tcp", fixture.addr)
	require.NoError(t, err)
	defer raw.Close()

	// Drive the handshake with the exact config HandleHTTPS would use when the
	// seam is unset.
	conn := tls.Client(raw, defaultUpstreamTLSConfig("localhost"))
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	handshakeErr := conn.Handshake()
	require.Error(t, handshakeErr,
		"the production default must not trust a certificate outside the host trust store")
	assert.Contains(t, handshakeErr.Error(), "certificate")

	require.Error(t, fixture.awaitOutcome(t),
		"the upstream fixture must observe the aborted handshake")
}

// httpsUpgradeRequestHead is the guest's wss:// handshake request. The
// interceptor routes HandleHTTPS by the ClientHello SNI (not the Host header),
// so the Host here is cosmetic; it is kept realistic.
const httpsUpgradeRequestHead = "GET /realtime HTTP/1.1\r\n" +
	"Host: localhost\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
	"Sec-WebSocket-Version: 13\r\n" +
	"\r\n"

// tlsUpgradeFixture is a TLS upstream whose accepted connections are handed to
// the test, so the test drives the post-upgrade byte stream explicitly. Unlike
// tlsUpstreamFixture (which answers one 200), it must stay in the test's hands:
// the whole point of the upgrade is that the interceptor stops interpreting the
// connection, so the fixture has to write the 101 and its first frame in one
// Write, then read and write raw frames over the same connection.
//
// The listener's certificate is signed by pool, which is also the CA the guest
// trusts for the interceptor's MITM certificate — one pool serves both sides.
type tlsUpgradeFixture struct {
	addr  string
	port  int
	conns chan net.Conn
}

func newTLSUpgradeFixture(t *testing.T, pool *CAPool, serverName string) *tlsUpgradeFixture {
	t.Helper()

	cert, err := pool.GetCertificate(serverName)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	fixture := &tlsUpgradeFixture{
		addr:  ln.Addr().String(),
		port:  port,
		conns: make(chan net.Conn, 4),
	}

	tlsListener := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{*cert},
	})
	go func() {
		for {
			conn, err := tlsListener.Accept()
			if err != nil {
				return
			}
			fixture.conns <- conn
		}
	}()
	return fixture
}

// accept waits for the interceptor's upstream TLS connection. Accept on a
// tls.Listener returns before the handshake, so the handshake runs on the
// fixture's first read.
func (f *tlsUpgradeFixture) accept(t *testing.T) net.Conn {
	t.Helper()

	select {
	case conn := <-f.conns:
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	case <-time.After(5 * time.Second):
		require.Fail(t, "the interceptor never dialed the upstream TLS fixture")
		return nil
	}
}

// newUpgradeHTTPSInterceptor returns a TLS interceptor whose policy allows
// serverName, whose dial seam connects to the fixture, and whose upstream TLS
// config trusts the test CAPool through the seam added for exactly this reason:
// production keeps host-trust-store verification.
func newUpgradeHTTPSInterceptor(t *testing.T, pool *CAPool, serverName string, fixture *tlsUpgradeFixture) (*HTTPInterceptor, chan api.Event) {
	t.Helper()

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pool.CACertPEM()))

	pol := policy.NewEngine(&api.NetworkConfig{AllowedHosts: []string{serverName}})
	events := make(chan api.Event, 8)
	interceptor := NewHTTPInterceptor(pol, events, pool)
	interceptor.upstreamTLSConfig = func(name string) *tls.Config {
		return &tls.Config{ServerName: name, RootCAs: roots}
	}
	interceptor.dial = func(network, _ string) (net.Conn, error) {
		return net.Dial(network, fixture.addr)
	}
	return interceptor, events
}

// TestHTTPInterceptor_UpgradeRelay_HTTPS is the wss:// regression: a 101
// response must turn HandleHTTPS into a transparent byte relay, forwarding the
// head, the frame coalesced with it and every later frame in both directions,
// without closing the idle connection.
//
// Before the upgrade branch existed the handler treated the 101 as a complete
// bodyless exchange and looped back into http.ReadRequest: the head reached the
// guest, the upstream's coalesced frame stayed in serverReader (dropped), and
// the guest's next frame was parsed as an HTTP request line. The socket stayed
// open with no frames moving — the field symptom of a wss:// connection that
// handshakes and then goes silent.
func TestHTTPInterceptor_UpgradeRelay_HTTPS(t *testing.T) {
	pool, err := NewCAPool()
	require.NoError(t, err)

	const serverName = "localhost"

	fixture := newTLSUpgradeFixture(t, pool, serverName)
	interceptor, events := newUpgradeHTTPSInterceptor(t, pool, serverName, fixture)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pool.CACertPEM()))

	guestSide, interceptorSide := net.Pipe()
	t.Cleanup(func() {
		_ = guestSide.Close()
		_ = interceptorSide.Close()
	})
	go interceptor.HandleHTTPS(interceptorSide, "127.0.0.1", fixture.port)

	// The guest trusts the interceptor's MITM CA (the same pool), so the
	// guest-facing handshake verifies like a real client would.
	guest := tls.Client(guestSide, &tls.Config{ServerName: serverName, RootCAs: roots})
	require.NoError(t, guest.Handshake(), "guest-facing MITM handshake must succeed")
	guestReader := bufio.NewReader(guest)

	// HandleHTTPS completes the upstream TLS handshake before it reads the
	// guest's request, and the fixture only drives that handshake when it
	// reads, so the guest write must be concurrent with accepting the
	// upstream connection (net.Pipe writes block until the interceptor reads).
	requestWritten := make(chan error, 1)
	go func() {
		_, writeErr := guest.Write([]byte(httpsUpgradeRequestHead))
		requestWritten <- writeErr
	}()

	upstream := fixture.accept(t)
	upstreamReader := bufio.NewReader(upstream)
	require.NoError(t, upstream.SetReadDeadline(time.Now().Add(5*time.Second)))
	req := readUpstreamRequest(t, upstreamReader)
	_ = upstream.SetReadDeadline(time.Time{})
	require.NoError(t, <-requestWritten)
	assert.Equal(t, "/realtime", req.URL.Path, "the handshake request must be forwarded as-is")
	assert.Equal(t, "websocket", req.Header.Get("Upgrade"))

	// One write: 101 head + the first frame. The frame lands in the
	// interceptor's upstream reader, past the head http.ReadResponse parses.
	writeUpgradeBytes(t, upstream, append([]byte(httpUpgradeResponseHead), httpUpgradeServerFrame...))

	head := readUpgradeHead(t, guestReader, guest)
	assert.Contains(t, head, "101 Switching Protocols", "the guest must see the upgrade status")
	assert.Contains(t, head, "Upgrade: websocket", "the upgrade header must be forwarded")
	assert.Contains(t, head, "Connection: Upgrade", "the connection upgrade token must be forwarded")

	// The coalesced frame must arrive with no guest traffic at all: the client
	// is not obliged to send anything before the server's first message.
	assert.Equal(t, httpUpgradeServerFrame,
		readUpgradeBytes(t, guestReader, guest, len(httpUpgradeServerFrame)),
		"the server frame coalesced with the 101 must reach the guest without client traffic")

	// Client frames after the upgrade are raw bytes, not HTTP requests.
	writeUpgradeBytes(t, guest, httpUpgradeClientFrame)
	assert.Equal(t, httpUpgradeClientFrame,
		readUpgradeBytes(t, upstreamReader, upstream, len(httpUpgradeClientFrame)),
		"the guest's masked frame must reach the upstream byte-for-byte")

	// And the upstream may keep sending.
	writeUpgradeBytes(t, upstream, httpUpgradeServerFrame2)
	assert.Equal(t, httpUpgradeServerFrame2,
		readUpgradeBytes(t, guestReader, guest, len(httpUpgradeServerFrame2)),
		"a frame written by the upstream after the handshake must reach the guest")

	// An idle upgraded connection is normal: the interceptor must not have
	// closed it, so a read times out instead of reporting EOF.
	require.NoError(t, guest.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, err = guestReader.ReadByte()
	var timeoutErr net.Error
	require.ErrorAs(t, err, &timeoutErr, "an idle upgraded connection must stay open, got %v", err)
	assert.True(t, timeoutErr.Timeout(), "expected a read timeout on the idle upgrade, got %v", err)
	_ = guest.SetReadDeadline(time.Time{})

	// Observability must not regress: the upgraded request is still a network
	// event, with the SNI host and the 101 status the upstream returned.
	select {
	case ev := <-events:
		require.NotNil(t, ev.Network, "the upgrade must emit a network event")
		assert.Equal(t, http.StatusSwitchingProtocols, ev.Network.StatusCode,
			"the network event must record the 101 status")
		assert.Equal(t, http.MethodGet, ev.Network.Method)
		assert.Equal(t, serverName, ev.Network.Host)
	case <-time.After(2 * time.Second):
		t.Fatal("no network event was emitted for the upgraded request")
	}
}
