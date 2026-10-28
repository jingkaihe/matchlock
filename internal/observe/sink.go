package observe

import (
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// Defaults applied when Options leaves a field at its zero value.
const (
	// DefaultQueueLen is the bounded queue length of an event sink.
	DefaultQueueLen = 1024
	// DefaultMaxBytes is the size cap of the current events file before it is
	// rotated to a single ".1" generation.
	DefaultMaxBytes = 8 << 20
)

// LevelOff disables a sink without changing its call sites. A sink created
// with Options.Level set to LevelOff accepts nothing: Enabled reports false and
// Emit is a single atomic load that returns immediately.
const LevelOff slog.Level = slog.Level(math.MaxInt32)

// Options configures an event Sink.
type Options struct {
	// Path is the JSONL file the sink appends to. Parent directories are
	// created on first write. An empty path keeps the sink queueing and
	// counting but writes nothing. Path is ignored when Writer is set.
	Path string
	// Writer, when non-nil, receives the JSONL records instead of Path. It is
	// how guest runtimes record to the console without a sink file. Writes
	// still happen on the single writer goroutine, so a slow Writer only fills
	// the bounded queue (and increments the dropped counter); it never blocks
	// the instrumented operation. Path is ignored when Writer is set.
	Writer io.Writer
	// Level is the verbosity gate. A sink is enabled for any level below
	// LevelOff; EnabledAt reports whether a record at a given level passes
	// the gate. Zero means slog.LevelInfo.
	Level slog.Level
	// MaxBytes caps the size of Path before it is rotated to Path+".1".
	// Zero or negative selects DefaultMaxBytes.
	MaxBytes int64
	// QueueLen bounds the in-memory queue. Zero or negative selects
	// DefaultQueueLen.
	QueueLen int
	// Clock stamps records that arrive without a timestamp. Nil means
	// time.Now.
	Clock Clock
}

// SinkStats is a point-in-time snapshot of a Sink's internal state. It is used
// for diagnostics and tests; reading it never affects the request path.
type SinkStats struct {
	Enabled   bool
	Level     slog.Level
	QueueCap  int
	Queued    int
	Dropped   uint64
	Emitted   uint64
	Written   uint64
	Errors    uint64
	Rotations uint64
	LastError string
}

// Sink is an asynchronous, bounded JSONL event writer.
//
// Emit never returns an error and never performs I/O: records are copied into a
// bounded ring buffer and written by a single writer goroutine. When the queue
// is full the oldest record is discarded and the dropped counter is
// incremented, so a slow or broken disk can never grow memory without bound.
// Write and rotation failures are recorded in Stats (and counted) and otherwise
// ignored, so instrumentation can never fail, reorder or delay the operation it
// observes.
//
// A nil *Sink is a valid no-op receiver, which lets instrumented call sites
// avoid nil checks.
type Sink struct {
	path     string
	writer   io.Writer
	maxBytes int64
	clock    Clock
	queueCap int

	level     atomic.Int32
	dropped   atomic.Uint64
	emitted   atomic.Uint64
	written   atomic.Uint64
	errCount  atomic.Uint64
	rotations atomic.Uint64

	errMu   sync.Mutex
	lastErr string

	mu      sync.Mutex
	cond    *sync.Cond
	ring    []Event
	head    int
	count   int
	closed  bool
	started bool

	done     chan struct{}
	doneOnce sync.Once

	// Writer-goroutine-only state (and the not-started Close path).
	f    *os.File
	size int64
}

// NewSink returns an enabled event sink. It never returns nil; a nil *Sink is
// nevertheless a valid no-op receiver for callers that skip the constructor.
func NewSink(opts Options) *Sink {
	sink := newSink(opts)
	sink.start()
	return sink
}

// newSink builds a sink without starting the writer goroutine. The writer is
// started by NewSink; tests use this to exercise the bounded queue
// deterministically.
func newSink(opts Options) *Sink {
	queueLen := opts.QueueLen
	if queueLen <= 0 {
		queueLen = DefaultQueueLen
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	sink := &Sink{
		path:     opts.Path,
		writer:   opts.Writer,
		maxBytes: maxBytes,
		clock:    opts.Clock,
		queueCap: queueLen,
		ring:     make([]Event, queueLen),
		done:     make(chan struct{}),
	}
	sink.cond = sync.NewCond(&sink.mu)
	sink.level.Store(int32(opts.Level))
	return sink
}

// start launches the writer goroutine once. It is a no-op after Close.
func (s *Sink) start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.run()
}

// Enabled reports whether the sink's level gate is open. It is a single atomic
// load and is safe to use as a cheap "should I build an event" check.
func (s *Sink) Enabled() bool {
	if s == nil {
		return false
	}
	return slog.Level(s.level.Load()) < LevelOff
}

// EnabledAt reports whether a record at level passes the configured gate.
func (s *Sink) EnabledAt(level slog.Level) bool {
	if !s.Enabled() {
		return false
	}
	return level >= slog.Level(s.level.Load())
}

// Dropped returns the number of records discarded because the queue was full
// (or because the sink was already closed).
func (s *Sink) Dropped() uint64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

// Counters returns the sink's counters for embedding in event records.
// Requests counts records accepted into the queue and Errors counts write or
// rotation failures; SessionsOpen/SessionsLost are left to the instrumented
// subsystem.
func (s *Sink) Counters() Counters {
	if s == nil {
		return Counters{}
	}
	return Counters{
		Requests: s.emitted.Load(),
		Errors:   s.errCount.Load(),
		Dropped:  s.dropped.Load(),
	}
}

// Stats returns a snapshot of the sink's state. It is intended for
// diagnostics and tests, not for the per-op path.
func (s *Sink) Stats() SinkStats {
	if s == nil {
		return SinkStats{}
	}

	s.mu.Lock()
	queued := s.count
	queueCap := s.queueCap
	s.mu.Unlock()

	s.errMu.Lock()
	lastErr := s.lastErr
	s.errMu.Unlock()

	return SinkStats{
		Enabled:   s.Enabled(),
		Level:     slog.Level(s.level.Load()),
		QueueCap:  queueCap,
		Queued:    queued,
		Dropped:   s.dropped.Load(),
		Emitted:   s.emitted.Load(),
		Written:   s.written.Load(),
		Errors:    s.errCount.Load(),
		Rotations: s.rotations.Load(),
		LastError: lastErr,
	}
}

// Emit queues an event for asynchronous writing. It never blocks on I/O and
// never returns an error. A timestamp is stamped from the configured clock when
// the caller did not set one, and the running dropped count is attached to the
// record's counters block.
func (s *Sink) Emit(event Event) {
	if s == nil || !s.Enabled() {
		return
	}
	if event.TS == "" {
		event.TS = Timestamp(s.clock)
	}
	event.Counters = withDropped(event.Counters, s.dropped.Load())
	s.enqueue(event)
}

// enqueue inserts event, dropping the oldest queued record when the ring is
// full. It never waits for the writer.
func (s *Sink) enqueue(event Event) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		s.dropped.Add(1)
		return
	}
	if s.count == s.queueCap {
		s.ring[s.head] = Event{}
		s.head = (s.head + 1) % s.queueCap
		s.count--
		s.dropped.Add(1)
	}
	s.ring[(s.head+s.count)%s.queueCap] = event
	s.count++
	s.emitted.Add(1)
	s.cond.Signal()
}

// run is the single writer goroutine. It drains the queue and exits once the
// sink is closed and the queue is empty.
func (s *Sink) run() {
	defer func() {
		s.closeFile()
		s.doneOnce.Do(func() { close(s.done) })
	}()

	for {
		s.mu.Lock()
		for s.count == 0 && !s.closed {
			s.cond.Wait()
		}
		if s.count == 0 {
			s.mu.Unlock()
			return
		}
		event := s.ring[s.head]
		s.ring[s.head] = Event{}
		s.head = (s.head + 1) % s.queueCap
		s.count--
		s.mu.Unlock()

		s.write(event)
	}
}

// Close flushes the queue, stops the writer goroutine and closes the current
// file. It is idempotent and safe to call concurrently with Emit and with
// other Close calls. Records still queued at Close time are written; records
// emitted afterwards are counted as dropped.
func (s *Sink) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cond.Broadcast()
	}
	started := s.started
	s.mu.Unlock()

	if started {
		<-s.done
		return nil
	}

	// The writer goroutine never ran; finish the teardown here. start() checks
	// closed under the same mutex, so a late start cannot race with this.
	s.doneOnce.Do(func() { close(s.done) })
	s.closeFile()
	return nil
}

// write renders one record to the configured Writer, or to the current file
// (rotating first when the record would exceed MaxBytes). Any error is recorded
// and swallowed.
func (s *Sink) write(event Event) {
	if s.path == "" && s.writer == nil {
		return
	}

	line, err := event.MarshalLine()
	if err != nil {
		s.recordError("marshal", err)
		return
	}
	data := make([]byte, 0, len(line)+1)
	data = append(data, line...)
	data = append(data, '\n')

	if s.writer != nil {
		if _, err := s.writer.Write(data); err != nil {
			s.recordError("write", err)
			return
		}
		s.written.Add(1)
		return
	}

	if s.f == nil {
		s.openFile()
		if s.f == nil {
			return
		}
	}

	if s.maxBytes > 0 && s.size > 0 && s.size+int64(len(data)) > s.maxBytes {
		s.rotate()
		if s.f == nil {
			return
		}
	}

	if _, err := s.f.Write(data); err != nil {
		s.recordError("write", err)
		_ = s.f.Close()
		s.f = nil
		s.size = 0
		return
	}
	s.size += int64(len(data))
	s.written.Add(1)
}

// openFile opens (creating if needed) the current events file for append and
// records its size.
func (s *Sink) openFile() {
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			s.recordError("mkdir", err)
			return
		}
	}

	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.recordError("open", err)
		return
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		s.recordError("stat", err)
		return
	}
	s.f = f
	s.size = info.Size()
}

// rotate moves the current file to the single ".1" generation and starts a new
// current file. Failures are recorded, never returned.
func (s *Sink) rotate() {
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}

	rotated := s.path + ".1"
	if err := os.Remove(rotated); err != nil && !os.IsNotExist(err) {
		s.recordError("rotate_remove", err)
	}
	if err := os.Rename(s.path, rotated); err != nil && !os.IsNotExist(err) {
		s.recordError("rotate", err)
	}

	s.rotations.Add(1)
	s.size = 0
	s.openFile()
}

// closeFile closes the current file, recording (and swallowing) any error.
func (s *Sink) closeFile() {
	if s.f == nil {
		return
	}
	if err := s.f.Close(); err != nil {
		s.recordError("close", err)
	}
	s.f = nil
}

// recordError stores the most recent sink-side failure and counts it. It never
// propagates anything to the caller.
func (s *Sink) recordError(op string, err error) {
	s.errCount.Add(1)
	s.errMu.Lock()
	s.lastErr = op + ": " + err.Error()
	s.errMu.Unlock()
}

// pending returns a copy of the queued records in dequeue order. Tests use it
// on sinks whose writer goroutine has not been started.
func (s *Sink) pending() []Event {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	events := make([]Event, 0, s.count)
	for i := 0; i < s.count; i++ {
		events = append(events, s.ring[(s.head+i)%s.queueCap])
	}
	return events
}

// withDropped returns a copy of counters carrying dropped. A copy keeps the
// caller's *Counters (which may be shared) race-free.
func withDropped(counters *Counters, dropped uint64) *Counters {
	var copyCounters Counters
	if counters != nil {
		copyCounters = *counters
	}
	copyCounters.Dropped = dropped
	return &copyCounters
}
