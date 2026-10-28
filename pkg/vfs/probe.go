package vfs

import (
	"sort"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// mountPathLister is implemented by providers that can enumerate their
// configured guest mount paths. MountRouter implements it and the provider
// wrappers forward it (interceptProvider, ReadonlyProvider). The VFS server
// uses it only to enumerate mounts for diagnostics; it never changes which
// provider serves a request, and a provider that does not implement it simply
// reports no mounts.
type mountPathLister interface {
	MountPaths() []string
}

// ProbeResult is the outcome of one host-side, read-only mount probe.
//
// The probe dispatches an OpGetattr for the guest mount path through the exact
// same provider path a guest request would take (including the interception
// wrapper and caller plumbing), but without a guest connection. It is how an
// operator distinguishes "the host VFS server can still serve this mount" from
// "the guest session is dead".
//
// OK is true when the dispatch succeeded. Errno is the mapped errno exactly as
// it would be returned to a guest request (a negative value, e.g. -ENOENT for
// a missing path); ErrKind/ErrOriginal carry the classification and the
// original error text for diagnosis and never affect the mapped errno.
type ProbeResult struct {
	Mount       string  `json:"mount"`
	OK          bool    `json:"ok"`
	Errno       int32   `json:"errno,omitempty"`
	ErrKind     string  `json:"err_kind,omitempty"`
	ErrOriginal string  `json:"err_original,omitempty"`
	DurMS       float64 `json:"dur_ms"`
}

// Mounts returns the configured guest mount paths the server can serve, sorted
// for stable output. It returns nil for a nil server or a provider that does
// not expose a mount table (for example a bare memory provider).
func (s *VFSServer) Mounts() []string {
	if s == nil || s.provider == nil {
		return nil
	}
	lister, ok := s.provider.(mountPathLister)
	if !ok {
		return nil
	}
	paths := lister.MountPaths()
	if len(paths) == 0 {
		return nil
	}
	sorted := make([]string, len(paths))
	copy(sorted, paths)
	sort.Strings(sorted)
	return sorted
}

// Probe performs one fresh, read-only host-side dispatch for a guest mount
// path: an OpGetattr through the configured provider. It never fails and never
// returns an error: the outcome is carried in the result so a caller can report
// per-mount health (an unreachable host path is itself the diagnosis).
//
// The probe is a normal internal dispatch, so it updates the always-on VFS
// counters and may emit an op record exactly like a guest request would. It
// changes no session state, no provider state and no mount configuration.
func (s *VFSServer) Probe(guestPath string) ProbeResult {
	start := time.Now()
	result := ProbeResult{Mount: guestPath}

	if s == nil || s.provider == nil {
		result.ErrKind = observe.ErrKindOther
		result.ErrOriginal = "vfs server unavailable"
		result.DurMS = float64(time.Since(start)) / float64(time.Millisecond)
		return result
	}

	req := &VFSRequest{Op: OpGetattr, Path: guestPath}
	resp, cause := s.dispatchTraced("", nil, req)
	result.DurMS = float64(time.Since(start)) / float64(time.Millisecond)

	if resp == nil || resp.Err == 0 {
		result.OK = true
		return result
	}
	result.Errno = resp.Err
	result.ErrKind, result.ErrOriginal = classifyVFSFailure(resp.Err, cause)
	return result
}
