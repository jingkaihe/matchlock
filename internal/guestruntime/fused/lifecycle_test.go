package guestfused

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubFusedLocalPeer makes the guest-local vsock identity deterministic without
// a real AF_VSOCK socket (unit tests use AF_UNIX socketpairs).
func stubFusedLocalPeer(t *testing.T, peer fusedPeer) {
	t.Helper()
	previous := fusedLocalPeerAddrFn
	fusedLocalPeerAddrFn = func(int) fusedPeer { return peer }
	t.Cleanup(func() { fusedLocalPeerAddrFn = previous })
}

// socketpairClient returns a client on one end of a socketpair and closes the
// peer at cleanup. Records emitted for the client never need a live request.
func socketpairClient(t *testing.T) *VFSClient {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	client := newVFSClient(fds[0])
	t.Cleanup(func() {
		_ = client.Close()
		_ = syscall.Close(fds[1])
	})
	return client
}

// waitForFusedEvents polls the still-open sink file until pred is satisfied or
// the deadline expires. It tolerates a partially written final line because the
// sink's writer goroutine is asynchronous.
func waitForFusedEvents(t *testing.T, path string, pred func([]observe.Event) bool) []observe.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		events := readFusedEventsTolerant(t, path)
		if pred(events) {
			return events
		}
		if time.Now().After(deadline) {
			require.Failf(t, "timed out waiting for fused lifecycle records", "records: %+v", events)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// readFusedEventsTolerant decodes complete JSONL records, ignoring an
// incomplete trailing line that the writer goroutine is still emitting.
func readFusedEventsTolerant(t *testing.T, path string) []observe.Event {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		require.NoError(t, err)
	}
	var events []observe.Event
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event observe.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		events = append(events, event)
	}
	return events
}

// TestConnectLifecycleRecordsEveryAttemptAndTheSession locks the US-011 connect
// trail: each retry emits one record with its attempt number and real error,
// and the successful attempt carries the non-zero guest-local vsock port that
// correlates with the host session records.
func TestConnectLifecycleRecordsEveryAttemptAndTheSession(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	stubFusedLocalPeer(t, fusedPeer{CID: 2, Port: 4242})

	client := socketpairClient(t)
	attempts := 0
	dial := func() (*VFSClient, error) {
		attempts++
		if attempts < 3 {
			return nil, fmt.Errorf("dial vsock: connection refused (attempt %d)", attempts)
		}
		return client, nil
	}

	lifecycle := newFusedLifecycle("/workspace")
	connected, err := connectFusedVFS(lifecycle, dial, 3, 0)
	require.NoError(t, err)
	require.Same(t, client, connected)

	require.NoError(t, sink.Close())
	events := readFusedEvents(t, path)

	attemptRecords := eventsByReason(events, observe.ReasonConnectAttempt)
	require.Len(t, attemptRecords, 2, "one record per failed attempt")
	for i, record := range attemptRecords {
		assert.Equal(t, observe.SideGuest, record.Side)
		assert.Equal(t, observe.ComponentFused, record.Component)
		assert.Equal(t, observe.EventState, record.Event)
		assert.Equal(t, i+1, record.Attempt, "attempt numbers are 1-based and sequential")
		assert.NotEmpty(t, record.ErrKind)
		assert.True(t, observe.ValidErrKind(record.ErrKind), "unexpected err_kind %q", record.ErrKind)
		assert.Contains(t, record.ErrOriginal, "connection refused")
	}

	connectRecords := eventsByReason(events, observe.ReasonConnect)
	require.Len(t, connectRecords, 1)
	record := connectRecords[0]
	assert.Equal(t, observe.EventState, record.Event)
	assert.Equal(t, "/workspace", record.Mount)
	assert.NotEmpty(t, record.Session, "the success record carries the guest-local vsock identity")
	cid, port, found := strings.Cut(record.Session, ":")
	require.True(t, found, "session must be cid:port, got %q", record.Session)
	assert.Equal(t, "2", cid)
	assert.NotEqual(t, "0", port, "a connected vsock session has a non-zero local port")
	assert.Equal(t, "4242", port)
	require.NotNil(t, record.Counters)
	assert.Equal(t, uint64(0), record.Counters.Errors)
}

// TestConnectFailureStillReturnsTheDialError proves the lifecycle trail did not
// change the daemon's connect failure semantics: the last dial error is
// returned unchanged after the full retry budget.
func TestConnectFailureStillReturnsTheDialError(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	last := errors.New("dial vsock: no route to host")
	attempts := 0
	dial := func() (*VFSClient, error) {
		attempts++
		return nil, last
	}

	lifecycle := newFusedLifecycle("/workspace")
	client, err := connectFusedVFS(lifecycle, dial, 4, 0)
	require.Nil(t, client)
	require.ErrorIs(t, err, last)
	require.Equal(t, 4, attempts)

	require.NoError(t, sink.Close())
	events := readFusedEvents(t, path)
	assert.Len(t, eventsByReason(events, observe.ReasonConnectAttempt), 4)
	assert.Empty(t, eventsByReason(events, observe.ReasonConnect))
}

// TestWaitReasonHelper covers the three outcomes the daemon must distinguish:
// a clean stop, a serve-loop error and a daemon-requested unmount.
func TestWaitReasonHelper(t *testing.T) {
	tests := []struct {
		name             string
		waitErr          error
		unmountRequested bool
		want             string
	}{
		{name: "nil return", want: observe.ReasonWaitStopped},
		{name: "serve error", waitErr: errors.New("Failed to read from fuse conn: EIO"), want: observe.ReasonWaitError},
		{name: "unmount", unmountRequested: true, want: observe.ReasonWaitUnmount},
		{name: "error wins over unmount", waitErr: errors.New("boom"), unmountRequested: true, want: observe.ReasonWaitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fusedWaitReason(tt.waitErr, tt.unmountRequested))
		})
	}
}

// TestServeLogCapturesWaitOutcome proves the go-fuse logger tee records the
// serve-exit reason while still writing the original bytes to its destination.
func TestServeLogCapturesWaitOutcome(t *testing.T) {
	var out bytes.Buffer
	serveLog := newFusedServeLog(&out)

	serveLog.logger().Printf("Failed to read from fuse conn: %v", syscall.EIO)

	waitErr, unmount := serveLog.outcome()
	require.Error(t, waitErr)
	assert.Contains(t, waitErr.Error(), syscall.EIO.Error())
	assert.False(t, unmount)
	assert.Contains(t, out.String(), "Failed to read from fuse conn:")

	serveLog.logger().Printf("received ENODEV (unmount request), thread exiting")
	waitErr, unmount = serveLog.outcome()
	require.Error(t, waitErr)
	assert.True(t, unmount)
}

// TestWaitReturnedAndExitRecords locks the daemon's terminal trail: the serve
// loop outcome, the normal exit and an error exit are recorded with the
// underlying error, and `fatal` flushes before an os.Exit would lose them.
func TestWaitReturnedAndExitRecords(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	lifecycle := newFusedLifecycle("/workspace")
	lifecycle.mounted()
	lifecycle.markUnmount()
	lifecycle.waitReturned(nil, lifecycle.unmountRequested.Load())
	lifecycle.exitNormal()
	lifecycle.exitError(errors.New("mount failed: permission denied"))

	require.NoError(t, sink.Close())
	events := readFusedEvents(t, path)

	mounted := eventsByReason(events, observe.ReasonMount)
	require.Len(t, mounted, 1)
	assert.Equal(t, observe.EventState, mounted[0].Event)
	assert.Equal(t, "/workspace", mounted[0].Mount)

	wait := eventsByReason(events, observe.ReasonWaitUnmount)
	require.Len(t, wait, 1)
	assert.Empty(t, wait[0].ErrOriginal)

	require.Len(t, eventsByReason(events, observe.ReasonExitNormal), 1)

	exitErr := eventsByReason(events, observe.ReasonExitError)
	require.Len(t, exitErr, 1)
	assert.Equal(t, observe.EventState, exitErr[0].Event)
	assert.Contains(t, exitErr[0].ErrOriginal, "permission denied")
	assert.NotEmpty(t, exitErr[0].ErrKind)
}

// TestFatalFlushesExitRecord proves an error exit reaches the console even
// though Run leaves via os.Exit (which skips deferred cleanup).
func TestFatalFlushesExitRecord(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	lifecycle := newFusedLifecycle("/workspace")
	lifecycle.fatal(errors.New("failed to connect"))

	events := readFusedEvents(t, path)
	exitErr := eventsByReason(events, observe.ReasonExitError)
	require.Len(t, exitErr, 1)
	assert.Contains(t, exitErr[0].ErrOriginal, "failed to connect")
}

// TestHeartbeatEmitsCountersOnly locks the heartbeat contract: a shrunk
// interval produces at least one counters-only state record and no per-op
// records.
func TestHeartbeatEmitsCountersOnly(t *testing.T) {
	sink, path := newFusedTestSink(t)
	restore := setFusedEventSink(sink)
	defer restore()

	client := socketpairClient(t)
	client.stats.requests.Add(7)
	client.stats.errors.Add(3)
	client.stats.sessionsLost.Add(1)

	lifecycle := newFusedLifecycle("/workspace")
	lifecycle.setClient(client)

	stop := lifecycle.startHeartbeat(5 * time.Millisecond)
	events := waitForFusedEvents(t, path, func(events []observe.Event) bool {
		return len(eventsByReason(events, observe.ReasonHeartbeat)) > 0
	})
	stop()

	heartbeats := eventsByReason(events, observe.ReasonHeartbeat)
	require.NotEmpty(t, heartbeats)
	record := heartbeats[0]
	assert.Equal(t, observe.SideGuest, record.Side)
	assert.Equal(t, observe.ComponentFused, record.Component)
	assert.Equal(t, observe.EventState, record.Event)
	assert.Empty(t, record.Op, "a heartbeat carries counters, not an operation")
	require.NotNil(t, record.Counters)
	assert.Equal(t, uint64(7), record.Counters.Requests)
	assert.Equal(t, uint64(3), record.Counters.Errors)
	assert.Equal(t, uint64(1), record.Counters.SessionsLost)

	for _, event := range events {
		assert.Empty(t, event.Op, "heartbeat records contain no per-op entries")
		assert.Equal(t, observe.EventState, event.Event)
	}
}

// TestHeartbeatIntervalResolution covers the option helper: a valid duration is
// honoured and every bad value falls back to the default (never an error).
func TestHeartbeatIntervalResolution(t *testing.T) {
	fromMap := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}

	assert.Equal(t, 5*time.Second, fusedHeartbeatInterval(fromMap(map[string]string{fusedHeartbeatIntervalEnv: "5s"})))
	assert.Equal(t, defaultFusedHeartbeatInterval, fusedHeartbeatInterval(fromMap(nil)))
	assert.Equal(t, defaultFusedHeartbeatInterval, fusedHeartbeatInterval(fromMap(map[string]string{fusedHeartbeatIntervalEnv: "not-a-duration"})))
	assert.Equal(t, defaultFusedHeartbeatInterval, fusedHeartbeatInterval(fromMap(map[string]string{fusedHeartbeatIntervalEnv: "-3s"})))
	assert.Equal(t, defaultFusedHeartbeatInterval, fusedHeartbeatInterval(nil))
}

// TestHeartbeatUsesEnvironmentInterval proves the production resolver honours a
// shrunk MATCHLOCK_FUSED_HEARTBEAT_INTERVAL so an operator can tune the signal.
func TestHeartbeatUsesEnvironmentInterval(t *testing.T) {
	t.Setenv(fusedHeartbeatIntervalEnv, "250ms")
	assert.Equal(t, 250*time.Millisecond, fusedHeartbeatPeriodFn())
}

// eventsByReason filters decoded records by their reason.
func eventsByReason(events []observe.Event, reason string) []observe.Event {
	var out []observe.Event
	for _, event := range events {
		if event.Reason == reason {
			out = append(out, event)
		}
	}
	return out
}
