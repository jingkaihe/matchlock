//go:build linux

package guestagent

import (
	"encoding/json"
	"errors"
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
)

// newAgentTestSink installs a file-backed recorder for the duration of a test
// and returns it with its path. Tests Close the sink themselves before reading
// the file, because the writer is asynchronous.
func newAgentTestSink(t *testing.T) (*observe.Sink, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path, Level: slog.LevelDebug})
	t.Cleanup(setAgentEventSink(sink))
	t.Cleanup(func() { _ = sink.Close() })
	return sink, path
}

// readAgentEvents parses the JSONL records written to path.
func readAgentEvents(t *testing.T, path string) []map[string]any {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err, "reading %s", path)

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}

	var records []map[string]any
	for _, line := range strings.Split(trimmed, "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), "line %q must be JSON", line)
		records = append(records, record)
	}
	return records
}

func newAgentSocketpair(t *testing.T) (int, *os.File) {
	t.Helper()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	client := os.NewFile(uintptr(fds[1]), "agent-test-client")
	t.Cleanup(func() { _ = client.Close() })
	return fds[0], client
}

// newTestListenerFD returns a pipe read end the accept loops may close. The
// write end is closed by test cleanup.
func newTestListenerFD(t *testing.T) func(uint32) (int, error) {
	t.Helper()

	var fds [2]int
	require.NoError(t, syscall.Pipe(fds[:]))
	t.Cleanup(func() { _ = syscall.Close(fds[1]) })
	return func(uint32) (int, error) { return fds[0], nil }
}

// newTestListenerPipeFD returns a fresh raw pipe read end for a fake vsock
// listener, with the write end closed by test cleanup. Unlike an os.Pipe read
// end, the returned descriptor is not backed by an *os.File and therefore has
// no runtime finalizer.
//
// The ownership contract matters: listenFn's caller (serveReady /
// serveExecWithListener) takes ownership and closes the descriptor with
// syscall.Close. If the fixture leaked an *os.File instead, its finalizer would
// later close the same descriptor number again after the kernel had reused it
// for an unrelated file or socket, corrupting whichever test happened to be
// running. Each call allocates a new pipe because runServices binds two
// listeners.
func newTestListenerPipeFD(t *testing.T) (int, error) {
	t.Helper()

	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		return -1, err
	}
	t.Cleanup(func() { _ = syscall.Close(fds[1]) })
	return fds[0], nil
}

// onceAcceptFn accepts exactly one pre-seeded fd and blocks subsequent calls
// until stop is closed, so an accept loop can be stopped deterministically.
func onceAcceptFn(fd int, stop <-chan struct{}) func(int) (int, error) {
	var calls atomic.Int32
	return func(int) (int, error) {
		if calls.Add(1) == 1 {
			return fd, nil
		}
		<-stop
		return -1, os.ErrInvalid
	}
}

func TestServeReadyEmitsVsockAcceptAndCloseRecords(t *testing.T) {
	sink, path := newAgentTestSink(t)
	t.Cleanup(setVsockPeerAddrFn(func(int) vsockPeer {
		return vsockPeer{CID: 3, Port: 4242}
	}))

	server, client := newAgentSocketpair(t)
	listenFn := newTestListenerFD(t)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveReady(listenFn, onceAcceptFn(server, stop), stop)
	}()

	// The ready service answers readiness by accepting and immediately closing;
	// observing EOF on the client side means the accept path ran.
	readErr := make(chan error, 1)
	go func() {
		_, err := client.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("serveReady did not accept and close the ready connection")
	}

	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveReady did not stop")
	}
	require.NoError(t, sink.Close())

	records := readAgentEvents(t, path)
	require.Len(t, records, 2, "one accept and one close record")

	open := records[0]
	assert.Equal(t, observe.EventSessionOpen, open["event"])
	assert.Equal(t, observe.SideGuest, open["side"])
	assert.Equal(t, observe.ComponentAgent, open["component"])
	assert.Equal(t, "vsock:5002", open["listener"])
	assert.Equal(t, "3:4242", open["session"])

	closed := records[1]
	assert.Equal(t, observe.EventSessionClose, closed["event"])
	assert.Equal(t, "vsock:5002", closed["listener"])
	assert.Equal(t, "3:4242", closed["session"])
	assert.Equal(t, observe.ReasonCompleted, closed["reason"])
}

func TestServeExecWithListenerEmitsVsockAcceptAndCloseRecords(t *testing.T) {
	sink, path := newAgentTestSink(t)
	t.Cleanup(setVsockPeerAddrFn(func(int) vsockPeer {
		return vsockPeer{CID: 3, Port: 5252}
	}))

	server, client := newAgentSocketpair(t)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveExecWithListener(server, onceAcceptFn(server, stop), stop)
	}()

	// Closing the client makes handleExec hit EOF and close the connection,
	// which is what the close record must describe.
	require.NoError(t, client.Close())

	require.Eventually(t, func() bool {
		return sink.Stats().Written >= 2
	}, 5*time.Second, 10*time.Millisecond, "accept and close records must be written")

	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveExecWithListener did not stop")
	}
	require.NoError(t, sink.Close())

	records := readAgentEvents(t, path)
	require.Len(t, records, 2, "one accept and one close record")

	open := records[0]
	assert.Equal(t, observe.EventSessionOpen, open["event"])
	assert.Equal(t, "vsock:5000", open["listener"])
	assert.Equal(t, "3:5252", open["session"])

	closed := records[1]
	assert.Equal(t, observe.EventSessionClose, closed["event"])
	assert.Equal(t, "vsock:5000", closed["listener"])
	assert.Equal(t, "3:5252", closed["session"])
	assert.Equal(t, observe.ErrKindEOF, closed["err_kind"], "the agent's own EOF sentinel must classify as eof")
}

func TestExecSessionRecordsCommandAndExitCode(t *testing.T) {
	sink, path := newAgentTestSink(t)

	session := startExecSession(MsgTypeExec, "echo hello")
	session.finish(0, nil)
	// The end record is latched: a second finish must not duplicate it.
	session.finish(9, errors.New("late duplicate"))

	failed := startExecSession(MsgTypeExecPipe, "exit 7")
	failed.finish(7, errors.New("command failed"))

	require.NoError(t, sink.Close())

	records := readAgentEvents(t, path)
	require.Len(t, records, 4, "one latched start/end pair per exec session")

	start := records[0]
	assert.Equal(t, observe.EventOp, start["event"])
	assert.Equal(t, observe.ReasonExecStart, start["reason"])
	assert.Equal(t, "exec", start["op"])
	assert.Equal(t, "echo hello", start["command"])
	assert.Equal(t, observe.SideGuest, start["side"])
	assert.Equal(t, observe.ComponentAgent, start["component"])

	end := records[1]
	assert.Equal(t, observe.EventOp, end["event"])
	assert.Equal(t, observe.ReasonExecEnd, end["reason"])
	assert.Equal(t, "exec", end["op"])
	assert.Equal(t, "echo hello", end["command"])
	assert.Equal(t, float64(0), end["exit_code"], "a successful exit must still be recorded")

	pipeStart := records[2]
	assert.Equal(t, observe.ReasonExecStart, pipeStart["reason"])
	assert.Equal(t, "exec_pipe", pipeStart["op"])
	assert.Equal(t, "exit 7", pipeStart["command"])

	pipeEnd := records[3]
	assert.Equal(t, observe.ReasonExecEnd, pipeEnd["reason"])
	assert.Equal(t, "exec_pipe", pipeEnd["op"])
	assert.Equal(t, float64(7), pipeEnd["exit_code"])
	assert.Equal(t, observe.ErrKindOther, pipeEnd["err_kind"])
	assert.Contains(t, pipeEnd["err_original"], "command failed")
}

func TestSendMessageCountsWriteErrorsWithoutChangingResult(t *testing.T) {
	readFile, writeFile, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, readFile.Close())
	defer writeFile.Close()

	before := relayWriteErrors()

	// The reader is gone, so both the header and the payload write fail. The
	// call must still return normally: sendMessage keeps ignoring the errors.
	sendMessage(int(writeFile.Fd()), MsgTypeStdout, []byte("hello"))

	assert.Equal(t, before+2, relayWriteErrors(), "both failed writes must be counted")
}

func TestAgentRecordsNeverBreakAcceptLoops(t *testing.T) {
	// A regular file used as a parent directory makes every sink write fail.
	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o644))
	sink := observe.NewSink(observe.Options{
		Path:  filepath.Join(blocker, "logs", "events.jsonl"),
		Level: slog.LevelDebug,
	})
	t.Cleanup(setAgentEventSink(sink))

	server, client := newAgentSocketpair(t)
	listenFn := newTestListenerFD(t)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveReady(listenFn, onceAcceptFn(server, stop), stop)
	}()

	readErr := make(chan error, 1)
	go func() {
		_, err := client.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("serveReady blocked because its event recorder failed")
	}

	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveReady did not stop with a broken recorder")
	}
	require.NoError(t, sink.Close())
	assert.Positive(t, sink.Stats().Errors, "sink-side failures must be counted, not returned")
}
