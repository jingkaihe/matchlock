package sandbox

import (
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/internal/testutil"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedRelayEvent is the subset of the JSONL schema these tests assert on.
type recordedRelayEvent struct {
	TS        string  `json:"ts"`
	VMID      string  `json:"vm_id"`
	Side      string  `json:"side"`
	Component string  `json:"component"`
	Event     string  `json:"event"`
	Reason    string  `json:"reason"`
	Session   string  `json:"session"`
	Op        string  `json:"op"`
	DurMS     float64 `json:"dur_ms"`
	ErrKind   string  `json:"err_kind"`
}

// relayEventFixture owns a debug-level sink writing to a temp JSONL file.
type relayEventFixture struct {
	sink *observe.Sink
	path string
}

func newRelayEventFixture(t *testing.T) *relayEventFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: slog.LevelDebug})
	t.Cleanup(func() { _ = sink.Close() })
	return &relayEventFixture{sink: sink, path: path}
}

func readRelayEvents(t *testing.T, path string) []recordedRelayEvent {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)

	var records []recordedRelayEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record recordedRelayEvent
		require.NoError(t, json.Unmarshal([]byte(line), &record), "line %q", line)
		records = append(records, record)
	}
	return records
}

// waitRelayEvents polls until at least want records have been written. The sink
// is asynchronous, and the close record is emitted after the relay handler
// returns, so the test must not race the writer goroutine.
func waitRelayEvents(t *testing.T, f *relayEventFixture, want int) []recordedRelayEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		records := readRelayEvents(t, f.path)
		if len(records) >= want {
			return records
		}
		if time.Now().After(deadline) {
			require.NoError(t, f.sink.Close())
			return readRelayEvents(t, f.path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func filterRelayEvents(records []recordedRelayEvent, name string) []recordedRelayEvent {
	var matches []recordedRelayEvent
	for _, record := range records {
		if record.Event == name {
			matches = append(matches, record)
		}
	}
	return matches
}

// TestExecRelayEmitsSessionLifecycleRecords runs an exec round trip through a
// real Unix socket and asserts the relay records exactly one session_open and
// one session_close carrying the method name.
func TestExecRelayEmitsSessionLifecycleRecords(t *testing.T) {
	machine := newFakeMachine()
	fixture := newRelayEventFixture(t)
	sb := &Sandbox{
		id:        "vm-relay",
		config:    &api.Config{},
		machine:   machine,
		eventSink: fixture.sink,
	}
	// No explicit logPaths: the zero value keeps the prefix default.

	// Use a short path — macOS limits Unix socket paths to 104 bytes.
	dir := testutil.ShortTempDir(t)
	socketPath := dir + "/exec.sock"

	relay, err := sb.StartExecRelay(socketPath)
	require.NoError(t, err, "start exec relay")
	require.NotNil(t, relay)
	t.Cleanup(relay.Stop)

	conn, err := net.Dial("unix", socketPath)
	require.NoError(t, err, "dial exec relay")

	reqData, err := json.Marshal(relayExecRequest{Command: "noop"})
	require.NoError(t, err, "marshal request")
	require.NoError(t, sendRelayMsg(conn, relayMsgExec, reqData), "send exec request")

	select {
	case <-machine.execStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not start")
	}
	close(machine.release)

	msgType, _, err := readRelayMsg(conn)
	require.NoError(t, err, "read exec result")
	require.Equal(t, relayMsgExecResult, msgType)
	require.NoError(t, conn.Close())

	records := waitRelayEvents(t, fixture, 2)
	opens := filterRelayEvents(records, observe.EventSessionOpen)
	closes := filterRelayEvents(records, observe.EventSessionClose)

	require.Len(t, opens, 1, "exactly one session_open per relay connection")
	require.Len(t, closes, 1, "exactly one session_close per relay connection")

	assert.Equal(t, observe.SideHost, opens[0].Side)
	assert.Equal(t, observe.ComponentExecRelay, opens[0].Component)
	assert.Equal(t, "vm-relay", opens[0].VMID)
	assert.Equal(t, "exec", opens[0].Op)
	assert.NotEmpty(t, opens[0].Session, "session must identify the peer")

	assert.Equal(t, observe.ComponentExecRelay, closes[0].Component)
	assert.Equal(t, "exec", closes[0].Op)
	assert.Equal(t, "vm-relay", closes[0].VMID)
	assert.Equal(t, opens[0].Session, closes[0].Session, "open and close records must correlate")
	assert.GreaterOrEqual(t, closes[0].DurMS, 0.0)
}

// TestExecRelayClientDisconnectRecord asserts the cancellation watcher records
// a session_close with reason client_disconnect when the peer drops mid-session,
// and that only one close record is produced.
func TestExecRelayClientDisconnectRecord(t *testing.T) {
	machine := newFakeMachine()
	fixture := newRelayEventFixture(t)
	sb := &Sandbox{config: &api.Config{}, machine: machine}
	relay := NewExecRelayWithEventSink(sb, fixture.sink, observe.PathModePrefix, "vm-relay")

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	reqData, err := json.Marshal(relayExecRequest{Command: "noop"})
	require.NoError(t, err, "marshal request")

	done := make(chan struct{})
	go func() {
		relay.handleExecPipe(serverConn, reqData)
		close(done)
	}()

	<-machine.execStarted

	// Closing the client mid-session is the disconnect the watcher detects.
	require.NoError(t, clientConn.Close(), "close client conn")

	select {
	case <-machine.ctxCanceled:
	case <-time.After(5 * time.Second):
		require.Fail(t, "expected context cancellation on disconnect")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for relay")
	}

	records := waitRelayEvents(t, fixture, 2)
	opens := filterRelayEvents(records, observe.EventSessionOpen)
	closes := filterRelayEvents(records, observe.EventSessionClose)

	require.Len(t, opens, 1, "exactly one session_open per relay connection")
	require.Len(t, closes, 1, "exactly one session_close per relay connection")
	assert.Equal(t, observe.ReasonClientDisconnect, closes[0].Reason)
	assert.Equal(t, "exec_pipe", closes[0].Op)
	assert.NotEmpty(t, closes[0].ErrKind)
}

// TestExecRelayRecordsHeaderFailure asserts a client that never sends a
// complete header still produces one open and one close record with the
// read_header reason instead of vanishing silently.
func TestExecRelayRecordsHeaderFailure(t *testing.T) {
	fixture := newRelayEventFixture(t)
	sb := &Sandbox{config: &api.Config{}}
	relay := NewExecRelayWithEventSink(sb, fixture.sink, observe.PathModePrefix, "vm-relay")

	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		relay.handleConn(serverConn)
		close(done)
	}()

	require.NoError(t, clientConn.Close(), "close client before sending a header")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for relay")
	}

	records := waitRelayEvents(t, fixture, 2)
	closes := filterRelayEvents(records, observe.EventSessionClose)
	require.Len(t, closes, 1)
	assert.Equal(t, observe.ReasonReadHeader, closes[0].Reason)
	assert.Equal(t, observe.ErrKindEOF, closes[0].ErrKind)
}

// TestExecRelayBrokenSinkDoesNotChangeResult proves instrumentation can never
// break an operation: a sink whose parent is a regular file fails every write,
// and the relay still returns its normal result.
func TestExecRelayBrokenSinkDoesNotChangeResult(t *testing.T) {
	machine := newFakeMachine()
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	sink := observe.NewSink(observe.Options{
		Path:  filepath.Join(blocker, "events.jsonl"),
		Level: slog.LevelDebug,
	})
	t.Cleanup(func() { _ = sink.Close() })

	sb := &Sandbox{config: &api.Config{}, machine: machine}
	relay := NewExecRelayWithEventSink(sb, sink, observe.PathModePrefix, "vm-relay")

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	reqData, err := json.Marshal(relayExecRequest{Command: "noop"})
	require.NoError(t, err, "marshal request")

	done := make(chan struct{})
	go func() {
		relay.handleExecPipe(serverConn, reqData)
		close(done)
	}()

	<-machine.execStarted
	close(machine.release)

	exitType, exitData, err := readRelayMsg(clientConn)
	require.NoError(t, err, "read exit frame")
	require.Equal(t, relayMsgExit, exitType)
	require.Len(t, exitData, 4)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for relay")
	}

	// The sink counted the failures instead of returning them. Close flushes
	// the writer goroutine, so the counted failures are observable here.
	require.NoError(t, sink.Close())
	assert.NotZero(t, sink.Stats().Errors, "broken sink must be counted, not returned")
}

// TestExecRelaySessionRecordsGatedAtDebug asserts nothing is written when the
// sink level is above debug, so the per-connection path stays cheap.
func TestExecRelaySessionRecordsGatedAtDebug(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: slog.LevelInfo})
	t.Cleanup(func() { _ = sink.Close() })

	sb := &Sandbox{config: &api.Config{}, machine: newFakeMachine()}
	relay := NewExecRelayWithEventSink(sb, sink, observe.PathModePrefix, "vm-relay")

	serverConn, clientConn := net.Pipe()
	reqData, err := json.Marshal(relayExecRequest{Command: "noop"})
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		relay.handleExecPipe(serverConn, reqData)
		close(done)
	}()
	<-sb.machine.(*fakeMachine).execStarted
	close(sb.machine.(*fakeMachine).release)
	_, _, err = readRelayMsg(clientConn)
	require.NoError(t, err)
	<-done
	require.NoError(t, serverConn.Close())
	require.NoError(t, clientConn.Close())

	require.NoError(t, sink.Close())
	assert.Empty(t, readRelayEvents(t, path), "debug records must be gated off at info level")
}

// TestRelayMethodName covers the relay method mapping recorded in events.
func TestRelayMethodName(t *testing.T) {
	assert.Equal(t, "exec", relayMethodName(relayMsgExec))
	assert.Equal(t, "exec_interactive", relayMethodName(relayMsgExecInteractive))
	assert.Equal(t, "exec_pipe", relayMethodName(relayMsgExecPipe))
	assert.Equal(t, "port_forward", relayMethodName(relayMsgPortForward))
	assert.Equal(t, "allow_list_add", relayMethodName(relayMsgAllowListAdd))
	assert.Equal(t, "allow_list_delete", relayMethodName(relayMsgAllowListDelete))
	assert.Equal(t, "unknown", relayMethodName(99))
}

// TestRedactRelayAddr covers the configured redaction mode for relay peers: a
// Unix socket path is never emitted verbatim in prefix mode.
func TestRedactRelayAddr(t *testing.T) {
	path := "/Users/alice/work/repo/exec.sock"
	assert.Equal(t, "/Users/alice/...", redactRelayAddr(path, observe.PathModePrefix))
	assert.Equal(t, path, redactRelayAddr(path, observe.PathModeFull))
	assert.Equal(t, observe.RedactPath(observe.PathModeHash, path), redactRelayAddr(path, observe.PathModeHash))
	assert.Equal(t, "pipe", redactRelayAddr("pipe", observe.PathModePrefix))
}
