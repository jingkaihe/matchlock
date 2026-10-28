package observe

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrKindClassifiesDocumentedKinds(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ErrKindOther},
		{name: "eof", err: io.EOF, want: ErrKindEOF},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, want: ErrKindEOF},
		{name: "wrapped eof", err: fmt.Errorf("read header: %w", io.EOF), want: ErrKindEOF},
		{
			name: "path error eof",
			err:  &os.PathError{Op: "read", Path: "/x", Err: io.EOF},
			want: ErrKindEOF,
		},
		{name: "econnreset", err: syscall.ECONNRESET, want: ErrKindECONNRESET},
		{
			name: "net op error econnreset",
			err: &net.OpError{
				Op:  "read",
				Net: "vsock",
				Err: os.NewSyscallError("read", syscall.ECONNRESET),
			},
			want: ErrKindECONNRESET,
		},
		{name: "epipe", err: syscall.EPIPE, want: ErrKindEPIPE},
		{
			name: "wrapped epipe",
			err:  fmt.Errorf("write frame: %w", &os.PathError{Op: "write", Path: "/x", Err: syscall.EPIPE}),
			want: ErrKindEPIPE,
		},
		{
			name: "emfile wrapped in path error",
			err:  &os.PathError{Op: "open", Path: "/x", Err: syscall.EMFILE},
			want: ErrKindEMFILE,
		},
		{
			name: "emfile wrapped in net op error",
			err: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &os.SyscallError{Syscall: "socket", Err: syscall.EMFILE},
			},
			want: ErrKindEMFILE,
		},
		{
			name: "enospc wrapped in path error",
			err:  &os.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC},
			want: ErrKindENOSPC,
		},
		{
			name: "eacces is other",
			err:  &os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES},
			want: ErrKindOther,
		},
		{
			name: "plain error is other",
			err:  errors.New("boom"),
			want: ErrKindOther,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ErrKind(tt.err))
		})
	}
}

func TestErrKindWithHint(t *testing.T) {
	eof := io.EOF

	tests := []struct {
		name string
		err  error
		hint string
		want string
	}{
		{name: "cbor hint overrides", err: eof, hint: ErrKindCBOR, want: ErrKindCBOR},
		{name: "write hint overrides", err: errors.New("short write"), hint: ErrKindWrite, want: ErrKindWrite},
		{name: "read hint overrides", err: eof, hint: ErrKindRead, want: ErrKindRead},
		{name: "empty hint classifies", err: eof, hint: "", want: ErrKindEOF},
		{name: "unknown hint classifies", err: eof, hint: "bogus", want: ErrKindEOF},
		{name: "hint without error is other", err: nil, hint: ErrKindWrite, want: ErrKindWrite},
		{name: "no hint nil error is other", err: nil, hint: "", want: ErrKindOther},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ErrKindWithHint(tt.err, tt.hint))
		})
	}
}

func TestValidErrKind(t *testing.T) {
	valid := []string{
		ErrKindEOF, ErrKindECONNRESET, ErrKindEPIPE, ErrKindEMFILE,
		ErrKindENOSPC, ErrKindCBOR, ErrKindWrite, ErrKindRead, ErrKindOther,
	}
	for _, kind := range valid {
		assert.True(t, ValidErrKind(kind), "kind %q must be valid", kind)
	}

	assert.False(t, ValidErrKind(""))
	assert.False(t, ValidErrKind("bogus"))
	assert.False(t, ValidErrKind("EOF"))
}

func TestDescribeError(t *testing.T) {
	assert.Equal(t, "", DescribeError(nil))

	err := &os.PathError{Op: "open", Path: "/x", Err: syscall.EMFILE}
	got := DescribeError(err)
	assert.Contains(t, got, "PathError")
	assert.Contains(t, got, "open /x: too many open files")

	require.Equal(t, "other", ErrKind(errors.New("boom")))
}

func TestErrnoName(t *testing.T) {
	assert.Equal(t, "EIO", ErrnoName(-int32(syscall.EIO)))
	assert.Equal(t, "EIO", ErrnoName(int32(syscall.EIO)))
	assert.Equal(t, "ENOENT", ErrnoName(-int32(syscall.ENOENT)))
	assert.Equal(t, "EMFILE", ErrnoName(-int32(syscall.EMFILE)))
	assert.Equal(t, "errno 12345", ErrnoName(12345))
	assert.Equal(t, "errno 12345", ErrnoName(-12345))
}

func TestFormatErrnoMapping(t *testing.T) {
	assert.Equal(t, "EIO", FormatErrnoMapping(-int32(syscall.EIO), nil))

	err := &os.PathError{Op: "open", Path: "/x", Err: syscall.EMFILE}
	got := FormatErrnoMapping(-int32(syscall.EIO), err)
	assert.Contains(t, got, "EIO <- ")
	assert.Contains(t, got, "PathError")
	assert.Contains(t, got, "open /x: too many open files")
	assert.Equal(t, "EIO <- "+DescribeError(err), got)
}
