package sandbox

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// vfsMountDescription is the startup description of one configured VFS mount.
// GuestPath and HostPath are already redacted according to the configured path
// mode, so logging the table can never leak a full absolute path by default.
type vfsMountDescription struct {
	GuestPath    string
	ProviderType string
	HostPath     string
}

// describeVFSMounts renders the configured mount table for the startup record.
// The result is sorted by guest path so repeated runs produce stable output.
func describeVFSMounts(config *api.Config, mode observe.PathMode) []vfsMountDescription {
	if config == nil || config.VFS == nil || len(config.VFS.Mounts) == 0 {
		return nil
	}

	guestPaths := make([]string, 0, len(config.VFS.Mounts))
	for guestPath := range config.VFS.Mounts {
		guestPaths = append(guestPaths, guestPath)
	}
	sort.Strings(guestPaths)

	descriptions := make([]vfsMountDescription, 0, len(guestPaths))
	for _, guestPath := range guestPaths {
		mount := config.VFS.Mounts[guestPath]
		providerType := mount.Type
		if providerType == "" {
			// buildVFSProviders falls back to a memory provider for an
			// unspecified type, so the startup table must describe what is
			// actually served, not the empty config value.
			providerType = api.MountTypeMemory
		}
		descriptions = append(descriptions, vfsMountDescription{
			GuestPath:    observe.RedactPath(mode, guestPath),
			ProviderType: providerType,
			HostPath:     observe.RedactPath(mode, mount.HostPath),
		})
	}
	return descriptions
}

// formatVFSMountTable renders mount descriptions as one human-readable line.
// It is used by console logging and tests; the structured startup records carry
// the same fields individually.
func formatVFSMountTable(descriptions []vfsMountDescription) string {
	if len(descriptions) == 0 {
		return "none"
	}

	parts := make([]string, 0, len(descriptions))
	for _, description := range descriptions {
		part := fmt.Sprintf("guest=%s provider=%s", description.GuestPath, description.ProviderType)
		if description.HostPath != "" {
			part += " host=" + description.HostPath
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

// resourceSnapshot is the host-side resource context recorded when the VFS
// listener starts. It is informational: no limit is changed by taking it.
type resourceSnapshot struct {
	NOFILELimit   uint64
	NOFILECurrent uint64
	OpenFDs       int
	OpenFDsError  string
}

// readResourceSnapshot reads RLIMIT_NOFILE and the current open fd count. A
// failed fd directory read is reported in OpenFDsError instead of failing the
// caller, because instrumentation must never break sandbox creation.
func readResourceSnapshot() resourceSnapshot {
	var snapshot resourceSnapshot
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err == nil {
		snapshot.NOFILELimit = limit.Max
		snapshot.NOFILECurrent = limit.Cur
	}
	fdCount, err := countOpenFDs()
	if err != nil {
		snapshot.OpenFDsError = err.Error()
		return snapshot
	}
	snapshot.OpenFDs = fdCount
	return snapshot
}

// String renders the resource snapshot for console logging.
func (s resourceSnapshot) String() string {
	rendered := fmt.Sprintf("nofile_limit=%d nofile_cur=%d open_fds=%d",
		s.NOFILELimit, s.NOFILECurrent, s.OpenFDs)
	if s.OpenFDsError != "" {
		rendered += " open_fds_error=" + s.OpenFDsError
	}
	return rendered
}

// describeVFSListener renders a listener's kind and address for the startup
// record. The address is redacted according to mode; a vsock "cid:port" value
// is left intact because it has no path components to hide.
func describeVFSListener(listener net.Listener, mode observe.PathMode) string {
	if listener == nil {
		return ""
	}
	if addr := listener.Addr(); addr != nil {
		return describeVFSListenerAddr(addr.Network(), addr.String(), mode)
	}
	return ""
}

func describeVFSListenerAddr(network, value string, mode observe.PathMode) string {
	if value == "" {
		return network
	}
	return network + ":" + observe.RedactPath(mode, value)
}

// newVFSHostEventSink creates the per-VM structured event sink. NewSink never
// fails, so attaching instrumentation cannot fail sandbox creation; a broken
// write target is counted in the sink and never returned to the caller.
func newVFSHostEventSink(stateDir string, level slog.Level) *observe.Sink {
	return observe.NewSink(observe.Options{
		Path:  filepath.Join(stateDir, "logs", "events.jsonl"),
		Level: level,
	})
}

// attachVFSHostEventSink wires the optional sink into the VFS server and hook
// engine. It is a no-op for a nil sink, so call sites need no nil checks.
func attachVFSHostEventSink(server *vfs.VFSServer, hooks *vfs.HookEngine, sink *observe.Sink, mode observe.PathMode, vmID string) {
	if sink == nil {
		return
	}
	if server != nil {
		server.SetEventSink(sink)
		server.SetPathMode(mode)
		server.SetVMID(vmID)
	}
	if hooks != nil {
		hooks.SetEventSink(sink)
		hooks.SetPathMode(mode)
	}
}

// emitVFSStartupEvents records one state record per served mount plus one
// listener/resource record. Records are emitted only through the async sink;
// they never delay or alter sandbox creation.
func emitVFSStartupEvents(sink *observe.Sink, vmID string, mounts []vfsMountDescription, listener string, snapshot resourceSnapshot) {
	slog.Info("vfs host serving",
		"vm_id", vmID,
		"mounts", formatVFSMountTable(mounts),
		"listener", listener,
		"nofile_limit", snapshot.NOFILELimit,
		"nofile_cur", snapshot.NOFILECurrent,
		"open_fds", snapshot.OpenFDs,
	)
	if sink == nil {
		return
	}
	for _, mount := range mounts {
		event := observe.NewEvent(nil)
		event.VMID = vmID
		event.Side = observe.SideHost
		event.Component = observe.ComponentVFS
		event.Event = observe.EventState
		event.Reason = observe.ReasonMount
		event.Mount = mount.GuestPath
		event.Provider = &observe.Provider{Type: mount.ProviderType, Path: mount.HostPath}
		sink.Emit(event)
	}

	event := observe.NewEvent(nil)
	event.VMID = vmID
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventState
	event.Reason = observe.ReasonStartup
	event.Listener = listener
	event.NOFILELimit = snapshot.NOFILELimit
	event.NOFILECurrent = snapshot.NOFILECurrent
	event.OpenFDs = snapshot.OpenFDs
	event.ErrOriginal = snapshot.OpenFDsError
	sink.Emit(event)
}

// emitVFSAcceptError records an accept-loop failure. It is only called for
// errors other than net.ErrClosed; the loop's control flow is unchanged.
func emitVFSAcceptError(sink *observe.Sink, vmID string, err error) {
	if sink == nil {
		return
	}
	event := observe.NewEvent(nil)
	event.VMID = vmID
	event.Side = observe.SideHost
	event.Component = observe.ComponentVFS
	event.Event = observe.EventAcceptError
	event.ErrKind = observe.ErrKind(err)
	event.ErrOriginal = observe.DescribeError(err)
	sink.Emit(event)
}

// serveVFSConnections runs the platform accept loop. It is shared by the darwin
// backend and the accept-loop unit tests. A non-net.ErrClosed accept failure is
// recorded and the loop continues; net.ErrClosed exits cleanly. There is no
// backoff, retry budget or timeout change.
func serveVFSConnections(stop <-chan struct{}, listener net.Listener, handle func(net.Conn), sink *observe.Sink, vmID string) {
	for {
		select {
		case <-stop:
			return
		default:
		}

		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			emitVFSAcceptError(sink, vmID, err)
			continue
		}
		if handle != nil {
			go handle(conn)
		}
	}
}
