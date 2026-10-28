package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// sessionDumpFakeVM is the fake VM capability set behind the SIGUSR1 dump: the
// always-on session snapshot, the host event sink and the process counter
// snapshot. Embedding mockVM keeps it a valid base VM (with the diagnostic
// interfaces optional, exactly as in production).
type sessionDumpFakeVM struct {
	mockVM

	sessions []vfs.SessionInfo
	sink     *observe.Sink
	stats    sandbox.VFSStats
}

func (m *sessionDumpFakeVM) VFSSessions() []vfs.SessionInfo { return m.sessions }
func (m *sessionDumpFakeVM) VFSEventSink() *observe.Sink    { return m.sink }
func (m *sessionDumpFakeVM) VFSStats() sandbox.VFSStats     { return m.stats }

// recordedSessionDump is the subset of the JSONL schema these tests assert on.
type recordedSessionDump struct {
	TS              string            `json:"ts"`
	VMID            string            `json:"vm_id"`
	Side            string            `json:"side"`
	Component       string            `json:"component"`
	Event           string            `json:"event"`
	Reason          string            `json:"reason"`
	Session         string            `json:"session"`
	Mount           string            `json:"mount"`
	Op              string            `json:"op"`
	ErrKind         string            `json:"err_kind"`
	ErrOriginal     string            `json:"err_original"`
	SessionID       uint64            `json:"session_id"`
	SessionState    string            `json:"session_state"`
	CloseReason     string            `json:"close_reason"`
	SessionRequests uint64            `json:"session_requests"`
	SessionErrors   uint64            `json:"session_errors"`
	Counters        *observe.Counters `json:"counters"`
}

func newSessionDumpSink(t *testing.T) (*observe.Sink, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: slog.LevelInfo})
	t.Cleanup(func() { _ = sink.Close() })
	return sink, path
}

// closeSessionDumpSink flushes the asynchronous sink before the records are
// read. Reading an open sink file would race the writer goroutine.
func closeSessionDumpSink(t *testing.T, sink *observe.Sink) {
	t.Helper()
	require.NoError(t, sink.Close())
}

func readSessionDumpRecords(t *testing.T, path string) []recordedSessionDump {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)

	var records []recordedSessionDump
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record recordedSessionDump
		require.NoError(t, json.Unmarshal([]byte(line), &record), "record line %q", line)
		records = append(records, record)
	}
	return records
}

// TestHandleSessionDumpSignalEmitsStateRecords is acceptance criterion 1: a
// fake VM with two sessions yields exactly two `state` records and the
// one-line-per-session stderr summary.
func TestHandleSessionDumpSignalEmitsStateRecords(t *testing.T) {
	sink, path := newSessionDumpSink(t)
	vm := &sessionDumpFakeVM{
		mockVM: mockVM{id: "vm-session-dump"},
		sessions: []vfs.SessionInfo{
			{
				ID:          11,
				Session:     "3:5001",
				Mount:       "/guest/repo",
				State:       vfs.SessionStateOpen,
				Requests:    7,
				Errors:      2,
				LastOp:      "read",
				ErrKind:     observe.ErrKindEOF,
				ErrOriginal: "*fs.PathError: read /guest/repo/x: EOF",
			},
			{
				ID:          12,
				Session:     "3:5002",
				Mount:       "/guest/data",
				State:       vfs.SessionStateClosed,
				CloseReason: observe.ReasonDiagnostic,
				Requests:    3,
				Errors:      1,
			},
		},
		sink: sink,
		stats: sandbox.VFSStats{VFSStats: vfs.VFSStats{
			Requests:     10,
			Errors:       3,
			SessionsOpen: 1,
			SessionsLost: 1,
		}},
	}

	var summary bytes.Buffer
	emitted := handleSessionDumpSignal(vm, nil, &summary)
	require.Equal(t, 2, emitted)
	closeSessionDumpSink(t, sink)

	records := readSessionDumpRecords(t, path)
	require.Len(t, records, 2, "one state record per dumped session")

	first := records[0]
	assert.Equal(t, observe.EventState, first.Event)
	assert.Equal(t, observe.ReasonSessionDump, first.Reason)
	assert.Equal(t, observe.SideHost, first.Side)
	assert.Equal(t, observe.ComponentVFS, first.Component)
	assert.Equal(t, "vm-session-dump", first.VMID)
	assert.Equal(t, "3:5001", first.Session)
	assert.Equal(t, "/guest/repo", first.Mount)
	assert.Equal(t, uint64(11), first.SessionID)
	assert.Equal(t, vfs.SessionStateOpen, first.SessionState)
	assert.Equal(t, uint64(7), first.SessionRequests)
	assert.Equal(t, uint64(2), first.SessionErrors)
	assert.Equal(t, "read", first.Op)
	assert.Equal(t, observe.ErrKindEOF, first.ErrKind)
	assert.Contains(t, first.ErrOriginal, "*fs.PathError")
	require.NotNil(t, first.Counters)
	assert.Equal(t, uint64(10), first.Counters.Requests)
	assert.Equal(t, uint64(1), first.Counters.SessionsOpen)
	assert.Equal(t, uint64(1), first.Counters.SessionsLost)

	second := records[1]
	assert.Equal(t, "3:5002", second.Session)
	assert.Equal(t, vfs.SessionStateClosed, second.SessionState)
	assert.Equal(t, observe.ReasonDiagnostic, second.CloseReason)

	lines := strings.Split(strings.TrimSpace(summary.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "vfs session vm=vm-session-dump")
	assert.Contains(t, lines[0], "session=3:5001")
	assert.Contains(t, lines[0], "mount=/guest/repo")
	assert.Contains(t, lines[0], "state=open")
	assert.Contains(t, lines[0], "last_op=read")
	assert.Contains(t, lines[1], "session=3:5002")
	assert.Contains(t, lines[1], "state=closed")
	assert.Contains(t, lines[1], "close_reason=diagnostic")
}

// TestHandleSessionDumpSignalNoVM is acceptance criterion 2: a dump without a
// VM emits exactly one informative record and never panics.
func TestHandleSessionDumpSignalNoVM(t *testing.T) {
	sink, path := newSessionDumpSink(t)

	var summary bytes.Buffer
	emitted := handleSessionDumpSignal(nil, sink, &summary)
	require.Equal(t, 1, emitted)
	closeSessionDumpSink(t, sink)

	records := readSessionDumpRecords(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, observe.EventState, records[0].Event)
	assert.Equal(t, observe.ReasonSessionDumpNoVM, records[0].Reason)
	assert.Equal(t, observe.SideHost, records[0].Side)
	assert.Contains(t, summary.String(), "no virtual machine")
}

// TestHandleSessionDumpSignalNilSinkIsSafe proves a dump never depends on a
// working sink: with no sink at all it still writes the summary and reports the
// informative record without panicking.
func TestHandleSessionDumpSignalNilSinkIsSafe(t *testing.T) {
	var summary bytes.Buffer
	assert.NotPanics(t, func() {
		assert.Equal(t, 1, handleSessionDumpSignal(nil, nil, &summary))
	})
	assert.Contains(t, summary.String(), "no virtual machine")

	vm := &sessionDumpFakeVM{
		mockVM:   mockVM{id: "vm-no-sink"},
		sessions: []vfs.SessionInfo{{ID: 1, Session: "3:5001", Mount: "/guest/repo", State: vfs.SessionStateOpen}},
	}
	summary.Reset()
	assert.NotPanics(t, func() {
		assert.Equal(t, 0, handleSessionDumpSignal(vm, nil, &summary))
	})
	assert.Contains(t, summary.String(), "session=3:5001")
}

// TestHandleSessionDumpSignalUnsupportedBackend covers a VM that cannot
// enumerate sessions: one informative record, no panic.
func TestHandleSessionDumpSignalUnsupportedBackend(t *testing.T) {
	sink, path := newSessionDumpSink(t)
	vm := &mockVM{id: "vm-plain"}

	var summary bytes.Buffer
	emitted := handleSessionDumpSignal(vm, sink, &summary)
	require.Equal(t, 1, emitted)
	closeSessionDumpSink(t, sink)

	records := readSessionDumpRecords(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, observe.ReasonSessionDumpUnsupported, records[0].Reason)
	assert.Equal(t, "vm-plain", records[0].VMID)
	assert.Contains(t, summary.String(), "backend does not expose VFS sessions")
}

// TestStartSessionDumpSignalHandlesSIGUSR1 drives the real signal goroutine
// through the notify seam, proving the additive handler is wired and that
// stopping it detaches the signal and waits for the goroutine.
func TestStartSessionDumpSignalHandlesSIGUSR1(t *testing.T) {
	var notified chan<- os.Signal
	var stopped atomic.Bool
	originalNotify, originalStop := sessionDumpSignalNotify, sessionDumpSignalStop
	sessionDumpSignalNotify = func(ch chan<- os.Signal, _ ...os.Signal) { notified = ch }
	sessionDumpSignalStop = func(chan<- os.Signal) { stopped.Store(true) }
	t.Cleanup(func() {
		sessionDumpSignalNotify, sessionDumpSignalStop = originalNotify, originalStop
	})

	sink, path := newSessionDumpSink(t)
	vm := &sessionDumpFakeVM{
		mockVM:   mockVM{id: "vm-signal"},
		sessions: []vfs.SessionInfo{{ID: 1, Session: "3:5001", Mount: "/guest/repo", State: vfs.SessionStateOpen}},
		sink:     sink,
	}
	h := NewHandler(nil, strings.NewReader(""), io.Discard)
	h.vm = vm

	var summary bytes.Buffer
	stop := h.startSessionDumpSignal(context.Background(), &summary)
	require.NotNil(t, notified, "SIGUSR1 must be registered on a dedicated channel")

	notified <- syscall.SIGUSR1

	require.Eventually(t, func() bool {
		return strings.Contains(summary.String(), "session=3:5001")
	}, 2*time.Second, 5*time.Millisecond, "summary line must be written after SIGUSR1")

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stopping the session dump signal handler blocked")
	}
	assert.True(t, stopped.Load(), "SIGUSR1 handler must be detached on stop")

	closeSessionDumpSink(t, sink)
	records := readSessionDumpRecords(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, observe.ReasonSessionDump, records[0].Reason)
	assert.Equal(t, "3:5001", records[0].Session)
}

// TestSessionDumpSinkCacheKeepsLastVMSink proves a dump without a current VM can
// still record into the most recently created VM's timeline, and that a backend
// without a sink does not overwrite (or panic on) that cache.
func TestSessionDumpSinkCacheKeepsLastVMSink(t *testing.T) {
	sink, _ := newSessionDumpSink(t)
	vm := &sessionDumpFakeVM{mockVM: mockVM{id: "vm-cached"}, sink: sink}

	h := NewHandler(nil, strings.NewReader(""), io.Discard)
	require.Nil(t, h.sessionDumpFallbackSink())

	h.cacheSessionDumpSink(vm)
	assert.Same(t, sink, h.sessionDumpFallbackSink())

	h.cacheSessionDumpSink(nil)
	assert.Same(t, sink, h.sessionDumpFallbackSink(), "a nil VM must not clear the cache")

	h.cacheSessionDumpSink(&mockVM{id: "vm-plain"})
	assert.Same(t, sink, h.sessionDumpFallbackSink(), "a backend without a sink must not clear the cache")
}

// TestSessionDumpRecordsAreSingleLineJSONL keeps the emitted timeline parseable
// as JSONL even when the original error contains a newline.
func TestSessionDumpRecordsAreSingleLineJSONL(t *testing.T) {
	sink, path := newSessionDumpSink(t)
	vm := &sessionDumpFakeVM{
		mockVM: mockVM{id: "vm-multiline"},
		sessions: []vfs.SessionInfo{{
			ID:          1,
			Session:     "3:5001",
			Mount:       "/guest/repo",
			State:       vfs.SessionStateOpen,
			ErrOriginal: "line one\nline two",
		}},
		sink: sink,
	}
	require.Equal(t, 1, handleSessionDumpSignal(vm, nil, io.Discard))
	closeSessionDumpSink(t, sink)

	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	scanner := bufio.NewScanner(file)
	lines := 0
	for scanner.Scan() {
		lines++
		var record recordedSessionDump
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
	}
	require.NoError(t, scanner.Err())
	assert.Equal(t, 1, lines)
}
