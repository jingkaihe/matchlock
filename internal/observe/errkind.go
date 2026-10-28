package observe

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
)

// Error kinds are the documented values for Event.ErrKind.
const (
	ErrKindEOF        = "eof"
	ErrKindECONNRESET = "econnreset"
	ErrKindEPIPE      = "epipe"
	ErrKindEMFILE     = "emfile"
	ErrKindENOSPC     = "enospc"
	ErrKindCBOR       = "cbor"
	ErrKindWrite      = "write"
	ErrKindRead       = "read"
	ErrKindOther      = "other"
)

// ValidErrKind reports whether kind is a documented error kind.
func ValidErrKind(kind string) bool {
	switch kind {
	case ErrKindEOF, ErrKindECONNRESET, ErrKindEPIPE, ErrKindEMFILE,
		ErrKindENOSPC, ErrKindCBOR, ErrKindWrite, ErrKindRead, ErrKindOther:
		return true
	default:
		return false
	}
}

// ErrKind classifies err into one of the documented error kinds using only
// errors.Is/errors.As. It never changes the error a caller returns; it only
// describes it. A nil or unrecognised error is classified as ErrKindOther.
func ErrKind(err error) string {
	if err == nil {
		return ErrKindOther
	}

	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return ErrKindEOF
	case errors.Is(err, syscall.ECONNRESET):
		return ErrKindECONNRESET
	case errors.Is(err, syscall.EPIPE):
		return ErrKindEPIPE
	case errors.Is(err, syscall.EMFILE):
		return ErrKindEMFILE
	case errors.Is(err, syscall.ENOSPC):
		return ErrKindENOSPC
	}

	// errors.Is already unwraps *os.PathError and *net.OpError, but unwrap
	// them explicitly as a defensive fallback for errors that do not implement
	// Unwrap correctly.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil && !errors.Is(pathErr.Err, err) {
		return ErrKind(pathErr.Err)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil && !errors.Is(opErr.Err, err) {
		return ErrKind(opErr.Err)
	}

	return ErrKindOther
}

// ErrKindWithHint classifies err, letting protocol-level callers supply an
// explicit kind (for example ErrKindCBOR for a decode failure or ErrKindWrite
// for a short write) that syscall inspection cannot infer. An empty or
// undocumented hint falls back to ErrKind(err).
func ErrKindWithHint(err error, hint string) string {
	if ValidErrKind(hint) {
		return hint
	}
	return ErrKind(err)
}

// DescribeError renders err as "<type>: <message>" for diagnostic
// err_original fields. It returns "" for nil.
func DescribeError(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%T: %v", err, err)
}

// ErrnoName returns the symbolic name of a syscall errno (for example -EIO or
// EIO -> "EIO"). Unknown values render as "errno <n>".
func ErrnoName(errno int32) string {
	n := errno
	if n < 0 {
		n = -n
	}
	switch syscall.Errno(n) {
	case syscall.EPERM:
		return "EPERM"
	case syscall.ENOENT:
		return "ENOENT"
	case syscall.EIO:
		return "EIO"
	case syscall.EBADF:
		return "EBADF"
	case syscall.EAGAIN:
		return "EAGAIN"
	case syscall.ENOMEM:
		return "ENOMEM"
	case syscall.EACCES:
		return "EACCES"
	case syscall.EEXIST:
		return "EEXIST"
	case syscall.ENOTDIR:
		return "ENOTDIR"
	case syscall.EISDIR:
		return "EISDIR"
	case syscall.EINVAL:
		return "EINVAL"
	case syscall.EMFILE:
		return "EMFILE"
	case syscall.ENOSPC:
		return "ENOSPC"
	case syscall.EPIPE:
		return "EPIPE"
	case syscall.EROFS:
		return "EROFS"
	case syscall.ENOSYS:
		return "ENOSYS"
	case syscall.ECONNRESET:
		return "ECONNRESET"
	case syscall.ETIMEDOUT:
		return "ETIMEDOUT"
	case syscall.EXDEV:
		return "EXDEV"
	default:
		return fmt.Sprintf("errno %d", n)
	}
}

// FormatErrnoMapping renders a mapped (negative) errno together with the
// original error, for example
// "EIO <- *fs.PathError: open /x: too many open files".
//
// It is a diagnostic helper only: it never influences the errno a caller
// returns. A nil error renders just the errno name.
func FormatErrnoMapping(errno int32, err error) string {
	name := ErrnoName(errno)
	if err == nil {
		return name
	}
	return name + " <- " + DescribeError(err)
}
