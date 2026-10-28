package rpc

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// Additive SIGUSR1 host VFS session dump.
//
// This is a diagnostic surface only: it reads the always-on session registry,
// emits one `state` record per tracked session to the host event sink and
// writes a human-readable summary to stderr. It never touches the request path,
// never creates a new timeout and never changes an errno. Existing SIGINT /
// SIGTERM handling (cmd/matchlock/signal.go) is deliberately untouched: the
// dump uses its own channel and its own signal.

// vfsSessionListVM is implemented by VM backends that can enumerate their
// tracked host VFS sessions. *sandbox.Sandbox satisfies it; other backends
// still answer a dump with a single informative record.
type vfsSessionListVM interface {
	VFSSessions() []vfs.SessionInfo
}

// vfsEventSinkVM is implemented by VM backends that expose the per-VM host
// event sink the dump records into. It is separate from vfsSessionListVM so
// each capability stays independently optional.
type vfsEventSinkVM interface {
	VFSEventSink() *observe.Sink
}

// sessionDumpSignalNotify and sessionDumpSignalStop are seams so tests drive
// the signal goroutine without signalling the whole test process (which could
// also be caught by unrelated handlers).
var (
	sessionDumpSignalNotify = signal.Notify
	sessionDumpSignalStop   = signal.Stop
)

// handleSessionDumpSignal is the extracted, directly testable body of the
// SIGUSR1 handler. It dumps every tracked host VFS session of vm as one `state`
// record to the host event sink and writes a one-line-per-session summary to w.
//
// A nil vm (no VM created yet, or already closed) produces exactly one
// informative record instead of silence; fallbackSink is the host event sink to
// use in that case. Both the sink and vm may be nil, in which case only the
// summary line is written. It returns the number of records emitted, never
// blocks and never panics.
func handleSessionDumpSignal(vm VM, fallbackSink *observe.Sink, w io.Writer) int {
	sink := fallbackSink
	if vm != nil {
		if sinkVM, ok := vm.(vfsEventSinkVM); ok {
			if vmSink := sinkVM.VFSEventSink(); vmSink != nil {
				sink = vmSink
			}
		}
	}

	if vm == nil {
		event := observe.NewEvent(nil)
		event.Side = observe.SideHost
		event.Component = observe.ComponentVFS
		event.Event = observe.EventState
		event.Reason = observe.ReasonSessionDumpNoVM
		emitSessionDumpEvent(sink, event)
		writeSessionDumpLine(w, "vfs session dump: no virtual machine")
		return 1
	}

	sessionsVM, ok := vm.(vfsSessionListVM)
	if !ok {
		event := observe.NewEvent(nil)
		event.VMID = vm.ID()
		event.Side = observe.SideHost
		event.Component = observe.ComponentVFS
		event.Event = observe.EventState
		event.Reason = observe.ReasonSessionDumpUnsupported
		emitSessionDumpEvent(sink, event)
		writeSessionDumpLine(w, fmt.Sprintf(
			"vfs session dump: vm=%s backend does not expose VFS sessions", vm.ID()))
		return 1
	}

	// Snapshot first, then emit: the registry lock is never held while a record
	// is built or enqueued, so a full sink queue cannot block request serving.
	sessions := sessionsVM.VFSSessions()
	counters := sessionDumpCounters(vm)
	logEnabled := sink != nil && sink.EnabledAt(slog.LevelInfo)
	emitted := 0
	for _, info := range sessions {
		if logEnabled {
			sink.Emit(sessionDumpEvent(vm.ID(), info, counters))
			emitted++
		}
		writeSessionDumpLine(w, formatSessionDumpLine(vm.ID(), info))
	}
	return emitted
}

// sessionDumpCounters builds the process-wide counter block stamped on each
// dumped record. It is omitted when the backend does not expose counters.
func sessionDumpCounters(vm VM) *observe.Counters {
	statsVM, ok := vm.(vfsStatsVM)
	if !ok {
		return nil
	}
	stats := statsVM.VFSStats()
	return &observe.Counters{
		Requests:     stats.Requests,
		Errors:       stats.Errors,
		SessionsOpen: stats.SessionsOpen,
		SessionsLost: stats.SessionsLost,
	}
}

// sessionDumpEvent builds the state record describing one registry session. The
// mount is a guest path (never redacted); the session key is the same peer
// identity the session_open/session_close records carry, so an operator can
// join the dump against the rest of the timeline.
func sessionDumpEvent(vmID string, info vfs.SessionInfo, counters *observe.Counters) observe.Event {
	event := observe.NewEvent(nil)
	event.VMID = vmID
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventState
	event.Reason = observe.ReasonSessionDump
	event.Session = info.Session
	event.Mount = info.Mount
	event.Op = info.LastOp
	event.ErrKind = info.ErrKind
	event.ErrOriginal = info.ErrOriginal
	event.SessionID = info.ID
	event.SessionState = info.State
	event.CloseReason = info.CloseReason
	event.SessionRequests = info.Requests
	event.SessionErrors = info.Errors
	event.Counters = counters
	return event
}

// emitSessionDumpEvent enqueues a dump record when the sink is enabled at the
// information level. A nil sink, a disabled sink and a closed sink are all
// no-ops (a closed sink only counts the drop).
func emitSessionDumpEvent(sink *observe.Sink, event observe.Event) {
	if !sink.EnabledAt(slog.LevelInfo) {
		return
	}
	sink.Emit(event)
}

// formatSessionDumpLine renders the human-readable one-line summary an operator
// reads on stderr. Values that may contain spaces (the original error) are
// quoted; the record on disk carries the same data structurally.
func formatSessionDumpLine(vmID string, info vfs.SessionInfo) string {
	parts := []string{
		fmt.Sprintf("vm=%s", vmID),
		fmt.Sprintf("id=%d", info.ID),
		fmt.Sprintf("session=%s", info.Session),
		fmt.Sprintf("mount=%s", info.Mount),
		fmt.Sprintf("state=%s", info.State),
		fmt.Sprintf("requests=%d", info.Requests),
		fmt.Sprintf("errors=%d", info.Errors),
	}
	if info.CloseReason != "" {
		parts = append(parts, "close_reason="+info.CloseReason)
	}
	if info.LastOp != "" {
		parts = append(parts, "last_op="+info.LastOp)
	}
	if info.ErrKind != "" {
		parts = append(parts, "err_kind="+info.ErrKind)
	}
	if info.ErrOriginal != "" {
		parts = append(parts, fmt.Sprintf("err_original=%q", info.ErrOriginal))
	}
	return "vfs session " + strings.Join(parts, " ")
}

// writeSessionDumpLine writes one summary line and swallows the write error: a
// broken stderr must never affect request serving.
func writeSessionDumpLine(w io.Writer, line string) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprintln(w, line)
}

// startSessionDumpSignal installs the additive SIGUSR1 handler for the RPC
// daemon on its own channel. The returned stop function detaches the handler
// and waits for the goroutine, so a caller can defer it safely; stopping never
// depends on the signal arriving.
//
// The handler only calls handleSessionDumpSignal, which snapshots the registry
// and enqueues records on the already-asynchronous sink, so it cannot block or
// deadlock request serving. ctx cancellation (daemon shutdown) also ends it.
func (h *Handler) startSessionDumpSignal(ctx context.Context, w io.Writer) func() {
	sigCh := make(chan os.Signal, 1)
	sessionDumpSignalNotify(sigCh, syscall.SIGUSR1)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-sigCh:
				handleSessionDumpSignal(h.getVM(), h.sessionDumpFallbackSink(), w)
			}
		}
	}()
	return func() {
		sessionDumpSignalStop(sigCh)
		close(stopCh)
		<-done
	}
}

// cacheSessionDumpSink remembers the host event sink of the most recently
// created VM. A SIGUSR1 dump that arrives before any VM exists, or after the VM
// was closed, still records into that timeline instead of going silent.
func (h *Handler) cacheSessionDumpSink(vm VM) {
	if h == nil || vm == nil {
		return
	}
	sinkVM, ok := vm.(vfsEventSinkVM)
	if !ok {
		return
	}
	h.dumpSink.Store(sinkVM.VFSEventSink())
}

// sessionDumpFallbackSink returns the cached sink, or nil when no VM ever
// exposed one. It is a single atomic load.
func (h *Handler) sessionDumpFallbackSink() *observe.Sink {
	if h == nil {
		return nil
	}
	return h.dumpSink.Load()
}
