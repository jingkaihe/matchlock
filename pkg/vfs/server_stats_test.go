package vfs

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// legacyErrnoFromError is a verbatim copy of the pre-instrumentation mapping.
// The table test below proves the refactor did not change a single returned
// errno; the only permitted additions are classification helpers used for
// logging.
func legacyErrnoFromError(err error) int32 {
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

func TestErrnoFromErrorMatchesLegacyMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "bare errno", err: syscall.EBADF},
		{name: "bare ENOENT", err: syscall.ENOENT},
		{name: "os.ErrNotExist", err: os.ErrNotExist},
		{name: "permission denied", err: os.ErrPermission},
		{name: "already exists", err: os.ErrExist},
		{
			name: "path error wrapping EMFILE",
			err:  &os.PathError{Op: "open", Path: "/guest/repo/file.txt", Err: syscall.EMFILE},
		},
		{
			name: "path error wrapping ENOSPC",
			err:  &os.PathError{Op: "write", Path: "/guest/repo/file.txt", Err: syscall.ENOSPC},
		},
		{
			name: "path error wrapping ENOENT",
			err:  &os.PathError{Op: "stat", Path: "/guest/missing", Err: syscall.ENOENT},
		},
		{name: "plain error", err: errors.New("boom")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, legacyErrnoFromError(tc.err), errnoFromError(tc.err),
				"errnoFromError must return exactly the pre-change value")
		})
	}
}

// failingStatProvider delegates to MemoryProvider but fails Stat with a
// caller-supplied error, which lets a test drive an EMFILE/ENOSPC classification
// through the real dispatch path.
type failingStatProvider struct {
	Provider
	err error
}

func (p *failingStatProvider) Stat(string) (FileInfo, error) {
	return FileInfo{}, p.err
}

type recordedOpEvent struct {
	TS          string            `json:"ts"`
	Side        string            `json:"side"`
	Component   string            `json:"component"`
	Event       string            `json:"event"`
	Session     string            `json:"session"`
	Op          string            `json:"op"`
	Path        string            `json:"path"`
	Ino         uint64            `json:"ino"`
	Bytes       int64             `json:"bytes"`
	DurMS       float64           `json:"dur_ms"`
	ErrKind     string            `json:"err_kind"`
	ErrnoMapped int               `json:"errno_mapped"`
	ErrOriginal string            `json:"err_original"`
	Counters    *observe.Counters `json:"counters"`
}

type opEventFixture struct {
	server *VFSServer
	sink   *observe.Sink
	path   string
}

func newOpEventFixture(t *testing.T, level slog.Level, provider Provider) *opEventFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: level})
	server := NewVFSServer(provider)
	server.SetEventSink(sink)
	return &opEventFixture{server: server, sink: sink, path: path}
}

func (f *opEventFixture) opEvents(t *testing.T) []recordedOpEvent {
	t.Helper()
	require.NoError(t, f.sink.Close())
	raw, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)

	var records []recordedOpEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec recordedOpEvent
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "record line %q", line)
		if rec.Event == observe.EventOp {
			records = append(records, rec)
		}
	}
	return records
}

func TestDispatchFailureRecordsCountersAndOpRecord(t *testing.T) {
	fixture := newOpEventFixture(t, slog.LevelInfo, &failingStatProvider{
		Provider: NewMemoryProvider(),
		err:      &os.PathError{Op: "open", Path: "/guest/repo/file.txt", Err: syscall.EMFILE},
	})

	client, raw := netPipeWithVSOCKAddr(t, "3:5001")
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.server.HandleConnection(raw)
	}()

	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/repo/file.txt"})
	resp := readVFSResponse(t, client)
	require.Equal(t, -int32(syscall.EIO), resp.Err,
		"the errno returned to the guest must be unchanged (EIO, not EMFILE)")
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	stats := fixture.server.Stats()
	assert.Equal(t, uint64(1), stats.Requests)
	assert.Equal(t, uint64(1), stats.Errors)
	assert.Equal(t, OpStats{Requests: 1, Errors: 1}, stats.Ops["getattr"])
	assert.Equal(t, uint64(1), stats.ErrorsByKind[observe.ErrKindEMFILE],
		"the failure must be counted under its real err_kind")

	events := fixture.opEvents(t)
	require.Len(t, events, 1, "an op failure must always be recorded")
	event := events[0]
	assert.Equal(t, observe.SideHost, event.Side)
	assert.Equal(t, observe.ComponentVFS, event.Component)
	assert.Equal(t, "3:5001", event.Session, "op records must correlate with their session")
	assert.Equal(t, "getattr", event.Op)
	assert.Equal(t, "/guest/repo/...", event.Path, "paths default to the redacted prefix")
	assert.NotContains(t, event.Path, "/guest/repo/file.txt")
	assert.Equal(t, observe.ErrKindEMFILE, event.ErrKind)
	assert.Equal(t, int(-int32(syscall.EIO)), event.ErrnoMapped)
	assert.Contains(t, event.ErrOriginal, "EIO <- ")
	assert.Contains(t, event.ErrOriginal, "PathError")
	assert.Contains(t, event.ErrOriginal, "open /guest/repo/file.txt: too many open files")
	require.NotNil(t, event.Counters)
	assert.Equal(t, uint64(1), event.Counters.Requests)
	assert.Equal(t, uint64(1), event.Counters.Errors)
	assert.GreaterOrEqual(t, event.DurMS, float64(0))
}

func TestDispatchFailureRecordsENOSPCKind(t *testing.T) {
	fixture := newOpEventFixture(t, slog.LevelInfo, &failingStatProvider{
		Provider: NewMemoryProvider(),
		err:      &os.PathError{Op: "write", Path: "/data/file", Err: syscall.ENOSPC},
	})

	resp := fixture.server.dispatch(&VFSRequest{Op: OpLookup, Path: "/data/file"})
	require.Equal(t, -int32(syscall.EIO), resp.Err)

	stats := fixture.server.Stats()
	assert.Equal(t, uint64(1), stats.ErrorsByKind[observe.ErrKindENOSPC])

	events := fixture.opEvents(t)
	require.Len(t, events, 1)
	assert.Equal(t, observe.ErrKindENOSPC, events[0].ErrKind)
	assert.Contains(t, events[0].ErrOriginal, "no space left on device")
}

func TestDispatchSuccessReturnsSameResponseAndCountsRequest(t *testing.T) {
	baseline := NewVFSServer(NewMemoryProvider())
	instrumented := newOpEventFixture(t, slog.LevelInfo, NewMemoryProvider())

	req := &VFSRequest{Op: OpGetattr, Path: "/"}
	want := baseline.dispatch(req)
	got := instrumented.server.dispatch(req)

	require.Equal(t, want, got, "instrumentation must not change the response")
	require.Equal(t, int32(0), got.Err)
	require.NotNil(t, got.Stat)
	assert.True(t, got.Stat.IsDir)

	stats := instrumented.server.Stats()
	assert.Equal(t, uint64(1), stats.Requests)
	assert.Equal(t, uint64(0), stats.Errors)
	assert.Equal(t, OpStats{Requests: 1, Errors: 0}, stats.Ops["getattr"])

	assert.Empty(t, instrumented.opEvents(t),
		"successes are only recorded at debug level, never at info")
}

func TestDispatchSuccessOpRecordIsSampledAtDebugLevel(t *testing.T) {
	fixture := newOpEventFixture(t, slog.LevelDebug, NewMemoryProvider())

	req := &VFSRequest{Op: OpMkdirAll, Path: "/guest/repo/nested/dir", Mode: 0o755}
	for i := 0; i < 3; i++ {
		resp := fixture.server.dispatch(req)
		require.Equal(t, int32(0), resp.Err)
	}

	events := fixture.opEvents(t)
	require.Len(t, events, 1, "successes are sampled even at debug level")
	assert.Equal(t, "mkdir_all", events[0].Op)
	assert.Equal(t, "/guest/repo/...", events[0].Path)
	assert.Empty(t, events[0].ErrKind)
	assert.Empty(t, events[0].ErrOriginal)
	assert.Zero(t, events[0].ErrnoMapped)
	require.NotNil(t, events[0].Counters)
	assert.Equal(t, uint64(1), events[0].Counters.Requests)

	assert.Equal(t, uint64(3), fixture.server.Stats().Requests)
}

func TestDispatchOpRecordHonoursPathMode(t *testing.T) {
	full := newOpEventFixture(t, slog.LevelDebug, NewMemoryProvider())
	full.server.SetPathMode(observe.PathModeFull)
	require.Equal(t, int32(0), full.server.dispatch(&VFSRequest{Op: OpMkdirAll, Path: "/guest/repo/nested/dir", Mode: 0o755}).Err)
	fullEvents := full.opEvents(t)
	require.Len(t, fullEvents, 1)
	assert.Equal(t, "/guest/repo/nested/dir", fullEvents[0].Path)

	hashed := newOpEventFixture(t, slog.LevelDebug, NewMemoryProvider())
	hashed.server.SetPathMode(observe.PathModeHash)
	require.Equal(t, int32(0), hashed.server.dispatch(&VFSRequest{Op: OpMkdirAll, Path: "/guest/repo/nested/dir", Mode: 0o755}).Err)
	hashedEvents := hashed.opEvents(t)
	require.Len(t, hashedEvents, 1)
	assert.NotContains(t, hashedEvents[0].Path, "/")
	assert.Equal(t, observe.RedactPath(observe.PathModeHash, "/guest/repo/nested/dir"), hashedEvents[0].Path)
}

func TestDispatchUnknownOpcodeIsCountedAsUnknown(t *testing.T) {
	server := NewVFSServer(NewMemoryProvider())
	resp := server.dispatch(&VFSRequest{Op: OpCode(200), Path: "/"})
	require.Equal(t, -int32(syscall.ENOSYS), resp.Err)

	stats := server.Stats()
	assert.Equal(t, uint64(1), stats.Requests)
	assert.Equal(t, uint64(1), stats.Errors)
	assert.Equal(t, OpStats{Requests: 1, Errors: 1}, stats.Ops[opNameUnknown])
}

// TestDispatchBrokenSinkDoesNotChangeResponse proves an unusable event sink
// cannot change the result of an operation: the response and the counters are
// identical to a healthy sink. The sink path's parent is a regular file, which
// fails even when the tests run as root.
func TestDispatchBrokenSinkDoesNotChangeResponse(t *testing.T) {
	healthy := newOpEventFixture(t, slog.LevelDebug, &failingStatProvider{
		Provider: NewMemoryProvider(),
		err:      &os.PathError{Op: "open", Path: "/guest/repo/file.txt", Err: syscall.EMFILE},
	})
	want := healthy.server.dispatch(&VFSRequest{Op: OpGetattr, Path: "/guest/repo/file.txt"})
	require.NoError(t, healthy.sink.Close())

	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	brokenSink := observe.NewSink(observe.Options{
		Path:  filepath.Join(blocker, "events.jsonl"),
		Level: slog.LevelDebug,
	})
	brokenServer := NewVFSServer(&failingStatProvider{
		Provider: NewMemoryProvider(),
		err:      &os.PathError{Op: "open", Path: "/guest/repo/file.txt", Err: syscall.EMFILE},
	})
	brokenServer.SetEventSink(brokenSink)

	got := brokenServer.dispatch(&VFSRequest{Op: OpGetattr, Path: "/guest/repo/file.txt"})
	require.NoError(t, brokenSink.Close())

	assert.Equal(t, want, got)
	assert.Equal(t, -int32(syscall.EIO), got.Err)
	assert.Equal(t, healthy.server.Stats().Requests, brokenServer.Stats().Requests)
	assert.Equal(t, healthy.server.Stats().Errors, brokenServer.Stats().Errors)
	assert.Equal(t, healthy.server.Stats().ErrorsByKind, brokenServer.Stats().ErrorsByKind)
	assert.Greater(t, brokenSink.Stats().Errors, uint64(0),
		"the sink must actually have failed to write, not silently no-op")
}

// netPipeWithVSOCKAddr returns the client half of a net.Pipe plus a handler half
// whose RemoteAddr reports a vsock cid:port, so op records can be asserted on
// their session identity.
func netPipeWithVSOCKAddr(t *testing.T, addr string) (client net.Conn, handler fixedAddrConn) {
	t.Helper()
	clientConn, raw := net.Pipe()
	return clientConn, fixedAddrConn{
		Conn:   raw,
		remote: stubAddr{network: "vsock", value: addr},
	}
}

// TestClassifyVFSFailureFormatting documents the diagnostic helper format.
func TestClassifyVFSFailureFormatting(t *testing.T) {
	cause := &os.PathError{Op: "open", Path: "/x", Err: syscall.EMFILE}
	kind, original := classifyVFSFailure(-int32(syscall.EIO), cause)
	assert.Equal(t, observe.ErrKindEMFILE, kind)
	assert.True(t, strings.HasPrefix(original, "EIO <- "), "got %q", original)
	assert.Contains(t, original, "PathError")
	assert.Contains(t, original, "open /x: too many open files")

	kind, original = classifyVFSFailure(-int32(syscall.ENOSYS), nil)
	assert.Equal(t, observe.ErrKindOther, kind)
	assert.Equal(t, "ENOSYS", original)
}
