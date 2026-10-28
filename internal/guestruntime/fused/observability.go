package guestfused

import (
	"errors"
	"log/slog"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/jingkaihe/matchlock/internal/observe"
)

// fusedEventLevel gates the fused guest records. They are debug-level records
// emitted next to the daemon's existing console lines; an operator reads them
// from the guest console, which the host captures into
// <vm state dir>/logs/vm.log.
const fusedEventLevel = slog.LevelDebug

// fusedEventSink is the process-wide guest-side record sink. A nil sink is a
// complete no-op, so instrumentation can never change fused behaviour.
var fusedEventSink atomic.Pointer[observe.Sink]

// fusedLocalPeerAddrFn resolves the guest-local address of a dialed VFS fd. It
// is a variable so tests can supply a vsock identity without a real AF_VSOCK
// device (unit-test sandboxes use AF_UNIX socketpairs).
var fusedLocalPeerAddrFn = fusedLocalPeerAddr

// fusedLocalCIDFn resolves the guest's own vsock CID from an open fd. It is a
// variable so tests can prove the VMADDR_CID_ANY replacement without a real
// AF_VSOCK device.
var fusedLocalCIDFn = fusedLocalCID

// ioctlVMGetLocalCID is the Linux vsock ioctl IOCTL_VM_SOCKETS_GET_LOCAL_CID,
// _IO(7, 0xb9). A connected client socket reports VMADDR_CID_ANY from
// getsockname(2); this ioctl returns the guest's real CID, which is what the
// host observes as the peer CID of the same connection.
const ioctlVMGetLocalCID = 0x7b9

// fusedCIDDevicePath is the vsock control device. The ioctl is implemented per
// socket on some kernels and only on this device on others: the pinned 6.19.8
// guest kernel returns ENOTTY for the per-socket form (measured on the
// Virtualization.framework backend) while /dev/vsock reports the real CID, so
// both paths are tried before falling back.
const fusedCIDDevicePath = "/dev/vsock"

// fusedOpSlots is the number of OpCode values that get their own error counter.
const fusedOpSlots = int(OpFsyncPath) + 1

const fusedOpNameUnknown = "unknown"

// fusedPeer is one end of a vsock connection.
type fusedPeer struct {
	CID  uint32
	Port uint32
}

// session renders the peer as the vsock "cid:port" key shared with the
// host-side VFS session records. A peer without a resolvable CID falls back to
// the documented port-only form (see observe.SessionKey), and an unresolved peer
// renders empty rather than "0:0".
func (p fusedPeer) session() string {
	return observe.SessionKey(p.CID, p.Port)
}

// fusedLocalPeerAddr resolves the local cid/port of a connected fd with a raw
// getsockname(2). Go's syscall package has no AF_VSOCK sockaddr mapping, so the
// repo's sockaddrVM layout is used directly, the same way the dial path does.
//
// getsockname on a *connected* client socket reports VMADDR_CID_ANY, because the
// kernel only reports the real CID for listening sockets. The local CID is
// therefore resolved separately (see fusedLocalCID); when it cannot be resolved
// the CID stays unknown and observe.SessionKey falls back to the documented
// port-only form, which the host also emits when it cannot determine a CID. A
// non-vsock fd (unit-test socketpairs) yields the zero peer instead of an error:
// instrumentation must never fail a request.
func fusedLocalPeerAddr(fd int) fusedPeer {
	var addr sockaddrVM
	addrLen := uint32(unsafe.Sizeof(addr))

	_, _, errno := syscall.Syscall(
		syscall.SYS_GETSOCKNAME,
		uintptr(fd),
		uintptr(unsafe.Pointer(&addr)),
		uintptr(unsafe.Pointer(&addrLen)),
	)
	if errno != 0 {
		return fusedPeer{}
	}
	if addr.Family != AF_VSOCK {
		return fusedPeer{}
	}
	cid := addr.CID
	if cid == 0 || cid == observe.VMAddrCIDAny {
		cid = fusedLocalCIDFn(fd)
	}
	return fusedPeer{CID: cid, Port: addr.Port}
}

// fusedLocalCID returns the guest's own vsock CID, or 0 when it cannot be
// resolved. It tries the per-socket ioctl (some kernels implement it on a
// connected socket) and then the same ioctl on /dev/vsock (the only supported
// path on the pinned guest kernel); 0 makes the caller use the documented
// port-only session key. It never returns an error: instrumentation must not
// change the request path.
func fusedLocalCID(fd int) uint32 {
	var cid uint32
	if ioctlLocalCID(fd, &cid) == nil && cid != 0 && cid != observe.VMAddrCIDAny {
		return cid
	}

	device, err := os.Open(fusedCIDDevicePath)
	if err != nil {
		return 0
	}
	defer device.Close()
	cid = 0
	if ioctlLocalCID(int(device.Fd()), &cid) != nil || cid == 0 || cid == observe.VMAddrCIDAny {
		return 0
	}
	return cid
}

// ioctlLocalCID issues IOCTL_VM_SOCKETS_GET_LOCAL_CID on fd, writing the CID to
// cid. A non-vsock fd yields ENOTTY, which the caller treats as "try the next
// source".
func ioctlLocalCID(fd int, cid *uint32) error {
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		uintptr(fd),
		uintptr(ioctlVMGetLocalCID),
		uintptr(unsafe.Pointer(cid)),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// newVFSClient builds a client for an already-connected VFS fd and records its
// guest-local session identity. The port is resolved from the connected socket
// (no protocol change): the host observes the same address as the peer of this
// connection, so its session_* records and the guest's records share the
// "cid:port" key.
func newVFSClient(fd int) *VFSClient {
	return &VFSClient{fd: fd, session: fusedLocalPeerAddrFn(fd).session()}
}

// setFusedEventSink installs sink as the process-wide recorder and returns a
// function that restores the previous one. Tests use it to capture records.
func setFusedEventSink(sink *observe.Sink) func() {
	previous := fusedEventSink.Swap(sink)
	return func() { fusedEventSink.Store(previous) }
}

// startFusedEventRecorder installs the production guest recorder: an
// asynchronous, bounded, failure-isolated JSONL writer on the console. A slow or
// broken console only fills the queue (and increments the dropped/error
// counters); it never blocks or fails a filesystem operation.
func startFusedEventRecorder() *observe.Sink {
	sink := observe.NewSink(observe.Options{
		Writer: os.Stderr,
		Level:  fusedEventLevel,
	})
	fusedEventSink.Store(sink)
	return sink
}

// vfsClientStats holds the always-on guest-side counters. They are plain
// atomics (and never copied) so the request path stays cheap even when record
// emission is disabled.
type vfsClientStats struct {
	requests     atomic.Uint64
	errors       atomic.Uint64
	sessionsLost atomic.Uint64
	errorsByOp   [fusedOpSlots]atomic.Uint64
	unknownOp    atomic.Uint64
	lost         atomic.Bool
}

func (s *vfsClientStats) opSlot(op OpCode) *atomic.Uint64 {
	if int(op) < fusedOpSlots {
		return &s.errorsByOp[int(op)]
	}
	return &s.unknownOp
}

// FusedStats is a point-in-time snapshot of the guest VFS client counters. It
// is used for diagnostics and tests; taking it never affects the request path.
type FusedStats struct {
	Requests     uint64
	Errors       uint64
	SessionsLost uint64
	ErrorsByOp   map[string]uint64
}

// Stats returns the current counter snapshot of the client.
func (c *VFSClient) Stats() FusedStats {
	stats := FusedStats{ErrorsByOp: make(map[string]uint64)}
	if c == nil {
		return stats
	}
	stats.Requests = c.stats.requests.Load()
	stats.Errors = c.stats.errors.Load()
	stats.SessionsLost = c.stats.sessionsLost.Load()
	for op := OpCode(0); int(op) < fusedOpSlots; op++ {
		if count := c.stats.errorsByOp[int(op)].Load(); count > 0 {
			stats.ErrorsByOp[fusedOpName(op)] = count
		}
	}
	if count := c.stats.unknownOp.Load(); count > 0 {
		stats.ErrorsByOp[fusedOpNameUnknown] = count
	}
	return stats
}

// fail records a failed VFS request and always returns syscall.EIO, exactly the
// errno the FUSE layer received before this instrumentation existed. The first
// failure in a client's lifetime is loud: it emits one latched session_lost
// record (with the real error kind, the requests seen so far and the failing
// operation) because a lost VFS session used to be invisible. Later failures
// only increment counters, so a broken mount cannot flood the console. Nothing
// here blocks or alters the operation: counters are atomics and the sink is
// asynchronous and failure-isolated.
func (c *VFSClient) fail(op OpCode, ino uint64, err error) syscall.Errno {
	if c != nil {
		c.stats.errors.Add(1)
		c.stats.opSlot(op).Add(1)
		if c.stats.lost.CompareAndSwap(false, true) {
			c.stats.sessionsLost.Add(1)
			c.emitSessionLost(op, ino, err)
		}
		// Keep the guest-local status document current. The first failure
		// transitions it to lost; later ones only refresh the last
		// error/operation and counters. A nil recorder is a no-op.
		c.status.recordFailure(fusedOpName(op), err, c.stats.requests.Load())
	}
	return syscall.EIO
}

// emitSessionLost records the single latched session_lost event for this
// client. It never changes the caller's error handling.
func (c *VFSClient) emitSessionLost(op OpCode, ino uint64, err error) {
	sink := fusedEventSink.Load()
	if sink == nil || !sink.EnabledAt(fusedEventLevel) {
		return
	}
	event := observe.NewEvent(nil)
	event.Side = observe.SideGuest
	event.Component = observe.ComponentFused
	event.Event = observe.EventSessionLost
	event.Session = c.session
	event.Op = fusedOpName(op)
	event.Ino = ino
	event.ErrKind = fusedErrKind(err)
	event.ErrOriginal = observe.DescribeError(err)
	event.Counters = &observe.Counters{
		Requests:     c.stats.requests.Load(),
		Errors:       c.stats.errors.Load(),
		SessionsLost: c.stats.sessionsLost.Load(),
	}
	sink.Emit(event)
}

// fusedErrKind classifies a guest VFS client error for a record. The guest's
// own ErrEOF sentinel stands in for io.EOF on the raw fd read path; everything
// else is classified by the shared helper.
func fusedErrKind(err error) string {
	if errors.Is(err, ErrEOF) {
		return observe.ErrKindEOF
	}
	return observe.ErrKind(err)
}

// fusedOpName returns the stable operation name used in guest records; it
// matches the host-side names so both sides of one session can be compared.
func fusedOpName(op OpCode) string {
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
		return fusedOpNameUnknown
	}
}

// inodeOf returns the go-fuse inode number of a node, or 0 when it is not
// initialized yet. It is nil-safe so a failure on a partially built node can
// still be recorded.
func inodeOf(ie fs.InodeEmbedder) uint64 {
	if ie == nil {
		return 0
	}
	inode := ie.EmbeddedInode()
	if inode == nil {
		return 0
	}
	return inode.StableAttr().Ino
}

// pathIno returns the same synthetic inode the guest exposes for a path. It is
// used by the file-handle operations, which carry a path but no node.
func pathIno(path string) uint64 {
	return inodeForPath(path, false)
}
