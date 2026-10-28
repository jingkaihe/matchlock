package sandbox

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

const (
	// VFSVsockSocketName is the file name of the vsock UDS a Firecracker-style
	// backend exposes inside the VM state directory. Guest vsock ports are
	// multiplexed as "<name>_<port>" sibling sockets.
	VFSVsockSocketName = "vsock.sock"

	// VFSProbePort is the guest vsock port of the VFS service.
	VFSProbePort = 5001

	// maxVFSProbeResponseBytes bounds a probe reply so a confused peer cannot
	// make the diagnostic allocate without limit.
	maxVFSProbeResponseBytes = 4 << 20

	// defaultVFSProbeTimeout bounds a single probe connection. It is a
	// diagnostic timeout only: it exists so a wedged host VFS server cannot
	// hang `matchlock inspect`.
	defaultVFSProbeTimeout = 2 * time.Second
)

// VFSProbeSocketPath returns the host Unix socket that exposes the VFS vsock
// listener for a VM state directory ("{vsock path}_5001").
//
// Not every backend creates one: Firecracker does, while the QEMU backend
// serves the VFS over a real AF_VSOCK listener and the darwin backend uses a
// Virtualization.framework socket device. On those backends the file does not
// exist and a caller must fall back to the persisted host VFS status document.
func VFSProbeSocketPath(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return VFSPortSocketPath(filepath.Join(stateDir, VFSVsockSocketName))
}

// VFSPortSocketPath returns the host Unix socket that exposes guest vsock port
// VFSProbePort for a vsock UDS base path (for example the vsock path recorded
// in a VM lifecycle document).
func VFSPortSocketPath(vsockPath string) string {
	if vsockPath == "" {
		return ""
	}
	return vsockPath + "_" + strconv.Itoa(VFSProbePort)
}

// ProbeVFSMountOverSocket performs one fresh, read-only mount probe against a
// running host VFS server over its Unix socket. It is the out-of-process
// equivalent of VFSServer.Probe: it sends one OpGetattr for guestPath and
// reports the reply.
//
// The probe never returns an error and never panics: dial, write, read, decode
// and protocol failures are reported in the result so an operator can see the
// host side of a broken mount. The mapped errno and its classification are only
// available when a reply was actually received; a transport failure carries an
// empty Errno plus err_kind/err_original.
//
// timeout bounds the whole probe (dial and round trip); a non-positive value
// falls back to defaultVFSProbeTimeout. The probe changes no server state
// beyond the counters and session records any guest request would produce.
func ProbeVFSMountOverSocket(ctx context.Context, socketPath, guestPath string, timeout time.Duration) vfs.ProbeResult {
	started := time.Now()
	result := vfs.ProbeResult{Mount: guestPath}
	finish := func() vfs.ProbeResult {
		result.DurMS = float64(time.Since(started)) / float64(time.Millisecond)
		return result
	}
	fail := func(err error, kindHint string) vfs.ProbeResult {
		result.ErrKind = observe.ErrKindWithHint(err, kindHint)
		result.ErrOriginal = observe.DescribeError(err)
		return finish()
	}

	if socketPath == "" {
		result.ErrKind = observe.ErrKindOther
		result.ErrOriginal = "vfs probe socket path is empty"
		return finish()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultVFSProbeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fail(errx.Wrap(ErrVFSProbeDial, err), "")
	}
	defer conn.Close()

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fail(errx.Wrap(ErrVFSProbeDeadline, err), "")
	}

	frame, err := cbor.Marshal(&vfs.VFSRequest{Op: vfs.OpGetattr, Path: guestPath})
	if err != nil {
		return fail(errx.Wrap(ErrVFSProbeEncode, err), observe.ErrKindCBOR)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(frame)))
	if _, err := conn.Write(header[:]); err != nil {
		return fail(errx.Wrap(ErrVFSProbeWrite, err), observe.ErrKindWrite)
	}
	if _, err := conn.Write(frame); err != nil {
		return fail(errx.Wrap(ErrVFSProbeWrite, err), observe.ErrKindWrite)
	}

	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return fail(errx.Wrap(ErrVFSProbeRead, err), observe.ErrKindRead)
	}
	replyLen := binary.BigEndian.Uint32(header[:])
	if replyLen == 0 || replyLen > maxVFSProbeResponseBytes {
		return fail(errx.With(ErrVFSProbeResponse, ": unexpected reply length %d", replyLen), "")
	}
	payload := make([]byte, replyLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return fail(errx.Wrap(ErrVFSProbeRead, err), observe.ErrKindRead)
	}

	var resp vfs.VFSResponse
	if err := cbor.Unmarshal(payload, &resp); err != nil {
		return fail(errx.Wrap(ErrVFSProbeDecode, err), observe.ErrKindCBOR)
	}
	if resp.Err != 0 {
		result.Errno = resp.Err
		result.ErrKind = vfsProbeErrKindFromErrno(resp.Err)
		// The wire reply only carries the mapped errno; the original host
		// error stays in the host VFS op record.
		result.ErrOriginal = "wire errno " + observe.ErrnoName(resp.Err)
		return finish()
	}
	result.OK = true
	return finish()
}

// vfsProbeErrKindFromErrno classifies an errno received over the wire with the
// same kinds the structured event schema documents. A wire errno has no
// original error, so anything that is not one of the resource/transport kinds
// is classified as "other".
func vfsProbeErrKindFromErrno(errno int32) string {
	if errno == 0 {
		return ""
	}
	n := errno
	if n < 0 {
		n = -n
	}
	return observe.ErrKind(syscall.Errno(n))
}
