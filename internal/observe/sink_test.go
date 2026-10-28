package observe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixedClock(t *testing.T) Clock {
	t.Helper()
	now := time.Date(2026, 10, 27, 12, 34, 56, 0, time.UTC)
	return func() time.Time { return now }
}

// readEventLines parses every JSONL record in path.
func readEventLines(t *testing.T, path string) []map[string]any {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err, "reading %s", path)

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}

	lines := strings.Split(trimmed, "\n")
	events := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &event), "line %q must be JSON", line)
		events = append(events, event)
	}
	return events
}

func eventIDs(t *testing.T, path string) []string {
	t.Helper()

	records := readEventLines(t, path)
	ids := make([]string, 0, len(records))
	for _, record := range records {
		id, ok := record["vm_id"].(string)
		require.True(t, ok, "every record must carry vm_id, got %v", record)
		ids = append(ids, id)
	}
	return ids
}

func TestNilSinkIsNoOp(t *testing.T) {
	var sink *Sink

	assert.False(t, sink.Enabled())
	assert.False(t, sink.EnabledAt(slog.LevelDebug))
	assert.Zero(t, sink.Dropped())
	assert.Equal(t, Counters{}, sink.Counters())
	assert.Equal(t, SinkStats{}, sink.Stats())

	sink.Emit(Event{TS: "2026-10-27T12:34:56Z", Component: ComponentVFS})
	require.NoError(t, sink.Close())
	assert.Nil(t, sink.pending())
}

func TestSinkLevelGatingWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "events.jsonl")
	sink := NewSink(Options{Path: path, Level: LevelOff, Clock: fixedClock(t)})

	assert.False(t, sink.Enabled(), "LevelOff must disable the sink")
	assert.False(t, sink.EnabledAt(slog.LevelError))
	assert.True(t, sink.Stats().Enabled == false)

	for i := 0; i < 100; i++ {
		sink.Emit(Event{Component: ComponentVFS, Event: EventSessionOpen, VMID: fmt.Sprintf("vm-%d", i)})
	}
	require.NoError(t, sink.Close())

	assert.Zero(t, sink.Dropped(), "a disabled sink must not enqueue records")
	assert.Zero(t, sink.Stats().Emitted)
	assert.Zero(t, sink.Stats().Written)
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), "a disabled sink must not create its file, got err=%v", err)
}

func TestSinkEmitFastPathAllocatesNothingWhenLevelOff(t *testing.T) {
	sink := NewSink(Options{
		Path:  filepath.Join(t.TempDir(), "logs", "events.jsonl"),
		Level: LevelOff,
		Clock: fixedClock(t),
	})
	t.Cleanup(func() { _ = sink.Close() })

	event := Event{Component: ComponentVFS, Event: EventOp}
	allocs := testing.AllocsPerRun(500, func() {
		sink.Emit(event)
	})
	assert.Zero(t, allocs, "a level-off Emit must be an atomic check only")
}

func TestSinkEnabledAtHonoursThreshold(t *testing.T) {
	info := NewSink(Options{Path: filepath.Join(t.TempDir(), "e.jsonl"), Level: slog.LevelInfo})
	t.Cleanup(func() { _ = info.Close() })
	assert.True(t, info.Enabled())
	assert.False(t, info.EnabledAt(slog.LevelDebug))
	assert.True(t, info.EnabledAt(slog.LevelInfo))
	assert.True(t, info.EnabledAt(slog.LevelError))

	debug := NewSink(Options{Path: filepath.Join(t.TempDir(), "e.jsonl"), Level: slog.LevelDebug})
	t.Cleanup(func() { _ = debug.Close() })
	assert.True(t, debug.EnabledAt(slog.LevelDebug))
}

func TestSinkWritesJSONLRecordWithClockAndCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := NewSink(Options{Path: path, Level: slog.LevelDebug, Clock: fixedClock(t)})

	sink.Emit(Event{
		VMID:      "vm-1",
		Side:      SideHost,
		Component: ComponentVFS,
		Event:     EventSessionOpen,
		Session:   "3:5001",
	})
	require.NoError(t, sink.Close())

	records := readEventLines(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, "2026-10-27T12:34:56Z", records[0]["ts"])
	assert.Equal(t, "vm-1", records[0]["vm_id"])
	assert.Equal(t, EventSessionOpen, records[0]["event"])
	assert.Equal(t, "3:5001", records[0]["session"])
	assert.Contains(t, records[0], "counters", "records must carry the dropped counter block")

	counters, ok := records[0]["counters"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, counters, "dropped", "zero drops are omitted")

	stats := sink.Stats()
	assert.Equal(t, uint64(1), stats.Emitted)
	assert.Equal(t, uint64(1), stats.Written)
	assert.Empty(t, stats.LastError)
}

func TestSinkDropOldestKeepsNewestRecords(t *testing.T) {
	const queueLen = 4
	const total = 7
	const wantDropped = total - queueLen

	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	// The writer goroutine is deliberately not started so the bounded queue can
	// be inspected deterministically.
	sink := newSink(Options{Path: path, Level: slog.LevelDebug, QueueLen: queueLen, Clock: fixedClock(t)})

	for i := 0; i < total; i++ {
		sink.Emit(Event{
			VMID:      fmt.Sprintf("vm-%d", i),
			Component: ComponentVFS,
			Event:     EventOp,
		})
	}

	assert.Equal(t, uint64(wantDropped), sink.Dropped())

	queued := sink.pending()
	require.Len(t, queued, queueLen, "the queue must stay bounded")
	for i, event := range queued {
		assert.Equal(t, fmt.Sprintf("vm-%d", queueLen-1+i), event.VMID,
			"drop-oldest must keep the newest records only")
		require.NotNil(t, event.Counters, "queued records must carry counters")
	}

	// The record that arrives after K drops must report the running drop count,
	// and it must be a copy so callers sharing a *Counters cannot race.
	shared := &Counters{Requests: 99}
	sink.Emit(Event{VMID: "vm-shared", Component: ComponentVFS, Event: EventOp, Counters: shared})
	queued = sink.pending()
	last := queued[len(queued)-1]
	require.NotNil(t, last.Counters)
	assert.Equal(t, wantDropped, int(last.Counters.Dropped))
	assert.Equal(t, uint64(99), last.Counters.Requests)
	assert.Zero(t, shared.Dropped, "Emit must not mutate the caller's counters")
	assert.Equal(t, uint64(wantDropped+1), sink.Dropped())

	// Nothing was lost beyond the documented drops: flushing the surviving
	// queue writes the newest records in order.
	sink.start()
	require.NoError(t, sink.Close())

	ids := eventIDs(t, path)
	assert.Equal(t, []string{"vm-4", "vm-5", "vm-6", "vm-shared"}, ids)
}

func TestSinkRotationKeepsOneGenerationAndContinuesWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := NewSink(Options{
		Path:     path,
		Level:    slog.LevelDebug,
		MaxBytes: 400,
		Clock:    fixedClock(t),
	})

	for i := 0; i < 12; i++ {
		sink.Emit(Event{
			VMID:        fmt.Sprintf("vm-%02d", i),
			Component:   ComponentVFS,
			Event:       EventOp,
			ErrOriginal: strings.Repeat("x", 120),
		})
	}
	require.NoError(t, sink.Close())

	stats := sink.Stats()
	require.GreaterOrEqual(t, stats.Rotations, uint64(1), "records must exceed MaxBytes and rotate")
	assert.Empty(t, stats.LastError)

	rotated := path + ".1"
	_, err := os.Stat(rotated)
	require.NoError(t, err, "exactly one rotated generation must exist")

	currentIDs := eventIDs(t, path)
	require.NotEmpty(t, currentIDs)
	assert.Equal(t, "vm-11", currentIDs[len(currentIDs)-1], "new records must go to the current file")
	assert.Less(t, len(currentIDs), 12, "the current file must have been restarted")

	rotatedIDs := eventIDs(t, rotated)
	require.NotEmpty(t, rotatedIDs)
	assert.Less(t, rotatedIDs[len(rotatedIDs)-1], currentIDs[0], "the rotated generation must hold older records")

	_, err = os.Stat(path + ".2")
	assert.True(t, os.IsNotExist(err), "only a single rotated generation is kept")
}

func TestSinkBrokenPathNeverChangesOperationResult(t *testing.T) {
	sentinel := errors.New("operation failed")
	operation := func(sink *Sink) (string, error) {
		sink.Emit(Event{Component: ComponentVFS, Event: EventSessionClose, Reason: ReasonReadHeader})
		return "normal-value", sentinel
	}

	healthy := NewSink(Options{Path: filepath.Join(t.TempDir(), "logs", "events.jsonl"), Level: slog.LevelDebug})
	wantValue, wantErr := operation(healthy)
	require.NoError(t, healthy.Close())

	// A regular file used as a parent directory makes both MkdirAll and the
	// subsequent open fail on every write attempt.
	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o644))
	broken := NewSink(Options{
		Path:  filepath.Join(blocker, "logs", "events.jsonl"),
		Level: slog.LevelDebug,
	})

	gotValue, gotErr := operation(broken)
	require.NoError(t, broken.Close())

	assert.Equal(t, wantValue, gotValue)
	assert.Equal(t, wantErr, gotErr)
	assert.ErrorIs(t, gotErr, sentinel)

	stats := broken.Stats()
	assert.Positive(t, stats.Errors, "sink-side failures must be counted")
	assert.NotEmpty(t, stats.LastError, "sink-side failures must be retained for diagnosis")
}

func TestSinkPathPointingAtDirectoryNeverFailsCallers(t *testing.T) {
	dir := t.TempDir()
	sink := NewSink(Options{Path: dir, Level: slog.LevelDebug})

	sink.Emit(Event{Component: ComponentVFS, Event: EventState})
	require.NoError(t, sink.Close())

	stats := sink.Stats()
	assert.Positive(t, stats.Errors)
	assert.NotEmpty(t, stats.LastError)
}

func TestSinkEmptyPathIsHarmless(t *testing.T) {
	sink := NewSink(Options{Level: slog.LevelDebug, Clock: fixedClock(t)})

	sink.Emit(Event{Component: ComponentVFS, Event: EventState})
	require.NoError(t, sink.Close())

	stats := sink.Stats()
	assert.Equal(t, uint64(1), stats.Emitted)
	assert.Zero(t, stats.Written)
	assert.Zero(t, stats.Errors)
}

func TestSinkCloseIsIdempotentAndSafeWithConcurrentEmit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := NewSink(Options{
		Path:     path,
		Level:    slog.LevelDebug,
		QueueLen: 16,
		Clock:    fixedClock(t),
	})

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		closers sync.WaitGroup
	)

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for j := 0; j < 250; j++ {
				sink.Emit(Event{
					VMID:      fmt.Sprintf("vm-%d-%d", worker, j),
					Component: ComponentVFS,
					Event:     EventOp,
				})
			}
		}(i)
	}

	closers.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer closers.Done()
			<-start
			time.Sleep(time.Millisecond)
			assert.NoError(t, sink.Close())
		}()
	}

	close(start)
	wg.Wait()
	closers.Wait()

	// Emitting after Close must not panic or hang; such records are counted as
	// dropped because they were never written.
	droppedBefore := sink.Dropped()
	sink.Emit(Event{Component: ComponentVFS, Event: EventState})
	assert.Equal(t, droppedBefore+1, sink.Dropped())

	require.NoError(t, sink.Close())
	require.NoError(t, sink.Close())
	assert.LessOrEqual(t, sink.Stats().Written, sink.Stats().Emitted)

	// The flushed file must still contain only complete JSON lines.
	for _, line := range strings.Split(strings.TrimSpace(string(mustReadFile(t, path))), "\n") {
		if line == "" {
			continue
		}
		var event Event
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		assert.NotEmpty(t, event.TS)
	}
}

func TestSinkDropOldestUnderConcurrentProducers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := NewSink(Options{
		Path:     path,
		Level:    slog.LevelDebug,
		QueueLen: 4,
		Clock:    fixedClock(t),
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				sink.Emit(Event{
					VMID:      fmt.Sprintf("vm-%d-%d", worker, j),
					Component: ComponentVFS,
					Event:     EventOp,
				})
			}
		}(i)
	}
	wg.Wait()
	require.NoError(t, sink.Close())

	stats := sink.Stats()
	assert.Equal(t, uint64(800), stats.Emitted, "every record must be accepted into the queue")
	assert.Equal(t, stats.Emitted, stats.Written+stats.Dropped,
		"every accepted record must be either written or counted as dropped")
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func TestSinkWritesToWriterWithoutPath(t *testing.T) {
	var buf bytes.Buffer
	sink := NewSink(Options{Writer: &buf, Level: slog.LevelDebug, Clock: fixedClock(t)})

	sink.Emit(Event{
		VMID:      "vm-guest",
		Side:      SideGuest,
		Component: ComponentAgent,
		Event:     EventOp,
		Reason:    ReasonExecStart,
		Command:   "echo hello",
	})
	require.NoError(t, sink.Close())

	var record map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &record))
	assert.Equal(t, "vm-guest", record["vm_id"])
	assert.Equal(t, SideGuest, record["side"])
	assert.Equal(t, ComponentAgent, record["component"])
	assert.Equal(t, ReasonExecStart, record["reason"])
	assert.Equal(t, "echo hello", record["command"])
	assert.Equal(t, uint64(1), sink.Stats().Written)
}

// failingWriter rejects every record, which is how a guest console can behave
// when the host stops draining it.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestSinkWriterFailureIsCountedNotReturned(t *testing.T) {
	sink := NewSink(Options{
		Writer: failingWriter{err: errors.New("console closed")},
		Level:  slog.LevelDebug,
	})

	operation := func() (string, error) {
		sink.Emit(Event{Component: ComponentAgent, Event: EventSessionOpen})
		return "normal-value", nil
	}

	value, err := operation()
	require.NoError(t, sink.Close())

	assert.Equal(t, "normal-value", value)
	assert.NoError(t, err)

	stats := sink.Stats()
	assert.Positive(t, stats.Errors, "a failing writer must be counted")
	assert.Contains(t, stats.LastError, "console closed")
	assert.Zero(t, stats.Written)
}
