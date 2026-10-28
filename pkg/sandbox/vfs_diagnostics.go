package sandbox

import (
	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// Host VFS diagnostic surfaces.
//
// VFSStats and VFSDropSession are the two additive, read-only/diagnostic
// operations behind the vfs_stats and vfs_drop_session JSON-RPC methods. They
// expose the always-on counters and registry populated by the VFS server and
// never change the behaviour of a normal request path: no retries, no new
// timeouts and no change to the errno the guest observes.

// VFSStats is the counter snapshot returned by the vfs_stats diagnostic method.
// It embeds the always-on VFS server counters (requests, errors, per-op and
// per-err_kind counts, session open/lost totals) and adds the event sink's
// dropped-record count, because a full sink queue is itself a diagnostic
// signal (the records were lost, not the operations).
type VFSStats struct {
	vfs.VFSStats
	// Dropped is the number of event records discarded because the sink queue
	// was full. It is zero when no host event sink is attached.
	Dropped uint64 `json:"dropped"`
}

// VFSStats returns the host VFS counter snapshot for this sandbox. It is
// always-on (no logging level required), allocation-bounded and safe to call
// while requests are in flight. A sandbox without a VFS server reports zeroed
// counters.
func (s *Sandbox) VFSStats() VFSStats {
	if s == nil || s.vfsServer == nil {
		return VFSStats{}
	}
	stats := VFSStats{VFSStats: s.vfsServer.Stats()}
	if s.eventSink != nil {
		stats.Dropped = s.eventSink.Stats().Dropped
	}
	return stats
}

// VFSDropSession deliberately closes the host side of the live VFS session
// attributed to the given guest mount path and records the diagnostic close
// reason (observe.ReasonDiagnostic). It is the deterministic trigger used by
// the diagnostic acceptance test; nothing on a normal request path calls it.
//
// Other mounts are unaffected: only the one session attributed to mount is
// closed, and the guest keeps returning the same errno (EIO) for operations on
// that broken mount as it would for any transport failure.
func (s *Sandbox) VFSDropSession(mount string) (vfs.SessionInfo, error) {
	if s == nil || s.vfsServer == nil {
		return vfs.SessionInfo{}, errx.With(vfs.ErrSessionNotFound, ": %s", mount)
	}
	return s.vfsServer.DropSession(mount)
}

// VFSSessions returns the always-on registry snapshot of the host VFS sessions
// tracked for this sandbox (open and recently closed). It is the data source of
// the additive SIGUSR1 diagnostic dump and never mutates session state. A
// sandbox without a VFS server reports no sessions.
func (s *Sandbox) VFSSessions() []vfs.SessionInfo {
	if s == nil || s.vfsServer == nil {
		return nil
	}
	return s.vfsServer.Sessions()
}

// VFSEventSink returns the per-VM host event sink (the
// <vm state dir>/logs/events.jsonl writer) so out-of-band diagnostics such as
// the SIGUSR1 session dump can record into the same timeline as the instrumented
// request path. It is nil when logging is disabled or no sink was created.
func (s *Sandbox) VFSEventSink() *observe.Sink {
	if s == nil {
		return nil
	}
	return s.eventSink
}
