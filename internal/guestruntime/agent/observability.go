//go:build linux

package guestagent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// agentEventLevel gates the agent lifecycle records. They are debug-level
// records: they are emitted next to the agent's existing console lines and are
// only useful when an operator is diagnosing a session.
const agentEventLevel = slog.LevelDebug

// agentEventSink is the process-wide guest-side record sink. A nil sink is a
// complete no-op, so instrumentation can never change agent behaviour. Guest
// records are written to the console (captured into the VM log); there is no
// sink file in the guest.
var agentEventSink atomic.Pointer[observe.Sink]

// agentRelayWriteErrors counts failed writes observed by sendMessage. The agent
// deliberately keeps ignoring those errors (the protocol semantics must not
// change); the counter only makes the loss visible.
var agentRelayWriteErrors atomic.Uint64

// vsockPeer is the peer identity of an accepted agent connection.
type vsockPeer struct {
	CID  uint32
	Port uint32
}

// vsockPeerAddrFn resolves the peer of an accepted fd. It is a variable so
// tests can supply a peer port without a real AF_VSOCK device (unit-test
// sandboxes cannot create vsock sockets).
var vsockPeerAddrFn = vsockPeerAddr

// startAgentEventRecorder installs the production guest recorder: an
// asynchronous, bounded, failure-isolated JSONL writer on stderr. A slow or
// broken console only fills the queue (and increments the dropped/error
// counters); it never blocks or fails an agent operation.
func startAgentEventRecorder() *observe.Sink {
	sink := observe.NewSink(observe.Options{
		Writer: os.Stderr,
		Level:  agentEventLevel,
	})
	agentEventSink.Store(sink)
	return sink
}

// setAgentEventSink installs sink as the process-wide recorder and returns a
// function that restores the previous one. Tests use it to capture records.
func setAgentEventSink(sink *observe.Sink) func() {
	previous := agentEventSink.Swap(sink)
	return func() { agentEventSink.Store(previous) }
}

// setVsockPeerAddrFn overrides the accepted-peer resolver and returns a restore
// function. Tests use it to assert the peer port carried by lifecycle records.
func setVsockPeerAddrFn(fn func(fd int) vsockPeer) func() {
	previous := vsockPeerAddrFn
	vsockPeerAddrFn = fn
	return func() { vsockPeerAddrFn = previous }
}

// emitAgentEvent stamps a guest/agent record and queues it on the recorder. It
// never blocks the caller: the sink only does an atomic level check and a
// bounded ring enqueue.
func emitAgentEvent(event observe.Event) {
	sink := agentEventSink.Load()
	if sink == nil || !sink.EnabledAt(agentEventLevel) {
		return
	}
	event.Side = observe.SideGuest
	event.Component = observe.ComponentAgent
	sink.Emit(event)
}

// vsockPeerAddr resolves the peer cid/port of an accepted fd with a raw
// getpeername(2). Go's syscall.Getpeername has no AF_VSOCK sockaddr mapping (it
// answers EAFNOSUPPORT), so the repo's sockaddrVM layout is used directly, the
// same way the accept path does. An unresolvable peer is reported as the zero
// value rather than an error: instrumentation must never fail an accept.
func vsockPeerAddr(fd int) vsockPeer {
	var addr sockaddrVM
	addrLen := uint32(unsafe.Sizeof(addr))

	_, _, errno := syscall.Syscall(
		syscall.SYS_GETPEERNAME,
		uintptr(fd),
		uintptr(unsafe.Pointer(&addr)),
		uintptr(unsafe.Pointer(&addrLen)),
	)
	if errno != 0 {
		return vsockPeer{}
	}
	if addr.Family != AF_VSOCK {
		// A non-vsock fd (unit tests use AF_UNIX socketpairs) has no vsock
		// address to report; do not reinterpret its bytes.
		return vsockPeer{}
	}
	return vsockPeer{CID: addr.CID, Port: addr.Port}
}

// session renders the peer as the vsock "cid:port" session key shared with the
// host-side VFS records. An unresolved peer renders empty instead of "0:0".
func (p vsockPeer) session() string {
	if p.CID == 0 && p.Port == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", p.CID, p.Port)
}

// vsockListener describes the agent service port that accepted the connection.
func vsockListener(port uint32) string {
	return "vsock:" + strconv.FormatUint(uint64(port), 10)
}

// emitVsockAccept records an accepted agent connection and returns its peer so
// the matching close record correlates on the same session key.
func emitVsockAccept(port uint32, fd int) vsockPeer {
	peer := vsockPeerAddrFn(fd)
	emitAgentEvent(observe.Event{
		Event:    observe.EventSessionOpen,
		Listener: vsockListener(port),
		Session:  peer.session(),
	})
	return peer
}

// emitVsockClose records the single end of an accepted agent connection with
// its classified error. It never changes the caller's error handling.
func emitVsockClose(port uint32, peer vsockPeer, err error) {
	event := observe.Event{
		Event:    observe.EventSessionClose,
		Reason:   observe.ReasonCompleted,
		Listener: vsockListener(port),
		Session:  peer.session(),
	}
	if err != nil {
		event.ErrKind = agentErrKind(err)
		event.ErrOriginal = observe.DescribeError(err)
	}
	emitAgentEvent(event)
}

// agentErrKind classifies an agent error for a record. The agent's own ErrEOF
// sentinel stands in for io.EOF on the raw fd read path; everything else is
// classified by the shared helper.
func agentErrKind(err error) string {
	if errors.Is(err, ErrEOF) {
		return observe.ErrKindEOF
	}
	return observe.ErrKind(err)
}

// execSession records one exec-session lifecycle (start and end) for a
// dispatched workload request. The end record is latched so a handler can
// finish on an early-return path and still emit exactly one end record.
type execSession struct {
	op      string
	command string
	done    atomic.Bool
}

// execOpName maps a request message type to the op name carried by the session
// records.
func execOpName(msgType uint8) string {
	switch msgType {
	case MsgTypeExec:
		return "exec"
	case MsgTypeExecStream:
		return "exec_stream"
	case MsgTypeExecPipe:
		return "exec_pipe"
	case MsgTypeExecTTY:
		return "exec_tty"
	default:
		return "exec"
	}
}

// startExecSession emits the exec-session start record. The command is the
// workload command string the guest is about to run; it contains no file
// contents.
func startExecSession(msgType uint8, command string) *execSession {
	session := &execSession{op: execOpName(msgType), command: command}
	emitAgentEvent(observe.Event{
		Event:   observe.EventOp,
		Reason:  observe.ReasonExecStart,
		Op:      session.op,
		Command: command,
	})
	return session
}

// finish emits the single exec-session end record. A repeated call is a no-op,
// so a deferred finish cannot duplicate a record. exitCode is reported as given
// (0 is a real, successful exit) and err, when non-nil, is classified for the
// record only.
func (s *execSession) finish(exitCode int, err error) {
	if s == nil || !s.done.CompareAndSwap(false, true) {
		return
	}
	code := exitCode
	event := observe.Event{
		Event:    observe.EventOp,
		Reason:   observe.ReasonExecEnd,
		Op:       s.op,
		Command:  s.command,
		ExitCode: &code,
	}
	if err != nil {
		event.ErrKind = agentErrKind(err)
		event.ErrOriginal = observe.DescribeError(err)
	}
	emitAgentEvent(event)
}

// relayWriteErrors returns the number of failed writes sendMessage observed.
func relayWriteErrors() uint64 {
	return agentRelayWriteErrors.Load()
}

// countRelayWriteError records one failed relay write. It is called on the
// ignore-the-error path only, so it cannot change exec semantics.
func countRelayWriteError() {
	agentRelayWriteErrors.Add(1)
}
