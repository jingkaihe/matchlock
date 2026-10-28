package sandbox

import (
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// relayMethodName maps a relay message type to the human-readable method name
// recorded in exec relay lifecycle records. An unknown type renders as
// "unknown".
func relayMethodName(msgType uint8) string {
	switch msgType {
	case relayMsgExec:
		return "exec"
	case relayMsgExecInteractive:
		return "exec_interactive"
	case relayMsgExecPipe:
		return "exec_pipe"
	case relayMsgPortForward:
		return "port_forward"
	case relayMsgAllowListAdd:
		return "allow_list_add"
	case relayMsgAllowListDelete:
		return "allow_list_delete"
	default:
		return "unknown"
	}
}

// relayPeerID derives the identifier recorded for a relay connection. A Unix
// socket address is a filesystem path and is therefore redacted with the
// configured path mode; other address families (for example the in-memory
// "pipe" transport used by tests) have no path components and are recorded
// verbatim.
func relayPeerID(conn net.Conn, mode observe.PathMode) string {
	if conn == nil {
		return ""
	}
	if addr := conn.RemoteAddr(); addr != nil && addr.String() != "" {
		return redactRelayAddr(addr.String(), mode)
	}
	// An unnamed Unix peer has an empty remote address; the local address (the
	// relay socket path) is the correlatable identity in that case.
	if addr := conn.LocalAddr(); addr != nil {
		return redactRelayAddr(addr.String(), mode)
	}
	return ""
}

func redactRelayAddr(value string, mode observe.PathMode) string {
	if strings.HasPrefix(value, "/") {
		return observe.RedactPath(mode, value)
	}
	return value
}

// relaySession records the lifecycle of one exec relay connection. It is pure
// instrumentation: creating one and emitting its open/close records never
// changes the relay protocol, its deadlines or the errors it returns.
//
// The close record is latched so a single connection can only ever produce one
// session_close. That makes the cancellation watcher and the request handler
// race-free: whichever observes the end of the session first records the
// reason, and the loser is a no-op.
type relaySession struct {
	sink   *observe.Sink
	vmID   string
	peer   string
	method string
	start  time.Time

	closed atomic.Bool
}

// newRelaySession emits the session_open record and returns the tracker for the
// connection. A nil sink (or an instrumented level above debug) makes every
// method a no-op, so call sites need no nil checks.
func (r *ExecRelay) newRelaySession(conn net.Conn, method string) *relaySession {
	if r == nil {
		return nil
	}
	session := &relaySession{
		sink:   r.sink,
		vmID:   r.vmID,
		peer:   relayPeerID(conn, r.pathMode),
		method: method,
		start:  time.Now(),
	}
	session.emitOpen()
	return session
}

func (s *relaySession) enabled() bool {
	return s != nil && s.sink != nil && s.sink.EnabledAt(slog.LevelDebug)
}

func (s *relaySession) emitOpen() {
	if !s.enabled() {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = s.vmID
	event.Side = observe.SideHost
	event.Component = observe.ComponentExecRelay
	event.Event = observe.EventSessionOpen
	event.Session = s.peer
	event.Op = s.method
	s.sink.Emit(event)
}

// finish records the end of the session exactly once. reason is one of the
// observe.Reason* values; cause is the raw error, used only for diagnostics.
func (s *relaySession) finish(reason string, cause error) {
	if s == nil {
		return
	}
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	if !s.enabled() {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = s.vmID
	event.Side = observe.SideHost
	event.Component = observe.ComponentExecRelay
	event.Event = observe.EventSessionClose
	event.Reason = reason
	event.Session = s.peer
	event.Op = s.method
	event.DurMS = float64(time.Since(s.start).Microseconds()) / 1000.0
	event.ErrKind = observe.ErrKind(cause)
	event.ErrOriginal = observe.DescribeError(cause)
	s.sink.Emit(event)
}

// clientDisconnect records that the relay peer dropped the connection. The
// cancellation watchers call it; the returned value is deliberately ignored so
// the existing cancellation semantics are untouched.
func (s *relaySession) clientDisconnect(cause error) {
	s.finish(observe.ReasonClientDisconnect, cause)
}
