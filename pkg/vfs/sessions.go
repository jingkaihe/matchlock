package vfs

import (
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
)

const (
	// SessionStateOpen marks a VFS session whose connection is still being
	// served.
	SessionStateOpen = "open"
	// SessionStateClosed marks a VFS session whose handler has finished, or
	// that a diagnostic request closed on purpose.
	SessionStateClosed = "closed"

	// maxRetainedClosedSessions bounds the closed-session history kept for
	// diagnostics. Live sessions are never trimmed.
	maxRetainedClosedSessions = 32
)

// mountPathLookup is implemented by providers that can map a guest request path
// to one of their configured guest mount paths. MountRouter implements it. The
// VFS server uses it only to attribute a session to a mount for diagnostics; it
// never changes which provider serves a request, and a provider that does not
// implement it simply yields sessions with an empty mount.
type mountPathLookup interface {
	MountPathForPath(path string) string
}

// SessionInfo is a point-in-time snapshot of one host VFS session. It is the
// shape returned by VFSServer.Sessions and consumed by the diagnostic surfaces
// (SIGUSR1 dump, vfs_stats/vfs_drop_session RPC methods).
type SessionInfo struct {
	// ID is the registry's internal per-connection identifier. Unlike Session
	// it is unique even when two connections share a peer address.
	ID uint64 `json:"id"`
	// Session is the connection-derived peer identity (vsock "cid:port" or a
	// socket path), the same value the session records carry.
	Session string `json:"session,omitempty"`
	// Mount is the guest mount path this connection is attributed to, empty
	// while unattributed or when no configured mount matches.
	Mount string `json:"mount,omitempty"`
	// State is SessionStateOpen or SessionStateClosed.
	State string `json:"state"`
	// OpenedAt is when the connection was accepted (RFC3339 UTC).
	OpenedAt string `json:"opened_at,omitempty"`
	// ClosedAt is when the session ended (RFC3339 UTC), empty while open.
	ClosedAt string `json:"closed_at,omitempty"`
	// CloseReason is the exit reason recorded for a closed session.
	CloseReason string `json:"close_reason,omitempty"`
	// Requests and Errors are the per-session request/failure counters.
	Requests uint64 `json:"requests"`
	Errors   uint64 `json:"errors"`
	// ErrKind/ErrOriginal describe the last error observed for the session: the
	// close cause for a closed session (when there is one), otherwise the last
	// failed request.
	ErrKind     string `json:"err_kind,omitempty"`
	ErrOriginal string `json:"err_original,omitempty"`
	// LastOp is the name of the last failed operation, if any.
	LastOp string `json:"last_op,omitempty"`
}

// vfsSession is one tracked VFS connection. Request/error counters are plain
// atomics so the dispatch path never takes the registry lock in the common
// case; the remaining state is guarded by sessionRegistry.mu.
type vfsSession struct {
	id     uint64
	peer   string
	opened time.Time
	conn   net.Conn

	requests   atomic.Uint64
	errors     atomic.Uint64
	attributed atomic.Bool

	mount        string
	state        string
	closedAt     time.Time
	closeReason  string
	closeErrKind string
	closeErrText string
	lastErrKind  string
	lastErrText  string
	lastOp       string
}

// sessionRegistry tracks live and recently closed VFS connections.
//
// Every mutating operation holds the lock only for a short, bounded slice scan
// or append. Dispatch work that can fail touches it (recordFailure) only after
// an error has already been produced, and mount attribution takes it at most
// once per session, so the request path never blocks on registry bookkeeping.
type sessionRegistry struct {
	mu       sync.Mutex
	nextID   uint64
	sessions []*vfsSession
	open     uint64
	lost     uint64
	clock    func() time.Time
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{clock: time.Now}
}

func (r *sessionRegistry) now() time.Time {
	if r == nil || r.clock == nil {
		return time.Now()
	}
	return r.clock()
}

// register records a newly accepted connection and returns its session entry.
// It never fails: a nil registry (a zero-value VFSServer) simply tracks nothing.
func (r *sessionRegistry) register(conn net.Conn, peer string) *vfsSession {
	if r == nil {
		return nil
	}
	entry := &vfsSession{peer: peer, conn: conn, state: SessionStateOpen}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	entry.id = r.nextID
	entry.opened = r.now()
	r.sessions = append(r.sessions, entry)
	r.open++
	return entry
}

// attribute records the guest mount path for a session's first attributable
// request path. The first successful attribution wins; later calls are cheap
// no-ops. A failure to attribute (no matching mount) leaves the session intact.
func (r *sessionRegistry) attribute(entry *vfsSession, mount string) {
	if r == nil || entry == nil || mount == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry.mount == "" {
		entry.mount = mount
	}
}

// finish marks a session closed, returning the effective close reason and the
// attributed mount. A session that was already closed (for example by
// dropMount) keeps its recorded reason: the deferred handler close must yield
// exactly one close record with the deliberate reason, not the read error the
// forced connection close produced.
func (r *sessionRegistry) finish(entry *vfsSession, reason string, cause error, kindHint string) (closeReason, mount string) {
	if r == nil || entry == nil {
		return reason, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry.state != SessionStateOpen {
		return entry.closeReason, entry.mount
	}
	r.markClosedLocked(entry, reason, cause, kindHint)
	return entry.closeReason, entry.mount
}

// markClosedLocked transitions an open session to closed and updates the
// registry counters. The caller must hold r.mu.
func (r *sessionRegistry) markClosedLocked(entry *vfsSession, reason string, cause error, kindHint string) {
	entry.state = SessionStateClosed
	entry.closedAt = r.now()
	entry.closeReason = reason
	entry.closeErrKind = observe.ErrKindWithHint(cause, kindHint)
	entry.closeErrText = observe.DescribeError(cause)
	entry.conn = nil
	if r.open > 0 {
		r.open--
	}
	r.lost++
	r.trimLocked()
}

// trimLocked drops the oldest closed sessions once the retained history exceeds
// its bound. The caller must hold r.mu.
func (r *sessionRegistry) trimLocked() {
	closed := 0
	for _, entry := range r.sessions {
		if entry.state == SessionStateClosed {
			closed++
		}
	}
	if closed <= maxRetainedClosedSessions {
		return
	}
	excess := closed - maxRetainedClosedSessions
	kept := r.sessions[:0]
	for _, entry := range r.sessions {
		if excess > 0 && entry.state == SessionStateClosed {
			excess--
			continue
		}
		kept = append(kept, entry)
	}
	r.sessions = kept
}

// dropMount closes the host side of the live session attributed to guestPath.
// It marks the session closed with reason synchronously, so callers observe the
// closed state without waiting for the connection handler to notice the closed
// socket. Closing the connection is the only effect on the protocol: the
// handler's next read fails exactly as a peer disconnect would, and its
// requests still fail with the same errno as before.
func (r *sessionRegistry) dropMount(guestPath, reason string) (SessionInfo, bool) {
	if r == nil {
		return SessionInfo{}, false
	}
	r.mu.Lock()
	var target *vfsSession
	for i := len(r.sessions) - 1; i >= 0; i-- {
		entry := r.sessions[i]
		if entry.state == SessionStateOpen && entry.mount == guestPath {
			target = entry
			break
		}
	}
	if target == nil {
		r.mu.Unlock()
		return SessionInfo{}, false
	}
	conn := target.conn
	r.markClosedLocked(target, reason, nil, "")
	info := target.infoLocked()
	r.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	return info, true
}

// recordRequest counts one dispatched request for the session. It is
// allocation-free and lock-free.
func (r *sessionRegistry) recordRequest(entry *vfsSession) {
	if r == nil || entry == nil {
		return
	}
	entry.requests.Add(1)
}

// recordFailure counts a failed request and remembers its classification and
// operation name for the session snapshot. It is only called for failures, so
// the successful request path stays lock-free.
func (r *sessionRegistry) recordFailure(entry *vfsSession, op, kind, original string) {
	if r == nil || entry == nil {
		return
	}
	entry.errors.Add(1)

	r.mu.Lock()
	defer r.mu.Unlock()
	if entry.state != SessionStateOpen {
		return
	}
	entry.lastErrKind = kind
	entry.lastErrText = original
	entry.lastOp = op
}

// counters returns the live session gauge and the cumulative lost-session
// count.
func (r *sessionRegistry) counters() (open, lost uint64) {
	if r == nil {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open, r.lost
}

// snapshot returns a copy of every tracked session in registration order.
func (r *sessionRegistry) snapshot() []SessionInfo {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	infos := make([]SessionInfo, 0, len(r.sessions))
	for _, entry := range r.sessions {
		infos = append(infos, entry.infoLocked())
	}
	return infos
}

// infoLocked builds the snapshot for one session. The caller must hold r.mu.
func (s *vfsSession) infoLocked() SessionInfo {
	info := SessionInfo{
		ID:          s.id,
		Session:     s.peer,
		Mount:       s.mount,
		State:       s.state,
		Requests:    s.requests.Load(),
		Errors:      s.errors.Load(),
		CloseReason: s.closeReason,
		ErrKind:     s.lastErrKind,
		ErrOriginal: s.lastErrText,
		LastOp:      s.lastOp,
	}
	if !s.opened.IsZero() {
		info.OpenedAt = s.opened.UTC().Format(time.RFC3339Nano)
	}
	if s.state == SessionStateClosed {
		if !s.closedAt.IsZero() {
			info.ClosedAt = s.closedAt.UTC().Format(time.RFC3339Nano)
		}
		if s.closeErrKind != "" {
			info.ErrKind = s.closeErrKind
			info.ErrOriginal = s.closeErrText
		}
	}
	return info
}

// Sessions returns a snapshot of every tracked host VFS session (open and
// recently closed). It is always-on and never requires event logging, and it
// never mutates session state.
func (s *VFSServer) Sessions() []SessionInfo {
	if s == nil {
		return nil
	}
	return s.sessions.snapshot()
}

// SessionCounters returns the number of currently open sessions and the
// cumulative number of closed (lost) sessions.
func (s *VFSServer) SessionCounters() (open, lost uint64) {
	if s == nil {
		return 0, 0
	}
	return s.sessions.counters()
}

// DropSession closes the host side of the live VFS session attributed to
// guestPath and records observe.ReasonDiagnostic as its close reason. It is the
// diagnostic primitive used by the vfs_drop_session debug RPC method.
//
// It returns ErrSessionNotFound when no open session is attributed to that
// guest mount path. Other sessions, and every normal request path, are
// unaffected: a drop only happens when it is asked for explicitly.
func (s *VFSServer) DropSession(guestPath string) (SessionInfo, error) {
	return s.dropSession(guestPath, observe.ReasonDiagnostic)
}

// dropSession is DropSession with an explicit close reason, used by tests.
func (s *VFSServer) dropSession(guestPath, reason string) (SessionInfo, error) {
	if s == nil {
		return SessionInfo{}, ErrSessionNotFound
	}
	cleaned := filepath.Clean(guestPath)
	if info, ok := s.sessions.dropMount(cleaned, reason); ok {
		return info, nil
	}
	return SessionInfo{}, errx.With(ErrSessionNotFound, ": %s", cleaned)
}
