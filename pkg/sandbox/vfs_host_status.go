package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// Host VFS status document.
//
// The document is the persisted half of `matchlock inspect --probe-mounts`: it
// is written to <vm state dir>/vfs/host-status.json so a CLI running in another
// process can report the host side of every configured mount and the session
// state the host observed, without a guest connection. Writes are atomic
// (temp file + rename) and failures are never returned to the caller:
// instrumentation must not change sandbox behaviour.
const (
	// VFSHostStatusDir is the state-directory subdirectory holding the status
	// document.
	VFSHostStatusDir = "vfs"
	// VFSHostStatusFileName is the status document file name.
	VFSHostStatusFileName = "host-status.json"

	// VFSHostSideOK means a host-side probe of the mount succeeded.
	VFSHostSideOK = "ok"
	// VFSHostSideError means a host-side probe of the mount failed.
	VFSHostSideError = "error"
	// VFSHostSideUnknown means the mount has not been probed in this snapshot.
	VFSHostSideUnknown = "unknown"
)

// vfsHostProbeBudget bounds one background probe pass. It is a diagnostic budget
// only: the probe runs off the connection-handler goroutine, so a slow provider
// can only delay the persisted snapshot, never a guest request.
const vfsHostProbeBudget = 5 * time.Second

// vfsHostProbeStopTimeout bounds how long Close waits for an in-flight probe
// pass before tearing the VFS providers down. A probe still running after the
// budget simply finishes against a closed provider (a dispatch, not a write).
const vfsHostProbeStopTimeout = 2 * time.Second

// vfsHostStatusRename is the atomic-replacement seam. Tests substitute it to
// prove that a failed rename leaves the previous complete document intact.
var vfsHostStatusRename = os.Rename

// VFSResourceStatus is the host resource context recorded with the status
// document. It is informational only: taking the snapshot changes no limit.
type VFSResourceStatus struct {
	NOFILELimit   uint64 `json:"nofile_limit,omitempty"`
	NOFILECurrent uint64 `json:"nofile_cur,omitempty"`
	OpenFDs       int    `json:"open_fds"`
	OpenFDsError  string `json:"open_fds_error,omitempty"`
}

// VFSMountStatus is the persisted per-mount diagnostic status. Mount is the
// configured guest path (guest paths are not secret; host paths are redacted by
// the configured path mode). HostSide is always present and is one of
// VFSHostSideOK/Error/Unknown.
type VFSMountStatus struct {
	Mount        string  `json:"mount"`
	ProviderType string  `json:"provider_type,omitempty"`
	HostPath     string  `json:"host_path,omitempty"`
	HostSide     string  `json:"host_side"`
	Probed       bool    `json:"probed"`
	Errno        int32   `json:"errno,omitempty"`
	ErrKind      string  `json:"err_kind,omitempty"`
	ErrOriginal  string  `json:"err_original,omitempty"`
	DurMS        float64 `json:"dur_ms,omitempty"`

	// SessionState/Session/Requests/Errors describe the most recent host VFS
	// session attributed to this mount (from the always-on session registry).
	SessionState string `json:"session_state,omitempty"`
	Session      string `json:"session,omitempty"`
	Requests     uint64 `json:"session_requests,omitempty"`
	Errors       uint64 `json:"session_errors,omitempty"`

	// DaemonRoot is the guest directory whose guest-fused daemon serves this
	// mount (the deepest configured daemon root that is an ancestor-or-equal of
	// Mount), matching how guest-init starts one daemon per root. The guest
	// writes one status document per daemon, so the inspect CLI uses this to
	// fall back to the owning document for a mount beneath the workspace.
	DaemonRoot string `json:"daemon_root,omitempty"`
}

// VFSHostStatus is the persisted host-side VFS status document. It is a
// point-in-time snapshot; a reader must treat a missing document as "unknown"
// (for example a VM created by an older build).
type VFSHostStatus struct {
	VMID        string            `json:"vm_id,omitempty"`
	GeneratedAt string            `json:"generated_at"`
	Listener    string            `json:"listener,omitempty"`
	Mounts      []VFSMountStatus  `json:"mounts"`
	Counters    vfs.VFSStats      `json:"counters"`
	Sessions    []vfs.SessionInfo `json:"sessions,omitempty"`
	Resources   VFSResourceStatus `json:"resources"`

	// FUSEDaemonRoots lists the guest directories where guest-init starts a
	// guest-fused daemon for this VM (one per root; empty when no daemon runs).
	// A guest status document is written per daemon root, which is what lets
	// `inspect --probe-mounts` find a mount's status under its owning daemon.
	FUSEDaemonRoots []string `json:"fuse_daemon_roots,omitempty"`
}

// VFSHostStatusPath returns the status document path for this sandbox, or ""
// when the sandbox has no state manager or id (a test stub).
func (s *Sandbox) VFSHostStatusPath() string {
	if s == nil || s.stateMgr == nil || s.id == "" {
		return ""
	}
	return filepath.Join(s.stateMgr.Dir(s.id), VFSHostStatusDir, VFSHostStatusFileName)
}

// VFSStatus builds a host VFS status snapshot and persists it. Persisting is
// best-effort: a missing or unwritable state directory never fails the caller.
func (s *Sandbox) VFSStatus() VFSHostStatus {
	status := s.buildVFSHostStatus()
	_ = s.persistVFSHostStatus(status)
	return status
}

// LoadVFSHostStatus reads a persisted host VFS status document (see
// VFSHostStatusPath). It returns a wrapped error for a missing or unreadable
// document; a caller that treats those as "unknown" can check
// errors.Is(err, fs.ErrNotExist) (the underlying OS error is preserved).
func LoadVFSHostStatus(path string) (VFSHostStatus, error) {
	var status VFSHostStatus
	if path == "" {
		return status, errx.With(ErrVFSHostStatusRead, ": empty path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return status, errx.Wrap(ErrVFSHostStatusRead, err)
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return status, errx.Wrap(ErrVFSHostStatusDecode, err)
	}
	return status, nil
}

// VFSMountsFromConfig describes the configured VFS mounts of a VM config as
// status entries with an unknown host side. It is the fallback for
// `matchlock inspect --probe-mounts` when a VM has no persisted status document
// (for example a VM created by an older build) and reuses the document's exact
// provider-type and host-path redaction rules.
func VFSMountsFromConfig(config *api.Config, mode observe.PathMode) []VFSMountStatus {
	descriptions := describeVFSConfigMounts(config, mode)
	roots := VFSDaemonRoots(config)
	mounts := make([]VFSMountStatus, 0, len(descriptions))
	for _, description := range descriptions {
		mounts = append(mounts, VFSMountStatus{
			Mount:        description.GuestPath,
			ProviderType: description.ProviderType,
			HostPath:     description.HostPath,
			HostSide:     VFSHostSideUnknown,
			DaemonRoot:   VFSDaemonRootForMount(roots, description.GuestPath),
		})
	}
	return mounts
}

// VFSDaemonRoots returns the guest directories where guest-init starts a
// guest-fused daemon for this VM config, in the same layout it uses:
//
//   - default (non-exact-destinations) layout: the single workspace root, when
//     a workspace is configured (without a workspace guest-init starts no
//     daemon at all);
//   - exact-destinations layout: the non-nested FUSE mountpoints from
//     VFSFUSEMountpoints, which already include the workspace when set.
//
// Both the sandbox status document and the inspect CLI use this one rule, so a
// snapshot and the CLI cannot disagree about which daemon serves a mount.
func VFSDaemonRoots(config *api.Config) []string {
	if config == nil || config.VFS == nil {
		return nil
	}
	if config.VFS.ExactDestinations {
		return VFSFUSEMountpoints(config)
	}
	if config.VFS.Workspace == "" {
		return nil
	}
	return []string{filepath.Clean(config.VFS.Workspace)}
}

// VFSDaemonRootForMount returns the deepest daemon root that serves guestPath
// (an ancestor-or-equal of the configured guest path). It matches how
// guest-init decides which daemon owns a mount: a daemon rooted at the
// workspace serves every mount beneath it, while an exact destination is served
// by its own daemon. An empty result means no daemon serves the path.
func VFSDaemonRootForMount(roots []string, guestPath string) string {
	cleanPath := filepath.Clean(guestPath)
	best := ""
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		if cleanRoot == "" {
			continue
		}
		if cleanPath != cleanRoot && !strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator)) {
			continue
		}
		if len(cleanRoot) > len(best) {
			best = cleanRoot
		}
	}
	return best
}

// NewVFSStatusSandbox builds a headless Sandbox for the host VFS status
// surfaces: no VM, machine or networking, just the diagnostic state the status
// document and the host-side probe need. It lets host-side tooling (and the
// inspect CLI tests) run the real probe implementation instead of hand-building
// a document.
func NewVFSStatusSandbox(id string, config *api.Config, provider vfs.Provider, mgr *state.Manager, listener string, mode observe.PathMode) *Sandbox {
	return &Sandbox{
		id:          id,
		config:      config,
		vfsServer:   vfs.NewVFSServer(provider),
		stateMgr:    mgr,
		vfsListener: listener,
		logPaths:    mode,
	}
}

// ProbeVFSMounts runs a fresh host-side probe for every configured mount and
// persists the resulting document. The probe is read-only and never fails:
// per-mount failures are reported in the document, which is the point of the
// diagnostic. The returned error is only a canceled/expired context.
func (s *Sandbox) ProbeVFSMounts(ctx context.Context) (VFSHostStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	status := s.buildVFSHostStatus()
	for i := range status.Mounts {
		if err := ctx.Err(); err != nil {
			s.refreshVFSHostStatusRuntime(&status)
			_ = s.persistVFSHostStatus(status)
			return status, err
		}
		if s.vfsServer == nil {
			break
		}
		result := s.vfsServer.Probe(status.Mounts[i].Mount)
		applyVFSProbeResult(&status.Mounts[i], result)
	}
	s.refreshVFSHostStatusRuntime(&status)
	_ = s.persistVFSHostStatus(status)
	return status, nil
}

// onVFSSessionChange persists a fresh snapshot at a VFS session transition and
// schedules the background host-side probe. It is the observer the sandbox
// attaches to its VFS server, so the document reflects session open/close
// without polling. The probe runs off this goroutine (which is the connection
// handler), so request latency and the protocol are unchanged.
func (s *Sandbox) onVFSSessionChange() {
	if s == nil {
		return
	}
	_ = s.persistVFSHostStatus(s.buildVFSHostStatus())
	s.scheduleVFSHostProbe()
}

// vfsHostProbeState is the single-flight state of the background host-side
// probe. A session transition marks a pass pending; at most one worker goroutine
// exists and it drains pending passes until none is left. Everything is guarded
// by mu so a probe is never added after stop() has begun waiting.
type vfsHostProbeState struct {
	mu      sync.Mutex
	running bool
	pending bool
	stopped bool
	wg      sync.WaitGroup
}

// scheduleVFSHostProbe requests one coalesced background host-side probe pass.
// It never blocks the caller.
func (s *Sandbox) scheduleVFSHostProbe() {
	if s == nil {
		return
	}
	state := &s.vfsProbe
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stopped {
		return
	}
	state.pending = true
	if state.running {
		return
	}
	state.running = true
	state.wg.Add(1)
	go s.runVFSHostProbePasses(state)
}

// runVFSHostProbePasses drains coalesced probe requests. Each pass is bounded by
// vfsHostProbeBudget; ProbeVFSMounts itself never fails (a canceled budget just
// persists the partial snapshot), so this loop cannot affect the sandbox.
func (s *Sandbox) runVFSHostProbePasses(state *vfsHostProbeState) {
	defer state.wg.Done()
	for {
		state.mu.Lock()
		if state.stopped || !state.pending {
			state.pending = false
			state.running = false
			state.mu.Unlock()
			return
		}
		state.pending = false
		state.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), vfsHostProbeBudget)
		_, _ = s.ProbeVFSMounts(ctx)
		cancel()
	}
}

// stopVFSHostProbe marks further probes as stopped and waits (bounded) for an
// in-flight pass, so Close does not close the VFS providers out from under a
// probe dispatch. A late snapshot write would be harmless, but a probe after
// the providers were closed is not worth racing.
func (state *vfsHostProbeState) stop() {
	if state == nil {
		return
	}
	state.mu.Lock()
	state.stopped = true
	state.pending = false
	state.mu.Unlock()

	done := make(chan struct{})
	go func() {
		state.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(vfsHostProbeStopTimeout):
	}
}

// vfsHostProbeIdle reports whether no probe pass is running or pending. Tests
// use it to wait for the background probe before asserting the document.
func (state *vfsHostProbeState) idle() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return !state.running && !state.pending
}

// buildVFSHostStatus assembles a snapshot from the configured mounts, the
// always-on session registry, the VFS counters and the host resource context.
// It does not probe and does not write.
func (s *Sandbox) buildVFSHostStatus() VFSHostStatus {
	status := VFSHostStatus{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Mounts:      []VFSMountStatus{},
	}
	if s == nil {
		return status
	}
	status.VMID = s.id
	status.Listener = s.vfsListener
	status.Resources = VFSResourceStatus(readResourceSnapshot())

	roots := VFSDaemonRoots(s.config)
	status.FUSEDaemonRoots = roots
	for _, mount := range describeVFSConfigMounts(s.config, s.logPaths) {
		status.Mounts = append(status.Mounts, VFSMountStatus{
			Mount:        mount.GuestPath,
			ProviderType: mount.ProviderType,
			HostPath:     mount.HostPath,
			HostSide:     VFSHostSideUnknown,
			DaemonRoot:   VFSDaemonRootForMount(roots, mount.GuestPath),
		})
	}
	sort.Slice(status.Mounts, func(i, j int) bool {
		return status.Mounts[i].Mount < status.Mounts[j].Mount
	})

	s.refreshVFSHostStatusRuntime(&status)
	return status
}

// refreshVFSHostStatusRuntime refreshes the server-derived parts of a snapshot:
// the mounted-session attribution, the counters and the session list. It is
// used before persisting so a document written after a probe carries the probe
// counters.
func (s *Sandbox) refreshVFSHostStatusRuntime(status *VFSHostStatus) {
	if s == nil || status == nil || s.vfsServer == nil {
		return
	}
	status.Counters = s.vfsServer.Stats()
	sessions := s.vfsServer.Sessions()
	status.Sessions = sessions
	for i := range status.Mounts {
		if info, ok := latestSessionForMount(sessions, status.Mounts[i].Mount); ok {
			status.Mounts[i].SessionState = info.State
			status.Mounts[i].Session = info.Session
			status.Mounts[i].Requests = info.Requests
			status.Mounts[i].Errors = info.Errors
		}
	}
}

// vfsConfigMountDescription is the unredacted guest path plus the redacted
// provider description used by the status document. Unlike the startup event
// table the guest path stays complete, because the CLI matches it against the
// VM configuration; only host paths are redacted.
type vfsConfigMountDescription struct {
	GuestPath    string
	ProviderType string
	HostPath     string
}

func describeVFSConfigMounts(config *api.Config, mode observe.PathMode) []vfsConfigMountDescription {
	if config == nil || config.VFS == nil || len(config.VFS.Mounts) == 0 {
		return nil
	}
	guestPaths := make([]string, 0, len(config.VFS.Mounts))
	for guestPath := range config.VFS.Mounts {
		guestPaths = append(guestPaths, guestPath)
	}
	sort.Strings(guestPaths)

	descriptions := make([]vfsConfigMountDescription, 0, len(guestPaths))
	for _, guestPath := range guestPaths {
		mount := config.VFS.Mounts[guestPath]
		providerType := mount.Type
		if providerType == "" {
			// buildVFSProviders falls back to a memory provider for an
			// unspecified type.
			providerType = api.MountTypeMemory
		}
		descriptions = append(descriptions, vfsConfigMountDescription{
			GuestPath:    filepath.Clean(guestPath),
			ProviderType: providerType,
			HostPath:     observe.RedactPath(mode, mount.HostPath),
		})
	}
	return descriptions
}

// latestSessionForMount returns the most recently registered session attributed
// to guestPath. Closed sessions are retained (bounded) so a lost session stays
// visible in the document after it closes.
func latestSessionForMount(sessions []vfs.SessionInfo, guestPath string) (vfs.SessionInfo, bool) {
	cleaned := filepath.Clean(guestPath)
	var latest vfs.SessionInfo
	found := false
	for _, info := range sessions {
		if info.Mount == "" || filepath.Clean(info.Mount) != cleaned {
			continue
		}
		if !found || info.ID > latest.ID {
			latest = info
			found = true
		}
	}
	return latest, found
}

// applyVFSProbeResult records a probe outcome on the persisted mount entry.
func applyVFSProbeResult(mount *VFSMountStatus, result vfs.ProbeResult) {
	if mount == nil {
		return
	}
	mount.Probed = true
	mount.DurMS = result.DurMS
	if result.OK {
		mount.HostSide = VFSHostSideOK
		mount.Errno = 0
		mount.ErrKind = ""
		mount.ErrOriginal = ""
		return
	}
	mount.HostSide = VFSHostSideError
	mount.Errno = result.Errno
	mount.ErrKind = result.ErrKind
	mount.ErrOriginal = result.ErrOriginal
}

// persistVFSHostStatus writes the status document atomically. Every failure is
// returned for tests but ignored by the public surfaces: a broken state
// directory must never break a sandbox operation.
func (s *Sandbox) persistVFSHostStatus(status VFSHostStatus) error {
	if s == nil {
		return nil
	}
	target := s.VFSHostStatusPath()
	if target == "" {
		return nil
	}
	return writeVFSHostStatusFile(target, status)
}

// writeVFSHostStatusFile atomically replaces target with the JSON document: the
// document is written to a temporary file in the same directory and renamed
// into place, so a concurrent reader always sees either the previous complete
// document or the new one, never a partial write.
func writeVFSHostStatusFile(target string, status VFSHostStatus) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".host-status-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := vfsHostStatusRename(tmpName, target); err != nil {
		return err
	}
	tmpName = ""
	return nil
}
