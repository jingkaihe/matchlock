package vfs

import (
	"log/slog"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// opCodeSlots is the number of known OpCode values that get their own counter
// slot. Opcodes outside that range are counted as "unknown".
const opCodeSlots = int(OpFsyncPath) + 1

// opSuccessSampleEvery bounds the volume of successful op records even when
// debug logging is enabled: the first success and every opSuccessSampleEvery-th
// success after it are recorded. Failures are always recorded.
const opSuccessSampleEvery = 64

const (
	opNameUnknown = "unknown"

	pathModePrefix int32 = iota
	pathModeFull
	pathModeHash
)

// opCounter holds the always-on per-op counters. They are plain atomics so the
// request path stays cheap even when event logging is disabled.
type opCounter struct {
	requests atomic.Uint64
	errors   atomic.Uint64
}

// errKindCounters holds the always-on per-err_kind failure counters.
type errKindCounters struct {
	eof        atomic.Uint64
	econnreset atomic.Uint64
	epipe      atomic.Uint64
	emfile     atomic.Uint64
	enospc     atomic.Uint64
	cbor       atomic.Uint64
	write      atomic.Uint64
	read       atomic.Uint64
	other      atomic.Uint64
}

func (e *errKindCounters) slot(kind string) *atomic.Uint64 {
	switch kind {
	case observe.ErrKindEOF:
		return &e.eof
	case observe.ErrKindECONNRESET:
		return &e.econnreset
	case observe.ErrKindEPIPE:
		return &e.epipe
	case observe.ErrKindEMFILE:
		return &e.emfile
	case observe.ErrKindENOSPC:
		return &e.enospc
	case observe.ErrKindCBOR:
		return &e.cbor
	case observe.ErrKindWrite:
		return &e.write
	case observe.ErrKindRead:
		return &e.read
	default:
		return &e.other
	}
}

func (e *errKindCounters) increment(kind string) {
	e.slot(kind).Add(1)
}

func (e *errKindCounters) snapshot() map[string]uint64 {
	snapshot := make(map[string]uint64)
	for _, entry := range []struct {
		kind    string
		counter *atomic.Uint64
	}{
		{observe.ErrKindEOF, &e.eof},
		{observe.ErrKindECONNRESET, &e.econnreset},
		{observe.ErrKindEPIPE, &e.epipe},
		{observe.ErrKindEMFILE, &e.emfile},
		{observe.ErrKindENOSPC, &e.enospc},
		{observe.ErrKindCBOR, &e.cbor},
		{observe.ErrKindWrite, &e.write},
		{observe.ErrKindRead, &e.read},
		{observe.ErrKindOther, &e.other},
	} {
		if count := entry.counter.Load(); count > 0 {
			snapshot[entry.kind] = count
		}
	}
	return snapshot
}

// OpStats is the per-op counter snapshot for one VFS operation.
type OpStats struct {
	Requests uint64 `json:"requests"`
	Errors   uint64 `json:"errors"`
}

// VFSStats is a point-in-time snapshot of the host VFS server counters. It is
// always-on (no logging level required) and is safe to read while requests are
// in flight. Later diagnostic surfaces (the vfs_stats RPC method) return the
// same shape.
type VFSStats struct {
	Requests     uint64             `json:"requests"`
	Errors       uint64             `json:"errors"`
	SessionsOpen uint64             `json:"sessions_open"`
	SessionsLost uint64             `json:"sessions_lost"`
	Ops          map[string]OpStats `json:"ops,omitempty"`
	ErrorsByKind map[string]uint64  `json:"errors_by_kind,omitempty"`
}

// SetPathMode configures how request paths are rendered in op records. The
// default is observe.PathModePrefix, so an unconfigured server never emits a
// full absolute path. It does not affect protocol behaviour.
func (s *VFSServer) SetPathMode(mode observe.PathMode) {
	if s == nil {
		return
	}
	switch mode {
	case observe.PathModeFull:
		s.pathMode.Store(pathModeFull)
	case observe.PathModeHash:
		s.pathMode.Store(pathModeHash)
	default:
		s.pathMode.Store(pathModePrefix)
	}
}

func (s *VFSServer) currentPathMode() observe.PathMode {
	if s == nil {
		return observe.DefaultPathMode
	}
	switch s.pathMode.Load() {
	case pathModeFull:
		return observe.PathModeFull
	case pathModeHash:
		return observe.PathModeHash
	default:
		return observe.PathModePrefix
	}
}

// opTrace records the underlying error of a failed dispatch so the op record
// can carry it. It deliberately has no influence on the response: fail and
// failErrno build byte-identical responses to the pre-instrumentation code.
type opTrace struct {
	cause error
}

func (t *opTrace) fail(err error) *VFSResponse {
	if t != nil {
		t.cause = err
	}
	return &VFSResponse{Err: errnoFromError(err)}
}

func (t *opTrace) failErrno(errno syscall.Errno) *VFSResponse {
	if t != nil {
		t.cause = errno
	}
	return &VFSResponse{Err: -int32(errno)}
}

// dispatch executes a VFS request without a session identity. It is the entry
// point used by tests and by any caller that does not know the connection.
func (s *VFSServer) dispatch(req *VFSRequest) *VFSResponse {
	return s.dispatchForSession("", nil, req)
}

// dispatchForSession executes a request and records its per-op counters and
// (optionally) its op event. The returned response is exactly what
// dispatchRequest produced; instrumentation never alters it. A nil entry (the
// no-connection test path) simply skips the per-session counters.
func (s *VFSServer) dispatchForSession(session string, entry *vfsSession, req *VFSRequest) *VFSResponse {
	resp, _ := s.dispatchTraced(session, entry, req)
	return resp
}

// dispatchTraced executes a request and returns the response together with the
// underlying provider error (nil on success). The response is exactly what
// dispatchRequest produced; the error is exposed only for diagnostics such as
// the mount probe.
func (s *VFSServer) dispatchTraced(session string, entry *vfsSession, req *VFSRequest) (*VFSResponse, error) {
	trace := &opTrace{}
	start := time.Now()
	s.sessions.recordRequest(entry)
	resp := s.dispatchRequest(req, trace)
	s.recordOp(session, entry, req, resp, trace.cause, time.Since(start))
	return resp, trace.cause
}

// recordOp updates the always-on counters for a request and emits an op event
// when the sink level permits it. Failures are always recorded; successes are
// sampled and only at debug level. It never returns an error and never blocks
// on I/O (the sink enqueues).
func (s *VFSServer) recordOp(session string, entry *vfsSession, req *VFSRequest, resp *VFSResponse, cause error, dur time.Duration) {
	if s == nil || req == nil {
		return
	}
	if resp == nil {
		resp = &VFSResponse{}
	}

	name := opName(req.Op)
	slot := opCounterSlot(req.Op)
	if slot >= 0 {
		s.opCounters[slot].requests.Add(1)
	} else {
		s.unknownOpCounters.requests.Add(1)
	}
	s.totalRequests.Add(1)

	failed := resp.Err != 0
	kind, original := "", ""
	if failed {
		if slot >= 0 {
			s.opCounters[slot].errors.Add(1)
		} else {
			s.unknownOpCounters.errors.Add(1)
		}
		s.totalErrors.Add(1)
		kind, original = classifyVFSFailure(resp.Err, cause)
		s.errorsByKind.increment(kind)
		s.sessions.recordFailure(entry, name, kind, original)
	}

	if !s.shouldRecordOp(failed) {
		return
	}

	event := observe.NewEvent(nil)
	event.VMID = s.currentVMID()
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventOp
	event.Session = session
	event.Op = name
	event.Path = observe.RedactPath(s.currentPathMode(), req.Path)
	event.Ino = opInode(resp)
	event.Bytes = opBytes(req, resp)
	event.DurMS = float64(dur) / float64(time.Millisecond)
	if failed {
		event.ErrnoMapped = int(resp.Err)
		event.ErrKind = kind
		event.ErrOriginal = original
	}
	event.Counters = s.sessionCounters()

	s.eventSink().Emit(event)
}

// shouldRecordOp decides whether an op event is built. It is a couple of
// atomic loads when the sink is off or at info level; failures are recorded
// whenever the sink is enabled, successes only at debug level and sampled.
func (s *VFSServer) shouldRecordOp(failed bool) bool {
	sink := s.eventSink()
	if sink == nil {
		return false
	}
	if failed {
		return sink.Enabled()
	}
	if !sink.EnabledAt(slog.LevelDebug) {
		return false
	}
	seq := s.opSampleSeq.Add(1)
	return (seq-1)%opSuccessSampleEvery == 0
}

// Stats returns a snapshot of the always-on VFS counters.
func (s *VFSServer) Stats() VFSStats {
	if s == nil {
		return VFSStats{}
	}

	stats := VFSStats{
		Requests:     s.totalRequests.Load(),
		Errors:       s.totalErrors.Load(),
		Ops:          make(map[string]OpStats),
		ErrorsByKind: s.errorsByKind.snapshot(),
	}
	stats.SessionsOpen, stats.SessionsLost = s.sessions.counters()
	for code := OpCode(0); int(code) < opCodeSlots; code++ {
		requests := s.opCounters[code].requests.Load()
		errors := s.opCounters[code].errors.Load()
		if requests == 0 && errors == 0 {
			continue
		}
		stats.Ops[opName(code)] = OpStats{Requests: requests, Errors: errors}
	}
	if requests, errors := s.unknownOpCounters.requests.Load(), s.unknownOpCounters.errors.Load(); requests > 0 || errors > 0 {
		stats.Ops[opNameUnknown] = OpStats{Requests: requests, Errors: errors}
	}
	return stats
}

// classifyVFSFailure yields the diagnostic err_kind and err_original text for a
// failed request. It is used only for logging/counters: the mapped errno
// returned to the guest is computed by errnoFromError and never adjusted here.
func classifyVFSFailure(mapped int32, cause error) (kind, original string) {
	if cause == nil {
		return observe.ErrKindOther, observe.FormatErrnoMapping(mapped, nil)
	}
	return observe.ErrKind(cause), observe.FormatErrnoMapping(mapped, cause)
}

func opCounterSlot(op OpCode) int {
	if int(op) < opCodeSlots {
		return int(op)
	}
	return -1
}

// opName returns the stable, human-readable name used in records and counters.
func opName(op OpCode) string {
	switch op {
	case OpLookup:
		return "lookup"
	case OpGetattr:
		return "getattr"
	case OpSetattr:
		return "setattr"
	case OpRead:
		return "read"
	case OpWrite:
		return "write"
	case OpCreate:
		return "create"
	case OpMkdir:
		return "mkdir"
	case OpUnlink:
		return "unlink"
	case OpRmdir:
		return "rmdir"
	case OpRename:
		return "rename"
	case OpOpen:
		return "open"
	case OpRelease:
		return "release"
	case OpReaddir:
		return "readdir"
	case OpFsync:
		return "fsync"
	case OpMkdirAll:
		return "mkdir_all"
	case OpTruncate:
		return "truncate"
	case OpSymlink:
		return "symlink"
	case OpReadlink:
		return "readlink"
	case OpLink:
		return "link"
	case OpFsyncPath:
		return "fsync_path"
	default:
		return opNameUnknown
	}
}

// opInode returns the inode of a stat-carrying response, if any.
func opInode(resp *VFSResponse) uint64 {
	if resp == nil || resp.Stat == nil {
		return 0
	}
	return resp.Stat.Ino
}

// opBytes counts bytes moved by an operation. It records only lengths, never
// file contents.
func opBytes(req *VFSRequest, resp *VFSResponse) int64 {
	if req == nil {
		return 0
	}
	switch req.Op {
	case OpWrite:
		return int64(len(req.Data))
	case OpRead, OpReadlink:
		if resp == nil {
			return 0
		}
		return int64(len(resp.Data))
	case OpReaddir:
		if resp == nil {
			return 0
		}
		return int64(len(resp.Entries))
	}
	return 0
}
