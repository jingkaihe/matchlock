package vfs

import (
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/fxamacker/cbor/v2"

	"github.com/jingkaihe/matchlock/internal/observe"
)

type OpCode uint8

const (
	OpLookup OpCode = iota
	OpGetattr
	OpSetattr
	OpRead
	OpWrite
	OpCreate
	OpMkdir
	OpUnlink
	OpRmdir
	OpRename
	OpOpen
	OpRelease
	OpReaddir
	OpFsync
	OpMkdirAll
	OpTruncate
	OpSymlink
	OpReadlink
	OpLink
	OpFsyncPath
)

type VFSRequest struct {
	Op      OpCode `cbor:"op"`
	Path    string `cbor:"path,omitempty"`
	NewPath string `cbor:"new_path,omitempty"`
	Handle  uint64 `cbor:"fh,omitempty"`
	Offset  int64  `cbor:"off,omitempty"`
	Size    uint32 `cbor:"sz,omitempty"`
	Data    []byte `cbor:"data,omitempty"`
	Flags   uint32 `cbor:"flags,omitempty"`
	Mode    uint32 `cbor:"mode,omitempty"`
	UID     uint32 `cbor:"uid,omitempty"`
	GID     uint32 `cbor:"gid,omitempty"`
}

type VFSResponse struct {
	Err     int32         `cbor:"err"`
	Stat    *VFSStat      `cbor:"stat,omitempty"`
	Data    []byte        `cbor:"data,omitempty"`
	Written uint32        `cbor:"written,omitempty"`
	Handle  uint64        `cbor:"fh,omitempty"`
	Entries []VFSDirEntry `cbor:"entries,omitempty"`
}

type VFSStat struct {
	Size    int64  `cbor:"size"`
	Mode    uint32 `cbor:"mode"`
	ModTime int64  `cbor:"mtime"`
	IsDir   bool   `cbor:"is_dir"`
	Ino     uint64 `cbor:"ino,omitempty"`
	UID     uint32 `cbor:"uid,omitempty"`
	GID     uint32 `cbor:"gid,omitempty"`
}

type VFSDirEntry struct {
	Name  string `cbor:"name"`
	IsDir bool   `cbor:"is_dir"`
	Mode  uint32 `cbor:"mode"`
	Size  int64  `cbor:"size"`
	Ino   uint64 `cbor:"ino,omitempty"`
}

type openHandle struct {
	handle     Handle
	appendMode bool
}

const (
	linuxOpenReadOnly  = 0
	linuxOpenWriteOnly = 1
	linuxOpenReadWrite = 2
	linuxOpenAccess    = 3
	linuxOpenCreate    = 0x40
	linuxOpenExclusive = 0x80
	linuxOpenTruncate  = 0x200
	linuxOpenAppend    = 0x400
)

func linuxOpenFlagsToHost(flags uint32) int {
	var hostFlags int

	switch flags & linuxOpenAccess {
	case linuxOpenWriteOnly:
		hostFlags |= os.O_WRONLY
	case linuxOpenReadWrite:
		hostFlags |= os.O_RDWR
	default:
		hostFlags |= os.O_RDONLY
	}

	if flags&linuxOpenAppend != 0 {
		hostFlags |= os.O_APPEND
	}
	if flags&linuxOpenCreate != 0 {
		hostFlags |= os.O_CREATE
	}
	if flags&linuxOpenExclusive != 0 {
		hostFlags |= os.O_EXCL
	}
	if flags&linuxOpenTruncate != 0 {
		hostFlags |= os.O_TRUNC
	}

	return hostFlags
}

func linuxOpenFlagsAppend(flags uint32) bool {
	return flags&linuxOpenAppend != 0
}

func linuxOpenFlagsToHostCreate(flags uint32) int {
	hostFlags := linuxOpenFlagsToHost(flags) | os.O_CREATE | os.O_TRUNC
	if hostFlags&(os.O_WRONLY|os.O_RDWR) == 0 {
		hostFlags |= os.O_RDWR
	}
	return hostFlags
}

type VFSServer struct {
	provider Provider
	handles  sync.Map
	nextFH   uint64
	sink     atomic.Pointer[observe.Sink]
	vmID     atomic.Pointer[string]

	// sessionObserver is an optional callback invoked after a connection is
	// registered, after its first mount attribution and after it has been marked
	// closed. The sandbox uses it to persist its host VFS status document at
	// session transitions. A nil observer (the default) is a no-op, so an
	// unconfigured server behaves exactly as before.
	sessionObserver atomic.Pointer[func()]

	// sessions tracks live (and recently closed) connections so diagnostic
	// surfaces can enumerate them. It is always-on and independent of the
	// event sink.
	sessions *sessionRegistry

	// Always-on per-op instrumentation. The counters are plain atomics so the
	// request path stays cheap when event logging is disabled.
	opCounters        [opCodeSlots]opCounter
	unknownOpCounters opCounter
	totalRequests     atomic.Uint64
	totalErrors       atomic.Uint64
	errorsByKind      errKindCounters
	opSampleSeq       atomic.Uint64
	pathMode          atomic.Int32
}

func NewVFSServer(provider Provider) *VFSServer {
	return &VFSServer{provider: provider, sessions: newSessionRegistry()}
}

// SetEventSink attaches the structured event sink used to record VFS session
// lifecycle events. It is optional: a nil sink (the default) turns all event
// emission into a no-op, and a nil *observe.Sink is itself a valid no-op
// receiver. Setting a sink never changes the protocol behaviour of the server.
func (s *VFSServer) SetEventSink(sink *observe.Sink) {
	if s == nil {
		return
	}
	s.sink.Store(sink)
}

// SetVMID attaches the VM identity used on event records. It is optional;
// setting it never changes protocol behaviour and an empty value simply omits
// the vm_id field.
func (s *VFSServer) SetVMID(vmID string) {
	if s == nil {
		return
	}
	value := vmID
	s.vmID.Store(&value)
}

// SetSessionObserver registers an optional callback invoked after a VFS session
// is registered, after its first mount attribution and after it closes. It
// exists so diagnostic surfaces (for example the persisted host status file)
// can refresh themselves at session transitions without polling.
//
// The callback runs on the connection handler goroutine, outside any registry
// lock, and a panic inside it is recovered: instrumentation must never change
// connection behaviour. Passing nil detaches it again.
func (s *VFSServer) SetSessionObserver(observer func()) {
	if s == nil {
		return
	}
	if observer == nil {
		s.sessionObserver.Store(nil)
		return
	}
	s.sessionObserver.Store(&observer)
}

// notifySessionChange invokes the optional session observer. It never panics
// and never changes a return value.
func (s *VFSServer) notifySessionChange() {
	if s == nil {
		return
	}
	observer := s.sessionObserver.Load()
	if observer == nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		(*observer)()
	}()
}

// currentVMID returns the configured VM identity, or "" when unset.
func (s *VFSServer) currentVMID() string {
	if s == nil {
		return ""
	}
	if value := s.vmID.Load(); value != nil {
		return *value
	}
	return ""
}

// Serve accepts VFS connections until the listener fails. An accept error is
// recorded through the optional event sink before it is returned, so the
// failure that used to be silent is diagnosable. The control flow and return
// value are unchanged: this is instrumentation only.
func (s *VFSServer) Serve(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.emitAcceptError(err)
			}
			return err
		}
		go s.HandleConnection(conn)
	}
}

// HandleConnection handles a single VFS connection. Exported for use by platform-specific backends.
//
// The five failure paths below used to return silently. They now also feed the
// optional event sink a session_open record and exactly one session_close
// record carrying the exit reason and the original error. That is pure
// instrumentation: the control flow, the request/response protocol and the
// returned values of this function are unchanged.
func (s *VFSServer) HandleConnection(conn net.Conn) {
	defer conn.Close()

	session := connSessionID(conn)
	entry := s.sessions.register(conn, session)
	s.emitSessionOpen(session)
	s.notifySessionChange()

	// exitReason/exitErr are set by whichever failure path returns, so the
	// deferred close record explains why the session ended. The deferred
	// closure is guarded so a session can only ever produce one close record.
	// A diagnostic drop (DropSession) marks the session closed with its own
	// reason first; finish then reports that recorded reason instead of the
	// read error the forced socket close causes.
	exitReason := observe.ReasonReadHeader
	var exitErr error
	var exitKindHint string
	closeRecorded := false
	defer func() {
		if closeRecorded {
			return
		}
		closeRecorded = true
		reason, mount := s.sessions.finish(entry, exitReason, exitErr, exitKindHint)
		s.emitSessionClose(session, mount, reason, exitErr, exitKindHint)
		s.notifySessionChange()
	}()

	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			exitReason, exitErr = observe.ReasonReadHeader, err
			return
		}
		msgLen := binary.BigEndian.Uint32(lenBuf[:])

		msgBuf := make([]byte, msgLen)
		if _, err := io.ReadFull(conn, msgBuf); err != nil {
			exitReason, exitErr = observe.ReasonReadBody, err
			return
		}

		var req VFSRequest
		if err := cbor.Unmarshal(msgBuf, &req); err != nil {
			exitReason, exitErr, exitKindHint = observe.ReasonCBORDecode, err, observe.ErrKindCBOR
			return
		}

		if s.attributeSession(entry, &req) {
			s.notifySessionChange()
		}
		resp := s.dispatchForSession(session, entry, &req)

		respBuf, err := cbor.Marshal(resp)
		if err != nil {
			exitReason, exitErr, exitKindHint = observe.ReasonMarshal, err, observe.ErrKindCBOR
			return
		}

		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(respBuf)))
		if _, err := conn.Write(lenBuf[:]); err != nil {
			exitReason, exitErr, exitKindHint = observe.ReasonWrite, err, observe.ErrKindWrite
			return
		}
		if _, err := conn.Write(respBuf); err != nil {
			exitReason, exitErr, exitKindHint = observe.ReasonWrite, err, observe.ErrKindWrite
			return
		}
	}
}

// vfsPeerPortConn is the optional peer-port capability of a backend connection.
// Virtualization.framework's vz.VirtioSocketConnection implements it: its
// LocalAddr/RemoteAddr delegate to an internal unnamed AF_UNIX socketpair, so
// only the exposed virtio ports identify the guest peer.
type vfsPeerPortConn interface {
	SourcePort() uint32
	DestinationPort() uint32
}

// vfsVZGuestCID is the guest CID Virtualization.framework does not expose.
// Virtualization.framework has no CID concept, so the guest's own CID on this
// platform is the fixed 3; pin it here (next to the peer-port path that needs
// it) and let the acceptance correlation assertion fail loudly if it changes.
const vfsVZGuestCID uint32 = 3

// connSessionID derives the session identifier recorded for a VFS connection.
//
// The identifier is what lets a host session_close record and a guest
// session_lost record for the same connection be joined, so it must be derived
// from the real peer. Backend connection types that expose the virtio peer
// ports (Virtualization.framework) are handled first, because their net.Addr
// values are an unnamed socketpair and yield the empty string. Otherwise the
// AF_VSOCK/Unix address path is used: it yields the correlatable "cid:port" or
// socket path for the linux/QEMU backends.
//
// An empty or nil address String() is unusable, and so is the bare "@" that
// Linux renders for an accepted AF_UNIX connection whose peer never bound a
// name (including the Firecracker UDS transport). Those candidates are skipped
// so the next one is tried: for Firecracker that is LocalAddr(), the listener's
// socket path, which is the documented host key for that transport. Only the
// exact bare "@" is degenerate; a real abstract peer such as "@some-name" is
// preserved. If every candidate is degenerate the result is "" rather than a
// placeholder key.
func connSessionID(conn net.Conn) string {
	if conn == nil {
		return ""
	}
	if peer, ok := conn.(vfsPeerPortConn); ok {
		if key := observe.SessionKey(vfsVZGuestCID, peer.SourcePort()); key != "" {
			return key
		}
	}
	for _, addr := range []net.Addr{conn.RemoteAddr(), conn.LocalAddr()} {
		if addr == nil {
			continue
		}
		if value := addr.String(); !degenerateSessionAddr(value) {
			return value
		}
	}
	return ""
}

// degenerateSessionAddr reports whether a net.Addr string is unusable as a
// session key: empty, or the bare "@" Linux produces for an unnamed AF_UNIX
// peer. A named abstract peer ("@some-name") is a real identity and is kept.
func degenerateSessionAddr(value string) bool {
	return value == "" || value == "@"
}

func (s *VFSServer) eventSink() *observe.Sink {
	if s == nil {
		return nil
	}
	return s.sink.Load()
}

// attributeSession records which configured guest mount the connection is
// talking to, from the first request path that matches a mount. Attribution is
// diagnostic only: an unmatched path, a provider without a mount table or a
// registry failure all leave the session untouched (mount simply stays empty).
//
// It reports whether this call performed the (single) attribution, so the
// caller can refresh its diagnostics once per session without turning
// attribution into a per-request callback.
func (s *VFSServer) attributeSession(entry *vfsSession, req *VFSRequest) bool {
	if s == nil || entry == nil || req == nil || entry.attributed.Load() {
		return false
	}
	lookup, ok := s.provider.(mountPathLookup)
	if !ok {
		return false
	}
	path := req.Path
	if path == "" {
		path = req.NewPath
	}
	if path == "" {
		return false
	}
	mount := lookup.MountPathForPath(path)
	if mount == "" {
		return false
	}
	s.sessions.attribute(entry, mount)
	entry.attributed.Store(true)
	return true
}

func (s *VFSServer) emitSessionOpen(session string) {
	sink := s.eventSink()
	if sink == nil {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = s.currentVMID()
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventSessionOpen
	event.Session = session
	event.Counters = s.sessionCounters()
	sink.Emit(event)
}

func (s *VFSServer) emitSessionClose(session, mount, reason string, cause error, kindHint string) {
	sink := s.eventSink()
	if sink == nil {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = s.currentVMID()
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventSessionClose
	event.Session = session
	event.Reason = reason
	event.Mount = observe.RedactPath(s.currentPathMode(), mount)
	event.ErrKind = observe.ErrKindWithHint(cause, kindHint)
	event.ErrOriginal = observe.DescribeError(cause)
	event.Counters = s.sessionCounters()
	sink.Emit(event)
}

// sessionCounters builds the session counter block embedded in session and op
// records. It reads two atomics under the registry lock.
func (s *VFSServer) sessionCounters() *observe.Counters {
	if s == nil {
		return nil
	}
	open, lost := s.sessions.counters()
	return &observe.Counters{
		Requests:     s.totalRequests.Load(),
		Errors:       s.totalErrors.Load(),
		SessionsOpen: open,
		SessionsLost: lost,
	}
}

// emitAcceptError records a listener accept failure. It does not change the
// error Serve returns or when it returns.
func (s *VFSServer) emitAcceptError(cause error) {
	sink := s.eventSink()
	if sink == nil {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = s.currentVMID()
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventAcceptError
	event.ErrKind = observe.ErrKind(cause)
	event.ErrOriginal = observe.DescribeError(cause)
	sink.Emit(event)
}

// wirePermMode translates a FUSE/Unix mode_t (which may carry file-type bits
// such as S_IFREG or S_IFDIR in the upper bits) into the permission-only
// os.FileMode that Provider methods and os.Root require. os.Root.OpenFile,
// Mkdir and MkdirAll reject a mode with any bit outside 0o777, so the type bits
// must be stripped before the request reaches the provider.
func wirePermMode(mode uint32) os.FileMode {
	return os.FileMode(mode) & os.ModePerm
}

// dispatchRequest executes one VFS request against the provider. trace records
// the underlying error of a failed request for diagnostics; it never changes
// the response, and every failure path still returns exactly the same
// VFSResponse.Err value as before this instrumentation existed.
func (s *VFSServer) dispatchRequest(req *VFSRequest, trace *opTrace) *VFSResponse {
	provider := s.provider
	if callerAware, ok := provider.(interface {
		withCaller(uid, gid int) Provider
	}); ok {
		provider = callerAware.withCaller(int(req.UID), int(req.GID))
	}

	switch req.Op {
	case OpLookup, OpGetattr:
		info, err := provider.Stat(req.Path)
		if err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{Stat: statFromInfo(req.Path, info)}

	case OpSetattr:
		if err := provider.Chmod(req.Path, wirePermMode(req.Mode)); err != nil {
			return trace.fail(err)
		}
		info, err := provider.Stat(req.Path)
		if err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{Stat: statFromInfo(req.Path, info)}

	case OpOpen:
		h, err := provider.Open(req.Path, linuxOpenFlagsToHost(req.Flags), wirePermMode(req.Mode))
		if err != nil {
			return trace.fail(err)
		}
		fh := atomic.AddUint64(&s.nextFH, 1)
		s.handles.Store(fh, &openHandle{
			handle:     h,
			appendMode: linuxOpenFlagsAppend(req.Flags),
		})
		return &VFSResponse{Handle: fh}

	case OpCreate:
		h, err := provider.Open(req.Path, linuxOpenFlagsToHostCreate(req.Flags), wirePermMode(req.Mode))
		if err != nil {
			return trace.fail(err)
		}
		info, err := h.Stat()
		if err != nil {
			_ = h.Close()
			return trace.fail(err)
		}
		fh := atomic.AddUint64(&s.nextFH, 1)
		s.handles.Store(fh, &openHandle{handle: h, appendMode: linuxOpenFlagsAppend(req.Flags)})
		return &VFSResponse{Handle: fh, Stat: statFromInfo(req.Path, info)}

	case OpRead:
		hi, ok := s.handles.Load(req.Handle)
		if !ok {
			return trace.failErrno(syscall.EBADF)
		}
		oh := hi.(*openHandle)
		buf := make([]byte, req.Size)
		n, err := oh.handle.ReadAt(buf, req.Offset)
		if err != nil && err != io.EOF {
			return trace.fail(err)
		}
		return &VFSResponse{Data: buf[:n]}

	case OpWrite:
		hi, ok := s.handles.Load(req.Handle)
		if !ok {
			return trace.failErrno(syscall.EBADF)
		}
		oh := hi.(*openHandle)
		var n int
		var err error
		if oh.appendMode {
			if _, seekErr := oh.handle.Seek(0, io.SeekEnd); seekErr != nil {
				return &VFSResponse{Err: errnoFromError(seekErr)}
			}
			n, err = oh.handle.Write(req.Data)
		} else {
			n, err = oh.handle.WriteAt(req.Data, req.Offset)
		}
		if err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{Written: uint32(n)}

	case OpRelease:
		if hi, ok := s.handles.LoadAndDelete(req.Handle); ok {
			hi.(*openHandle).handle.Close()
		}
		return &VFSResponse{}

	case OpReaddir:
		entries, err := provider.ReadDir(req.Path)
		if err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{Entries: direntsFromEntries(req.Path, entries)}

	case OpMkdir:
		if err := provider.Mkdir(req.Path, wirePermMode(req.Mode)); err != nil {
			return trace.fail(err)
		}
		info, err := provider.Stat(req.Path)
		if err != nil {
			return &VFSResponse{}
		}
		return &VFSResponse{Stat: statFromInfo(req.Path, info)}

	case OpMkdirAll:
		mp, ok := provider.(*MemoryProvider)
		if ok {
			if err := mp.MkdirAll(req.Path, os.FileMode(req.Mode)); err != nil {
				return trace.fail(err)
			}
			return &VFSResponse{}
		}
		return trace.failErrno(syscall.ENOSYS)

	case OpUnlink:
		if err := provider.Remove(req.Path); err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{}

	case OpSymlink:
		// The link path is the target destination (req.Path); the stored target
		// string is req.Data (the textual object of the symlink).
		if err := provider.Symlink(string(req.Data), req.Path); err != nil {
			return trace.fail(err)
		}
		info, err := provider.Stat(req.Path)
		if err != nil {
			return &VFSResponse{}
		}
		return &VFSResponse{Stat: statFromInfo(req.Path, info)}

	case OpReadlink:
		target, err := provider.Readlink(req.Path)
		if err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{Data: []byte(target)}

	case OpLink:
		// Hard link is optional; fall back to ENOSYS when the provider does not
		// implement it (e.g. memory providers, which have no inode model for it).
		if linker, ok := provider.(interface {
			Link(oldName, newName string) error
		}); ok {
			if err := linker.Link(req.Path, req.NewPath); err != nil {
				return trace.fail(err)
			}
			// Return the stat of the new link so the guest FUSE layer can fill
			// the LINK entry with the real size/mode/times. Hard links share the
			// target inode, so advertising size 0 (the zero EntryOut default)
			// would corrupt the kernel's cached attributes of the shared inode
			// and turn subsequent reads into EOF. A stat failure after a
			// successful link is best-effort (mirrors OpSymlink).
			info, err := provider.Stat(req.NewPath)
			if err != nil {
				return &VFSResponse{}
			}
			return &VFSResponse{Stat: statFromInfo(req.NewPath, info)}
		}
		return trace.failErrno(syscall.ENOSYS)

	case OpRmdir:
		if err := provider.Remove(req.Path); err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{}

	case OpRename:
		if err := provider.Rename(req.Path, req.NewPath); err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{}

	case OpFsync:
		if hi, ok := s.handles.Load(req.Handle); ok {
			if err := hi.(*openHandle).handle.Sync(); err != nil {
				return trace.fail(err)
			}
		}
		return &VFSResponse{}

	case OpFsyncPath:
		if err := provider.Fsync(req.Path); err != nil {
			return trace.fail(err)
		}
		return &VFSResponse{}

	default:
		return trace.failErrno(syscall.ENOSYS)
	}
}

func errnoFromError(err error) int32 {
	if err == nil {
		return 0
	}
	if errno, ok := err.(syscall.Errno); ok {
		return -int32(errno)
	}
	if os.IsNotExist(err) {
		return -int32(syscall.ENOENT)
	}
	if os.IsPermission(err) {
		return -int32(syscall.EACCES)
	}
	if os.IsExist(err) {
		return -int32(syscall.EEXIST)
	}
	return -int32(syscall.EIO)
}

func statFromInfo(path string, info FileInfo) *VFSStat {
	return &VFSStat{
		Size:    info.Size(),
		Mode:    uint32(info.Mode()),
		ModTime: info.ModTime().Unix(),
		IsDir:   info.IsDir(),
		Ino:     inodeFromFileInfo(path, info, info.IsDir()),
		UID:     info.UID(),
		GID:     info.GID(),
	}
}

func direntsFromEntries(parentPath string, entries []DirEntry) []VFSDirEntry {
	result := make([]VFSDirEntry, len(entries))
	for i, e := range entries {
		childPath := filepath.Join(parentPath, e.Name())
		info, infoErr := e.Info()
		var size int64
		ino := syntheticInode(childPath, e.IsDir())
		if infoErr == nil {
			size = info.Size()
			ino = inodeFromFileInfo(childPath, info, e.IsDir())
		}
		result[i] = VFSDirEntry{
			Name:  e.Name(),
			IsDir: e.IsDir(),
			Mode:  uint32(e.Type()),
			Size:  size,
			Ino:   ino,
		}
	}
	return result
}

func inodeFromFileInfo(path string, info interface {
	Sys() any
}, isDir bool) uint64 {
	if info != nil {
		if ino := inodeFromSys(info.Sys()); ino != 0 {
			return ino
		}
	}
	return syntheticInode(path, isDir)
}

func inodeFromSys(sys any) uint64 {
	switch st := sys.(type) {
	case *syscall.Stat_t:
		if st == nil || st.Ino == 0 {
			return 0
		}
		return namespacedInode(uint64(st.Dev), uint64(st.Ino))
	default:
		return 0
	}
}

func namespacedInode(dev, ino uint64) uint64 {
	var pair [16]byte
	binary.BigEndian.PutUint64(pair[0:8], dev)
	binary.BigEndian.PutUint64(pair[8:16], ino)

	h := fnv.New64a()
	_, _ = h.Write(pair[:])
	out := h.Sum64()
	if out == 0 || out == 1 {
		out += 2
	}
	return out
}

func syntheticInode(path string, isDir bool) uint64 {
	clean := filepath.Clean(path)
	if clean == "/" {
		return 1
	}

	h := fnv.New64a()
	_, _ = h.Write([]byte(clean))
	if isDir {
		_, _ = h.Write([]byte{'d'})
	} else {
		_, _ = h.Write([]byte{'f'})
	}
	ino := h.Sum64()
	if ino == 0 || ino == 1 {
		ino += 2
	}
	return ino
}

// ServeUDS starts the VFS server on a Unix domain socket
// This is used by Firecracker vsock which exposes guest vsock ports as UDS
func (s *VFSServer) ServeUDS(socketPath string) error {
	// Remove existing socket if present
	os.Remove(socketPath)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}

	return s.Serve(listener)
}

// ServeUDSBackground starts the VFS server on a Unix domain socket in a goroutine
// Returns a function to stop the server
func (s *VFSServer) ServeUDSBackground(socketPath string) (stop func(), err error) {
	os.Remove(socketPath)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}

	return s.ServeListenerBackground(listener), nil
}

// ServeListenerBackground starts the VFS server on an arbitrary net.Listener
// (e.g. an AF_VSOCK listener for the QEMU backend) in a goroutine and returns a
// stop function that closes the listener. It is the shared entry point for both
// the UDS path (Firecracker/Darwin) and the per-sandbox vsock path (QEMU).
func (s *VFSServer) ServeListenerBackground(listener net.Listener) (stop func()) {
	go s.Serve(listener)

	return func() {
		listener.Close()
	}
}
