package net

import (
	"bufio"
	"io"
	"net"
)

// halfCloser is implemented by *net.TCPConn and allows one direction of a
// connection to be shut down while the other keeps flowing, so a half-close can
// be relayed end-to-end.
type halfCloser interface {
	CloseWrite() error
}

// closeWrite propagates a half-close to c: it shuts down only the write side
// when the transport supports it (TCP), otherwise it falls back to closing the
// whole connection (e.g. net.Pipe in tests) so the peer's pending copy unblocks.
func closeWrite(c net.Conn) {
	if cw, ok := c.(halfCloser); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// relayHalfClose copies bytes in both directions between a and b, propagating
// each direction's EOF as a write-side half-close on its destination instead of
// tearing the whole relay down. It returns once BOTH directions have completed,
// so a peer that sends a request and immediately half-closes (FIN) — exactly
// what `echo PAYLOAD | nc HOST PORT` does — still receives the pending response
// from the other direction.
//
// It deliberately never sets a deadline and never cancels the pending
// direction: the first direction to see EOF must not abort the other.
//
// This is the single shared implementation used by the Linux transparent-proxy
// passthrough (proxy.go) and the darwin gVisor passthrough (stack_darwin.go) so
// the two paths cannot drift.
func relayHalfClose(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(b, a)
		closeWrite(b)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(a, b)
		closeWrite(a)
		done <- struct{}{}
	}()

	<-done
	<-done
}

// drainBuffered writes the bytes already sitting in r's buffer to dst without
// reading anything further from the underlying connection.
//
// This matters for a protocol upgrade: http.ReadResponse/http.ReadRequest stop
// at the end of the message they parsed, so whatever the peer wrote after that
// head in the same segment stays inside the bufio.Reader. For a WebSocket
// handshake the upstream's first frame (e.g. session.created) is routinely
// coalesced with the 101 head, and the client's first frame with its request;
// handing the raw connections to a byte relay without draining those buffers
// would silently discard them.
func drainBuffered(dst io.Writer, r *bufio.Reader) error {
	n := r.Buffered()
	if n == 0 {
		return nil
	}
	prefix := make([]byte, n)
	if _, err := io.ReadFull(r, prefix); err != nil {
		return err
	}
	_, err := dst.Write(prefix)
	return err
}

// relayUpgraded turns an already-established, successfully upgraded connection
// (HTTP 101 Switching Protocols) into a transparent byte relay.
//
// The upgrade ends the HTTP semantics of the connection: after the head the
// bytes are no longer messages, so each direction's buffered prefix must be
// forwarded before the raw copy starts, or the first post-upgrade frame in each
// direction is lost. Once both prefixes are delivered it defers to
// relayHalfClose, which propagates each EOF as a write-side half-close and
// returns only after both directions have finished — never setting a deadline
// and never aborting the other direction on the first EOF, because a WebSocket
// peer may half-close while the server keeps sending.
//
// A failed prefix write is ignored: the connection is already broken, and
// relayHalfClose's copies observe the same failure and finish the relay. The
// caller owns both connections; this helper never closes them.
func relayUpgraded(guest net.Conn, guestReader *bufio.Reader, upstream net.Conn, upstreamReader *bufio.Reader) {
	// Upstream first, because the guest is normally already blocked reading the
	// response to its handshake: this delivers the coalesced server frame before
	// anything else. The guest prefix then unblocks the upstream's own read.
	_ = drainBuffered(guest, upstreamReader)
	_ = drainBuffered(upstream, guestReader)

	relayHalfClose(guest, upstream)
}
