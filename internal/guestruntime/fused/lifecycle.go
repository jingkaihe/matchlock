package guestfused

import (
	"errors"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// fusedLifecycle records the guest FUSE daemon's lifecycle trail so a dead VFS
// session is distinguishable from a daemon that exited (or never mounted).
//
// The trail is made of `state` records on the guest console: one per connect
// attempt, the connected guest-local vsock identity, mount completion, why the
// FUSE serve loop returned, the exit path and a periodic counters-only
// heartbeat. Everything goes through the asynchronous, failure-isolated sink,
// so the trail can never change daemon behaviour.
const (
	// defaultFusedHeartbeatInterval is the periodic counters-only heartbeat
	// period. It is deliberately long: a heartbeat is a liveness signal, not a
	// request log.
	defaultFusedHeartbeatInterval = 60 * time.Second

	// fusedHeartbeatIntervalEnv overrides the heartbeat period (a Go duration
	// such as "5s"). A missing, malformed or non-positive value can never fail
	// the daemon; it falls back to the default.
	fusedHeartbeatIntervalEnv = "MATCHLOCK_FUSED_HEARTBEAT_INTERVAL"

	fusedServeReadFailMarker = "Failed to read from fuse conn:"
	fusedServeUnmountMarker  = "received ENODEV (unmount request)"
)

// fusedConnectAttempts and fusedConnectRetryDelay mirror the historic fixed
// 30 x 100ms connect budget exactly. They are variables so tests can shrink the
// loop without changing production behaviour.
var (
	fusedConnectAttempts   = 30
	fusedConnectRetryDelay = 100 * time.Millisecond
)

// fusedDialVFS is the dial seam used by Run's connect loop. Tests substitute a
// fake that returns a socketpair-backed client.
var fusedDialVFS = NewVFSClient

// fusedHeartbeatPeriodFn resolves the heartbeat period. Tests replace it (or
// set MATCHLOCK_FUSED_HEARTBEAT_INTERVAL) to shrink the interval.
var fusedHeartbeatPeriodFn = func() time.Duration {
	return fusedHeartbeatInterval(os.Getenv)
}

// fusedHeartbeatInterval resolves the heartbeat period from getenv. It never
// fails: an unset, empty, malformed or non-positive value selects the default.
func fusedHeartbeatInterval(getenv func(string) string) time.Duration {
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(fusedHeartbeatIntervalEnv)); raw != "" {
			if period, err := time.ParseDuration(raw); err == nil && period > 0 {
				return period
			}
		}
	}
	return defaultFusedHeartbeatInterval
}

// counterSnapshot returns the guest client counters in record form. It reads
// only atomics and never touches the request path.
func (c *VFSClient) counterSnapshot() *observe.Counters {
	if c == nil {
		return &observe.Counters{}
	}
	return &observe.Counters{
		Requests:     c.stats.requests.Load(),
		Errors:       c.stats.errors.Load(),
		SessionsLost: c.stats.sessionsLost.Load(),
	}
}

// fusedLifecycle holds the lifecycle context shared by the daemon's records.
// The client pointer is published once after a successful connect and never
// changes afterwards, so heartbeat reads are safe without a lock.
type fusedLifecycle struct {
	mount  string
	client atomic.Pointer[VFSClient]

	unmountRequested atomic.Bool
	serveLog         *fusedServeLog
}

// newFusedLifecycle builds the lifecycle trail for mountpoint. The mount path
// is redacted immediately (prefix mode unless the host announced
// MATCHLOCK_LOG_PATHS), so an absolute guest path is never emitted verbatim by
// default.
func newFusedLifecycle(mountpoint string) *fusedLifecycle {
	return &fusedLifecycle{
		mount: observe.RedactPath(observe.PathModeFromEnv(nil), mountpoint),
	}
}

// setClient publishes the connected client so later records can carry its
// session identity and counters.
func (l *fusedLifecycle) setClient(client *VFSClient) {
	if l == nil || client == nil {
		return
	}
	l.client.Store(client)
}

// emit queues one guest fused state record. A nil sink (or a disabled level)
// makes it a no-op, so records never affect daemon behaviour.
func (l *fusedLifecycle) emit(reason string, apply func(*observe.Event)) {
	sink := fusedEventSink.Load()
	if sink == nil || !sink.EnabledAt(fusedEventLevel) {
		return
	}
	event := observe.NewEvent(nil)
	event.Side = observe.SideGuest
	event.Component = observe.ComponentFused
	event.Event = observe.EventState
	event.Reason = reason
	event.Mount = l.mount
	client := l.client.Load()
	if client != nil {
		event.Session = client.session
	}
	event.Counters = client.counterSnapshot()
	if apply != nil {
		apply(&event)
	}
	sink.Emit(event)
}

// connectAttempt records one failed dial attempt: its attempt number and the
// real error. This is what makes a retry loop (or a permanently unreachable
// host VFS server) visible in the guest console.
func (l *fusedLifecycle) connectAttempt(attempt int, err error) {
	l.emit(observe.ReasonConnectAttempt, func(event *observe.Event) {
		event.Attempt = attempt
		event.ErrKind = fusedErrKind(err)
		event.ErrOriginal = observe.DescribeError(err)
	})
}

// connected records a successful dial together with the guest-local vsock
// "cid:port" resolved after connect. The host observes the same address as the
// connection peer, so its session records correlate with this one.
func (l *fusedLifecycle) connected(client *VFSClient) {
	l.setClient(client)
	l.emit(observe.ReasonConnect, nil)
}

// mounted records mount completion for the redacted mountpoint.
func (l *fusedLifecycle) mounted() {
	l.emit(observe.ReasonMount, nil)
}

// markUnmount records that this daemon asked the kernel to unmount (the signal
// handler and the normal shutdown path).
func (l *fusedLifecycle) markUnmount() {
	if l == nil {
		return
	}
	l.unmountRequested.Store(true)
}

// waitReturned records why the FUSE serve loop returned, carrying the serve
// error when the loop died rather than being unmounted.
func (l *fusedLifecycle) waitReturned(waitErr error, unmountRequested bool) {
	l.emit(fusedWaitReason(waitErr, unmountRequested), func(event *observe.Event) {
		if waitErr == nil {
			return
		}
		event.ErrKind = fusedErrKind(waitErr)
		event.ErrOriginal = observe.DescribeError(waitErr)
	})
}

// exitNormal records a normal daemon exit.
func (l *fusedLifecycle) exitNormal() {
	l.emit(observe.ReasonExitNormal, nil)
}

// exitError records an error exit with its underlying error.
func (l *fusedLifecycle) exitError(err error) {
	l.emit(observe.ReasonExitError, func(event *observe.Event) {
		if err == nil {
			return
		}
		event.ErrKind = fusedErrKind(err)
		event.ErrOriginal = observe.DescribeError(err)
	})
}

// heartbeat records a counters-only liveness signal. It deliberately carries
// no per-operation detail, so it can never spam the console.
func (l *fusedLifecycle) heartbeat() {
	l.emit(observe.ReasonHeartbeat, nil)
}

// startHeartbeat emits a heartbeat every period until the returned stop
// function is called. A non-positive period selects the default. The returned
// function is idempotent.
func (l *fusedLifecycle) startHeartbeat(period time.Duration) func() {
	if period <= 0 {
		period = defaultFusedHeartbeatInterval
	}
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				l.heartbeat()
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

// flushFusedRecords closes the process recorder so records emitted immediately
// before an os.Exit reach the console. Sink.Close is idempotent, flushes the
// bounded queue and never returns an error that matters here.
func flushFusedRecords() {
	if sink := fusedEventSink.Load(); sink != nil {
		_ = sink.Close()
	}
}

// fatal records an error exit and flushes the trail before os.Exit. It never
// alters the exit code or the existing stderr messages.
func (l *fusedLifecycle) fatal(err error) {
	l.exitError(err)
	flushFusedRecords()
}

// fusedWaitReason classifies why the FUSE serve loop returned. go-fuse's
// Server.Wait does not report a reason, so the daemon derives it from the
// serve-loop log (a fatal read error) and from whether this daemon requested
// the unmount. A nil return with neither is a stopped serve loop.
func fusedWaitReason(waitErr error, unmountRequested bool) string {
	switch {
	case waitErr != nil:
		return observe.ReasonWaitError
	case unmountRequested:
		return observe.ReasonWaitUnmount
	default:
		return observe.ReasonWaitStopped
	}
}

// fusedServeLog tees go-fuse's logger to its normal destination while capturing
// the two lines that explain why the serve loop exited: a fatal read error or
// the kernel's ENODEV unmount request. The console output stays byte-identical
// (the tee writes exactly what go-fuse printed), so this is observation only.
type fusedServeLog struct {
	out io.Writer

	mu      sync.Mutex
	waitErr error
	unmount bool
}

// newFusedServeLog wraps out as a go-fuse logger sink. A nil out falls back to
// stderr, which is where go-fuse's default logger writes.
func newFusedServeLog(out io.Writer) *fusedServeLog {
	if out == nil {
		out = os.Stderr
	}
	return &fusedServeLog{out: out}
}

// logger returns a *log.Logger with the same prefix/flags as log.Default(), so
// enabling it does not change go-fuse's console output.
func (w *fusedServeLog) logger() *log.Logger {
	return log.New(w, "", log.LstdFlags)
}

// Write tees p to the configured destination and records the serve-exit
// markers it contains. It never changes the bytes written or the error.
func (w *fusedServeLog) Write(p []byte) (int, error) {
	w.record(string(p))
	return w.out.Write(p)
}

// record scans one log write for the serve-exit markers.
func (w *fusedServeLog) record(text string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	for _, line := range strings.Split(text, "\n") {
		if idx := strings.Index(line, fusedServeReadFailMarker); idx >= 0 {
			msg := strings.TrimSpace(line[idx+len(fusedServeReadFailMarker):])
			if msg == "" {
				msg = "fuse serve loop read failure"
			}
			w.waitErr = errors.New(msg)
		}
		if strings.Contains(line, fusedServeUnmountMarker) {
			w.unmount = true
		}
	}
}

// outcome reports the captured serve-loop exit state.
func (w *fusedServeLog) outcome() (error, bool) {
	if w == nil {
		return nil, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waitErr, w.unmount
}

// connectFusedVFS runs the guest daemon's connect retry budget. It is exactly
// the historic loop (attempt, then a fixed delay) with one lifecycle record per
// failed attempt and one on success. The returned error is the last dial error,
// unchanged.
func connectFusedVFS(l *fusedLifecycle, dial func() (*VFSClient, error), attempts int, delay time.Duration) (*VFSClient, error) {
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		client, err := dial()
		if err == nil {
			l.connected(client)
			return client, nil
		}
		lastErr = err
		l.connectAttempt(attempt, err)
		time.Sleep(delay)
	}
	return nil, lastErr
}
