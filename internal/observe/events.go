// Package observe defines the structured event schema, path redaction and
// error classification helpers shared by the host and guest sides of
// matchlock's VFS, exec relay, fused and agent runtimes.
//
// The package is deliberately a leaf: it is platform-neutral (no cgo, no build
// tags) so both host packages (pkg/...) and guest runtimes
// (internal/guestruntime/...) can import it without pulling in a platform
// backend.
//
// Records contain no file contents. Free-form paths must be passed through
// RedactPath before they are placed in an Event field.
package observe

import (
	"encoding/json"
	"time"
)

// Sides identify the origin of an event record.
const (
	SideHost  = "host"
	SideGuest = "guest"
)

// Components identify the subsystem that produced an event record.
const (
	ComponentVFS       = "vfs"
	ComponentExecRelay = "exec_relay"
	ComponentFused     = "fused"
	ComponentAgent     = "agent"
)

// Event names are the documented values for Event.Event.
const (
	EventSessionOpen  = "session_open"
	EventSessionClose = "session_close"
	EventSessionLost  = "session_lost"
	EventOp           = "op"
	EventHookError    = "hook_error"
	EventAcceptError  = "accept_error"
	EventState        = "state"
)

// Reasons describe why a host VFS session ended. They are carried in
// Event.Reason on session_close records.
const (
	ReasonReadHeader = "read_header"
	ReasonReadBody   = "read_body"
	ReasonCBORDecode = "cbor_decode"
	ReasonMarshal    = "marshal"
	ReasonWrite      = "write"
	// ReasonForced marks a session closed on purpose by a diagnostic request
	// (for example the vfs_drop_session debug RPC).
	ReasonForced = "forced"
	// ReasonDiagnostic marks a session closed on purpose by a diagnostic
	// request. It is the close reason VFSServer.DropSession records and is
	// distinct from a peer disconnect or a protocol failure.
	ReasonDiagnostic = "diagnostic"
	// ReasonMount is used on the per-mount startup state records that describe
	// which provider serves which guest path.
	ReasonMount = "mount"
	// ReasonStartup is used on the listener/resource startup state record.
	ReasonStartup = "startup"
	// ReasonClientDisconnect marks an exec relay session whose peer dropped the
	// connection (the cancellation watcher observed EOF/reset).
	ReasonClientDisconnect = "client_disconnect"
	// ReasonCompleted marks an exec relay session that finished normally.
	ReasonCompleted = "completed"
	// ReasonUnknown marks an exec relay session whose first message type was not
	// a known relay method.
	ReasonUnknown = "unknown"
	// ReasonExecStart marks a guest agent exec-session start record (the op
	// record carrying the workload command).
	ReasonExecStart = "exec_start"
	// ReasonExecEnd marks a guest agent exec-session end record (the op record
	// carrying the exit code).
	ReasonExecEnd = "exec_end"
	// ReasonConnectAttempt marks a guest fused failed VFS dial attempt (the
	// state record carrying the attempt number and the dial error).
	ReasonConnectAttempt = "connect_attempt"
	// ReasonConnect marks a successful guest fused VFS dial; the record carries
	// the guest-local vsock session identity.
	ReasonConnect = "connect"
	// ReasonWaitError marks a guest fused FUSE serve loop that returned because
	// of a fatal read error (the record carries the error).
	ReasonWaitError = "wait_error"
	// ReasonWaitUnmount marks a guest fused FUSE serve loop that returned because
	// the daemon requested an unmount.
	ReasonWaitUnmount = "wait_unmount"
	// ReasonWaitStopped marks a guest fused FUSE serve loop that stopped without
	// an error and without a daemon-requested unmount.
	ReasonWaitStopped = "wait_stopped"
	// ReasonExitNormal marks a normal guest fused daemon exit.
	ReasonExitNormal = "exit_normal"
	// ReasonExitError marks a guest fused daemon error exit (the record carries
	// the error).
	ReasonExitError = "exit_error"
	// ReasonHeartbeat marks a periodic counters-only guest fused liveness record.
	ReasonHeartbeat = "heartbeat"
	// ReasonSessionDump marks the per-session state record emitted by the
	// additive SIGUSR1 diagnostic dump of the host VFS session registry.
	ReasonSessionDump = "session_dump"
	// ReasonSessionDumpNoVM marks the single state record emitted when a
	// SIGUSR1 session dump runs without a virtual machine.
	ReasonSessionDumpNoVM = "session_dump_no_vm"
	// ReasonSessionDumpUnsupported marks the single state record emitted when a
	// SIGUSR1 session dump runs against a backend that cannot enumerate its VFS
	// sessions.
	ReasonSessionDumpUnsupported = "session_dump_unsupported"
)

// Clock returns the current time. It is injected so event timestamps are
// deterministic in tests.
type Clock func() time.Time

// Provider describes the backing provider of a mount.
type Provider struct {
	Type string `json:"type,omitempty"`
	Path string `json:"path,omitempty"`
}

// Counters is the counter snapshot embedded in state and session records.
type Counters struct {
	Requests     uint64 `json:"requests,omitempty"`
	Errors       uint64 `json:"errors,omitempty"`
	SessionsOpen uint64 `json:"sessions_open,omitempty"`
	SessionsLost uint64 `json:"sessions_lost,omitempty"`
	Dropped      uint64 `json:"dropped,omitempty"`
}

// Event is the single structured JSONL record schema shared by the host and
// guest sides. Optional fields are omitted so a record only carries the
// context that applies to it.
type Event struct {
	TS        string    `json:"ts"`
	VMID      string    `json:"vm_id,omitempty"`
	Side      string    `json:"side,omitempty"`
	Component string    `json:"component,omitempty"`
	Event     string    `json:"event,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Session   string    `json:"session,omitempty"`
	Mount     string    `json:"mount,omitempty"`
	Provider  *Provider `json:"provider,omitempty"`
	Op        string    `json:"op,omitempty"`
	// Attempt is the 1-based retry number of a guest fused connect attempt.
	Attempt int `json:"attempt,omitempty"`
	// Hook and Phase identify a hook callback (for example the name of the
	// configured interception rule and whether it ran before or after the
	// operation) on hook_error records.
	Hook        string    `json:"hook,omitempty"`
	Phase       string    `json:"phase,omitempty"`
	Ino         uint64    `json:"ino,omitempty"`
	Bytes       int64     `json:"bytes,omitempty"`
	DurMS       float64   `json:"dur_ms,omitempty"`
	ErrKind     string    `json:"err_kind,omitempty"`
	ErrnoMapped int       `json:"errno_mapped,omitempty"`
	ErrOriginal string    `json:"err_original,omitempty"`
	Counters    *Counters `json:"counters,omitempty"`
	// Listener describes the VFS listener kind and address (for example
	// "unix:/Users/alice/..." or "vsock:3:5001") on startup state records.
	Listener string `json:"listener,omitempty"`
	// NOFILELimit/NOFILECurrent are the RLIMIT_NOFILE hard/soft limits and
	// OpenFDs is the process fd count at listener startup. They are diagnostic
	// context only; taking the snapshot never changes a limit.
	NOFILELimit   uint64 `json:"nofile_limit,omitempty"`
	NOFILECurrent uint64 `json:"nofile_cur,omitempty"`
	OpenFDs       int    `json:"open_fds,omitempty"`
	// Path is a request path already passed through RedactPath. It never
	// carries file contents.
	Path string `json:"path,omitempty"`
	// Command is the workload command of a guest exec-session record. It is
	// already part of the exec request (the guest runs it either way) and
	// carries no file contents.
	Command string `json:"command,omitempty"`
	// ExitCode is the workload exit status on a guest exec-session end record.
	// It is a pointer so a successful exit (0) is still present in the record.
	ExitCode *int `json:"exit_code,omitempty"`

	// SessionID is the host VFS registry's internal per-connection identifier on
	// a session_dump state record. Unlike Session it stays unique when two
	// connections share a peer address (for example an unnamed socketpair on
	// macOS).
	SessionID uint64 `json:"session_id,omitempty"`
	// SessionState is the registry state ("open" or "closed") of the dumped VFS
	// session.
	SessionState string `json:"session_state,omitempty"`
	// CloseReason is the recorded close reason of a dumped closed VFS session.
	CloseReason string `json:"close_reason,omitempty"`
	// SessionRequests/SessionErrors are the per-session request counters on a
	// session_dump state record. Counters carries the process-wide snapshot.
	SessionRequests uint64 `json:"session_requests,omitempty"`
	SessionErrors   uint64 `json:"session_errors,omitempty"`
}

// NewEvent returns an Event stamped with the current time from clock, in UTC.
// A nil clock means time.Now.
func NewEvent(clock Clock) Event {
	return Event{TS: Timestamp(clock)}
}

// Timestamp formats the clock's current time as an RFC3339 UTC timestamp.
func Timestamp(clock Clock) string {
	if clock == nil {
		clock = time.Now
	}
	return clock().UTC().Format(time.RFC3339Nano)
}

// MarshalLine renders the event as a single JSON line without a trailing
// newline. JSON encoding escapes any newline inside string fields, so one
// record is always exactly one line.
func (e Event) MarshalLine() ([]byte, error) {
	return json.Marshal(e)
}
