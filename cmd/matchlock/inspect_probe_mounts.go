package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	guestfused "github.com/jingkaihe/matchlock/internal/guestruntime/fused"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/lifecycle"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/state"
)

// `matchlock inspect --probe-mounts` reproduces, as a product feature, the
// manual diagnosis that used to be necessary when a host_fs FUSE mount inside a
// guest lost its VFS session: it reports the HOST side of every configured
// mount separately from the GUEST session state. A healthy host side plus a
// lost guest session is exactly the incident signature.
//
// Everything here is read-only diagnostics: it dials the host VFS listener and
// runs `cat` over the exec relay, but it mutates no state and changes no
// sandbox behaviour.

const (
	// inspectProbeLive means the reported host side comes from a fresh probe
	// connection made by this command.
	inspectProbeLive = "live"
	// inspectProbePersisted means the reported host side is the last recorded
	// snapshot from the running host (no dialable UDS listener).
	inspectProbePersisted = "persisted"

	// Guest session states. "unknown" means the guest status document could
	// not be read (missing, unreachable exec relay, timeout or parse error).
	inspectGuestSessionOK      = "ok"
	inspectGuestSessionLost    = "lost"
	inspectGuestSessionUnknown = "unknown"

	// inspectProbeSourceFile/config/none describe where the mount table for a
	// probe came from.
	inspectProbeSourceFile   = "host-status"
	inspectProbeSourceConfig = "vm-config"
	inspectProbeSourceNone   = "none"

	// Guest status read sources, reported so an operator can tell "the guest
	// says the mount is healthy" from "there was no way to ask the guest".
	inspectGuestSourceStatusFile = "status_file"
	inspectGuestSourceMissing    = "missing_status_file"
	inspectGuestSourceTimeout    = "timeout"
	inspectGuestSourceRelayError = "exec_relay_error"
	inspectGuestSourceDecode     = "decode_error"
	inspectGuestSourceNoVM       = "vm_not_running"

	// defaultInspectGuestStatusTimeout bounds the whole guest status read (all
	// mounts share one budget), so a hung exec cannot hang inspect.
	defaultInspectGuestStatusTimeout = 3 * time.Second
	// defaultInspectLiveProbeTimeout bounds one host probe connection.
	defaultInspectLiveProbeTimeout = 2 * time.Second
)

// inspectExecGuestFunc is the exec-relay seam used to read guest status
// documents. Production uses sandbox.ExecViaRelay; tests substitute a fake.
type inspectExecGuestFunc func(ctx context.Context, socketPath, command, workingDir, user string) (*api.ExecResult, error)

// inspectProbeOptions carries the injectable seams and diagnostic timeouts.
type inspectProbeOptions struct {
	guestStatusTimeout time.Duration
	liveProbeTimeout   time.Duration
	execGuest          inspectExecGuestFunc
	now                func() time.Time
	probeSocket        func(stateDir string, rec *lifecycle.Record) string
}

func defaultInspectProbeOptions() inspectProbeOptions {
	return inspectProbeOptions{
		guestStatusTimeout: defaultInspectGuestStatusTimeout,
		liveProbeTimeout:   defaultInspectLiveProbeTimeout,
		execGuest:          sandbox.ExecViaRelay,
		now:                time.Now,
		probeSocket:        resolveInspectProbeSocket,
	}
}

// inspectProbeOutput is the additive `probe` section of the inspect document.
type inspectProbeOutput struct {
	GeneratedAt          string              `json:"generated_at"`
	HostStatusSource     string              `json:"host_status_source"`
	HostStatusPath       string              `json:"host_status_path,omitempty"`
	HostStatusError      string              `json:"host_status_error,omitempty"`
	StateDir             string              `json:"state_dir,omitempty"`
	Listener             string              `json:"listener,omitempty"`
	ProbeSocket          string              `json:"probe_socket,omitempty"`
	GuestStatusDir       string              `json:"guest_status_dir,omitempty"`
	GuestStatusTimeoutMS int64               `json:"guest_status_timeout_ms"`
	Mounts               []inspectProbeMount `json:"mounts"`
}

// inspectProbeMount is the per-mount half of the probe report. Host-side and
// guest-side health are deliberately separate fields: a mount can be reported
// healthy by the host while its guest session is dead.
type inspectProbeMount struct {
	Mount        string `json:"mount"`
	ProviderType string `json:"provider_type,omitempty"`
	HostPath     string `json:"host_path,omitempty"`
	// DaemonRoot is the guest directory whose guest-fused daemon serves this
	// mount (empty when no daemon does). It tells the operator which status
	// document a daemon-level guest answer came from.
	DaemonRoot string `json:"daemon_root,omitempty"`

	// HostSide is ok|error|unknown, Probe is live|persisted.
	HostSide string  `json:"host_side"`
	Probe    string  `json:"probe"`
	Errno    int32   `json:"errno,omitempty"`
	ErrKind  string  `json:"err_kind,omitempty"`
	ErrOrig  string  `json:"err_original,omitempty"`
	DurMS    float64 `json:"dur_ms,omitempty"`

	// GuestSession is ok|lost|unknown, read from the guest status document.
	GuestSession  string `json:"guest_session"`
	GuestSource   string `json:"guest_source,omitempty"`
	GuestDetail   string `json:"guest_detail,omitempty"`
	GuestSince    string `json:"guest_since,omitempty"`
	GuestLastErr  string `json:"guest_last_error,omitempty"`
	GuestLastOp   string `json:"guest_last_op,omitempty"`
	GuestRequests uint64 `json:"guest_requests,omitempty"`
	// GuestStatusMount is the guest path whose status document was read. It is
	// the mount itself when the per-mount document exists and the owning daemon
	// root when the per-mount document is absent (the default single-daemon
	// layout), so a daemon-level answer is never mistaken for a per-mount one.
	GuestStatusMount string `json:"guest_status_mount,omitempty"`
}

// resolveInspectProbeSocket returns the dialable host VFS Unix socket for a VM,
// or "" when its backend does not expose one (QEMU AF_VSOCK, darwin
// Virtualization.framework socket device). It prefers the vsock path recorded
// in the lifecycle document, which survives a relocated state directory.
func resolveInspectProbeSocket(stateDir string, rec *lifecycle.Record) string {
	candidates := make([]string, 0, 2)
	if rec != nil {
		candidates = append(candidates, sandbox.VFSPortSocketPath(rec.Resources.VsockPath))
	}
	candidates = append(candidates, sandbox.VFSProbeSocketPath(stateDir))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// inspectProbeMounts resolves the configured mount table for a VM. When the
// host status document exists it is authoritative (it records the provider
// types, the persisted host side and the guest-fused daemon layout); otherwise
// the VM config is used so a VM created by an older build is still diagnosable.
//
// The VM config is parsed unconditionally when present: a snapshot written by an
// older build has no recorded daemon roots, so the CLI must derive them from the
// config to find the daemon-level guest status document for a mount beneath the
// workspace.
func inspectProbeMounts(hostStatusPath string, rawConfig json.RawMessage, mode observe.PathMode) (mounts []sandbox.VFSMountStatus, daemonRoots []string, source, listener, loadErr string) {
	status, err := sandbox.LoadVFSHostStatus(hostStatusPath)
	switch {
	case err == nil:
		mounts = status.Mounts
		daemonRoots = status.FUSEDaemonRoots
		source = inspectProbeSourceFile
		listener = status.Listener
	case !errors.Is(err, fs.ErrNotExist):
		loadErr = err.Error()
	}

	config := inspectVMConfig(rawConfig)
	if config == nil && len(rawConfig) != 0 && loadErr == "" {
		loadErr = "decode vm config: invalid JSON"
	}
	if config != nil {
		derived := sandbox.VFSDaemonRoots(config)
		if len(daemonRoots) == 0 {
			daemonRoots = derived
		}
		for i := range mounts {
			if mounts[i].DaemonRoot == "" {
				mounts[i].DaemonRoot = sandbox.VFSDaemonRootForMount(derived, mounts[i].Mount)
			}
		}
	}

	if mounts != nil || len(rawConfig) == 0 {
		if mounts == nil {
			source = inspectProbeSourceNone
		}
		return mounts, daemonRoots, source, listener, loadErr
	}
	if config == nil {
		return nil, daemonRoots, inspectProbeSourceNone, listener, loadErr
	}
	return sandbox.VFSMountsFromConfig(config, mode), daemonRoots, inspectProbeSourceConfig, listener, loadErr
}

// inspectVMConfig decodes a VM config best-effort. An absent or undecodable
// config returns nil: the persisted snapshot may still be usable.
func inspectVMConfig(rawConfig json.RawMessage) *api.Config {
	if len(rawConfig) == 0 {
		return nil
	}
	var cfg api.Config
	if err := json.Unmarshal(rawConfig, &cfg); err != nil {
		return nil
	}
	return &cfg
}

// buildInspectProbe collects the host-side probe and the guest session state for
// every configured mount. It never returns an error: every failure is part of
// the diagnosis and is reported per mount.
func buildInspectProbe(ctx context.Context, mgr *state.Manager, vmState state.VMState, rec *lifecycle.Record, mode observe.PathMode, opts inspectProbeOptions) inspectProbeOutput {
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.guestStatusTimeout <= 0 {
		opts.guestStatusTimeout = defaultInspectGuestStatusTimeout
	}
	if opts.liveProbeTimeout <= 0 {
		opts.liveProbeTimeout = defaultInspectLiveProbeTimeout
	}
	if opts.probeSocket == nil {
		opts.probeSocket = resolveInspectProbeSocket
	}
	if ctx == nil {
		ctx = context.Background()
	}

	report := inspectProbeOutput{
		GeneratedAt:          opts.now().UTC().Format(time.RFC3339),
		HostStatusSource:     inspectProbeSourceNone,
		GuestStatusDir:       guestfused.FusedStatusDir(),
		GuestStatusTimeoutMS: opts.guestStatusTimeout.Milliseconds(),
		Mounts:               []inspectProbeMount{},
	}
	if mgr == nil {
		return report
	}

	stateDir := mgr.Dir(vmState.ID)
	report.StateDir = observe.RedactPath(mode, stateDir)
	hostStatusPath := filepath.Join(stateDir, sandbox.VFSHostStatusDir, sandbox.VFSHostStatusFileName)
	report.HostStatusPath = observe.RedactPath(mode, hostStatusPath)

	mounts, daemonRoots, source, listener, loadErr := inspectProbeMounts(hostStatusPath, vmState.Config, mode)
	report.HostStatusSource = source
	report.Listener = listener
	report.HostStatusError = loadErr

	probeSocket := opts.probeSocket(stateDir, rec)
	report.ProbeSocket = observe.RedactPath(mode, probeSocket)

	// One shared guest budget: a hung exec relay cannot multiply the wait by
	// the number of mounts.
	guestCtx, cancel := context.WithTimeout(ctx, opts.guestStatusTimeout)
	defer cancel()
	execSocketPath := mgr.ExecSocketPath(vmState.ID)

	for _, mount := range mounts {
		entry := inspectProbeMount{
			Mount:        mount.Mount,
			ProviderType: mount.ProviderType,
			HostPath:     mount.HostPath,
			DaemonRoot:   mount.DaemonRoot,
			GuestSession: inspectGuestSessionUnknown,
			GuestSource:  inspectGuestSourceMissing,
			HostSide:     mount.HostSide,
			Probe:        inspectProbePersisted,
			Errno:        mount.Errno,
			ErrKind:      mount.ErrKind,
			ErrOrig:      mount.ErrOriginal,
			DurMS:        mount.DurMS,
		}
		if entry.HostSide == "" {
			entry.HostSide = sandbox.VFSHostSideUnknown
		}

		if probeSocket != "" {
			result := sandbox.ProbeVFSMountOverSocket(ctx, probeSocket, mount.Mount, opts.liveProbeTimeout)
			entry.Probe = inspectProbeLive
			entry.DurMS = result.DurMS
			entry.Errno = result.Errno
			entry.ErrKind = result.ErrKind
			entry.ErrOrig = result.ErrOriginal
			if result.OK {
				entry.HostSide = sandbox.VFSHostSideOK
			} else {
				entry.HostSide = sandbox.VFSHostSideError
			}
		}

		applyInspectGuestSession(&entry, daemonRoots, vmState, execSocketPath, guestCtx, opts.execGuest)
		report.Mounts = append(report.Mounts, entry)
	}
	return report
}

// applyInspectGuestSession fills the guest half of a probe entry by reading the
// guest status document through the exec relay. It never changes the host half
// and never returns an error.
//
// The guest writes ONE status document per guest-fused daemon, not per
// configured mount: in the default (non-exact-destinations) layout a single
// daemon rooted at the workspace serves every mount beneath it. When the exact
// mount document is missing (or undecodable), the read is retried once with the
// owning daemon root's document inside the same shared guest budget, and
// GuestStatusMount records which document answered. A daemon-level "lost"
// covers every mount beneath that daemon (one shared VFS session), and is
// reported as lost for each such mount.
func applyInspectGuestSession(entry *inspectProbeMount, daemonRoots []string, vmState state.VMState, execSocketPath string, ctx context.Context, execGuest inspectExecGuestFunc) {
	if entry == nil {
		return
	}
	entry.GuestSession = inspectGuestSessionUnknown
	if vmState.Status != "running" {
		entry.GuestSource = inspectGuestSourceNoVM
		entry.GuestDetail = "vm status is " + emptyAsUnknown(vmState.Status)
		return
	}
	if execSocketPath == "" {
		entry.GuestSource = inspectGuestSourceRelayError
		entry.GuestDetail = "no exec relay socket path"
		return
	}

	exactPath := guestfused.FusedStatusPath(entry.Mount)
	session := readInspectGuestSession(ctx, execGuest, execSocketPath, exactPath)
	session.statusMount = entry.Mount

	// Fall back to the owning daemon's document when the per-mount document is
	// absent. An older snapshot may not record DaemonRoot, so derive it from the
	// VM config roots passed by the caller.
	daemonRoot := entry.DaemonRoot
	if daemonRoot == "" {
		daemonRoot = sandbox.VFSDaemonRootForMount(daemonRoots, entry.Mount)
	}
	if (session.source == inspectGuestSourceMissing || session.source == inspectGuestSourceDecode) &&
		daemonRoot != "" && filepath.Clean(daemonRoot) != filepath.Clean(entry.Mount) {
		retry := readInspectGuestSession(ctx, execGuest, execSocketPath, guestfused.FusedStatusPath(daemonRoot))
		if retry.source == inspectGuestSourceStatusFile || retry.source == inspectGuestSourceDecode {
			retry.statusMount = daemonRoot
			retry.daemonLevel = true
			session = retry
		}
	}

	entry.GuestSession = session.state
	entry.GuestSource = session.source
	entry.GuestStatusMount = session.statusMount
	entry.GuestSince = session.record.Since
	entry.GuestLastErr = session.record.LastError
	entry.GuestLastOp = session.record.LastOp
	entry.GuestRequests = session.record.Requests
	if session.daemonLevel {
		note := "daemon-level status document for " + session.statusMount
		if session.detail == "" {
			entry.GuestDetail = note
		} else {
			entry.GuestDetail = note + ": " + session.detail
		}
		return
	}
	entry.GuestDetail = session.detail
}

// inspectGuestSession is the parsed outcome of reading one guest status file.
type inspectGuestSession struct {
	state       string
	source      string
	detail      string
	statusMount string
	daemonLevel bool
	record      guestfused.FusedStatusRecord
}

// readInspectGuestSession reads and parses the guest status document with
// `cat <path>` over the exec relay. A missing file, a relay failure, a timeout
// and a malformed document all map to the "unknown" guest session state with a
// source/detail that says why; only a readable document reports ok|lost.
func readInspectGuestSession(ctx context.Context, execGuest inspectExecGuestFunc, execSocketPath, statusPath string) inspectGuestSession {
	result := inspectGuestSession{state: inspectGuestSessionUnknown, source: inspectGuestSourceMissing}
	if execGuest == nil {
		result.source = inspectGuestSourceRelayError
		result.detail = "exec relay unavailable"
		return result
	}

	command := api.ShellQuoteArgs([]string{"cat", statusPath})
	execResult, err := execGuest(ctx, execSocketPath, command, "", "")
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			result.source = inspectGuestSourceTimeout
		default:
			result.source = inspectGuestSourceRelayError
		}
		result.detail = err.Error()
		return result
	}
	if execResult == nil || execResult.ExitCode != 0 {
		result.source = inspectGuestSourceMissing
		if execResult != nil && len(execResult.Stderr) > 0 {
			result.detail = trimInspectDetail(string(execResult.Stderr))
		} else {
			result.detail = "guest status document not present at " + statusPath
		}
		return result
	}

	var record guestfused.FusedStatusRecord
	if err := json.Unmarshal(execResult.Stdout, &record); err != nil {
		result.source = inspectGuestSourceDecode
		result.detail = err.Error()
		return result
	}
	result.record = record
	result.source = inspectGuestSourceStatusFile
	switch record.State {
	case guestfused.FusedStatusStateOK:
		result.state = inspectGuestSessionOK
	case guestfused.FusedStatusStateLost:
		result.state = inspectGuestSessionLost
	default:
		result.state = inspectGuestSessionUnknown
		result.detail = "unrecognized guest status state " + strconv.Quote(record.State)
	}
	return result
}

// renderInspectOutput marshals the inspect document. Without a probe section it
// is byte-identical to the pre-probe output: the same struct, the same fields.
func renderInspectOutput(out inspectOutput, probe *inspectProbeOutput) ([]byte, error) {
	if probe == nil {
		return json.MarshalIndent(out, "", "  ")
	}
	return json.MarshalIndent(inspectOutputWithProbe{inspectOutput: out, Probe: probe}, "", "  ")
}

// writeInspectProbeSummary prints the one-line-per-mount diagnosis to w. It
// goes to stderr so the JSON document on stdout stays machine-parseable.
func writeInspectProbeSummary(w io.Writer, report inspectProbeOutput) {
	if w == nil {
		return
	}
	for _, mount := range report.Mounts {
		line := fmt.Sprintf("mount %s: host_side=%s probe=%s guest_session=%s",
			mount.Mount, mount.HostSide, mount.Probe, mount.GuestSession)
		if mount.ErrKind != "" {
			line += " host_err_kind=" + mount.ErrKind
		}
		if mount.GuestSource != "" && mount.GuestSource != inspectGuestSourceStatusFile {
			line += " guest_source=" + mount.GuestSource
		}
		if mount.GuestStatusMount != "" && filepath.Clean(mount.GuestStatusMount) != filepath.Clean(mount.Mount) {
			line += " guest_status_mount=" + mount.GuestStatusMount
		}
		fmt.Fprintln(w, line)
	}
}

func trimInspectDetail(value string) string {
	for len(value) > 0 {
		switch value[len(value)-1] {
		case '\n', '\r', ' ':
			value = value[:len(value)-1]
			continue
		}
		break
	}
	return value
}

func emptyAsUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}
