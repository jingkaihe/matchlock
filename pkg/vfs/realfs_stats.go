package vfs

import (
	"sync/atomic"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// provider resource operations counted by RealFSProvider. The list is fixed so
// the counters can be plain atomics: the request path never allocates and never
// takes a lock.
const (
	providerOpStat = iota
	providerOpReadDir
	providerOpOpen
	providerOpCreate
	providerOpMkdir
	providerOpChmod
	providerOpRemove
	providerOpRemoveAll
	providerOpRename
	providerOpSymlink
	providerOpReadlink
	providerOpLink
	providerOpFsync
	providerOpHandleRead
	providerOpHandleWrite
	providerOpHandleSync
	providerOpHandleTruncate
	providerOpHandleStat
	providerOpHandleClose
	providerOpSlots
)

// providerOpNames maps a counter slot to the stable name used in snapshots.
var providerOpNames = [providerOpSlots]string{
	"stat",
	"readdir",
	"open",
	"create",
	"mkdir",
	"chmod",
	"remove",
	"remove_all",
	"rename",
	"symlink",
	"readlink",
	"link",
	"fsync",
	"handle_read",
	"handle_write",
	"handle_sync",
	"handle_truncate",
	"handle_stat",
	"handle_close",
}

// ProviderResourceStats is a point-in-time snapshot of a provider's host-side
// resource counters. It is always-on (no logging level required) and is safe to
// read while operations are in flight.
//
// Opens counts host fd opens attempted by the provider; EMFILE/ENOSPC count
// returned errors classified into those kinds (including *os.PathError
// wrappers); ErrorsByOp is the per-operation error distribution. None of these
// values influence the error or value a caller receives.
type ProviderResourceStats struct {
	Opens      uint64            `json:"opens"`
	EMFILE     uint64            `json:"emfile"`
	ENOSPC     uint64            `json:"enospc"`
	Errors     uint64            `json:"errors"`
	ErrorsByOp map[string]uint64 `json:"errors_by_op,omitempty"`
}

// ResourceStatsProvider is implemented by providers that expose host-side
// resource counters. MountRouter, interceptProvider and ReadonlyProvider
// forward it to the provider they wrap so a wrapper never silently drops the
// counters.
type ResourceStatsProvider interface {
	ResourceStats() ProviderResourceStats
}

// ResourceStatsOf discovers the resource counters of a provider through any
// wrapper that forwards them. The bool is false when the provider (or none of
// its wrapped providers) implements ResourceStatsProvider.
func ResourceStatsOf(p Provider) (ProviderResourceStats, bool) {
	if p == nil {
		return ProviderResourceStats{}, false
	}
	provider, ok := p.(ResourceStatsProvider)
	if !ok {
		return ProviderResourceStats{}, false
	}
	return provider.ResourceStats(), true
}

// providerResourceCounters holds the always-on counters of a RealFSProvider.
// A single pointer is shared with withCaller clones and any wrapper that
// forwards the provider, so every view of one mount reports one counter set.
type providerResourceCounters struct {
	opens      atomic.Uint64
	emfile     atomic.Uint64
	enospc     atomic.Uint64
	errors     atomic.Uint64
	errorsByOp [providerOpSlots]atomic.Uint64
}

// noteOpen records a host fd open attempt. The caller records the outcome
// separately through countError so a failed open is classified exactly once.
func (c *providerResourceCounters) noteOpen() {
	if c == nil {
		return
	}
	c.opens.Add(1)
}

// countError records a returned operation error. It classifies only for
// logging/counters; the error itself is returned to the caller unchanged.
func (c *providerResourceCounters) countError(op int, err error) {
	if c == nil || err == nil {
		return
	}
	if op >= 0 && op < providerOpSlots {
		c.errorsByOp[op].Add(1)
	}
	c.errors.Add(1)
	switch observe.ErrKind(err) {
	case observe.ErrKindEMFILE:
		c.emfile.Add(1)
	case observe.ErrKindENOSPC:
		c.enospc.Add(1)
	}
}

func (c *providerResourceCounters) snapshot() ProviderResourceStats {
	if c == nil {
		return ProviderResourceStats{}
	}
	stats := ProviderResourceStats{
		Opens:      c.opens.Load(),
		EMFILE:     c.emfile.Load(),
		ENOSPC:     c.enospc.Load(),
		Errors:     c.errors.Load(),
		ErrorsByOp: make(map[string]uint64),
	}
	for op := 0; op < providerOpSlots; op++ {
		if count := c.errorsByOp[op].Load(); count > 0 {
			stats.ErrorsByOp[providerOpNames[op]] = count
		}
	}
	return stats
}

// ResourceStats returns the host-side resource counters accumulated by this
// provider. A nil receiver returns a zero snapshot.
func (p *RealFSProvider) ResourceStats() ProviderResourceStats {
	if p == nil {
		return ProviderResourceStats{}
	}
	return p.stats.snapshot()
}

// countError records an operation error on the provider's counters.
func (p *RealFSProvider) countError(op int, err error) {
	if p == nil {
		return
	}
	p.stats.countError(op, err)
}

// noteOpen records a host fd open attempt for this provider.
func (p *RealFSProvider) noteOpen() {
	if p == nil {
		return
	}
	p.stats.noteOpen()
}

// ResourceStats aggregates the counters of every mount provider that exposes
// them. Providers without counters (for example the in-memory provider)
// contribute nothing instead of hiding the counters of the others.
func (r *MountRouter) ResourceStats() ProviderResourceStats {
	if r == nil {
		return ProviderResourceStats{}
	}
	var aggregate ProviderResourceStats
	aggregate.ErrorsByOp = make(map[string]uint64)
	for _, m := range r.mounts {
		stats, ok := ResourceStatsOf(m.provider)
		if !ok {
			continue
		}
		aggregate.Opens += stats.Opens
		aggregate.EMFILE += stats.EMFILE
		aggregate.ENOSPC += stats.ENOSPC
		aggregate.Errors += stats.Errors
		for op, count := range stats.ErrorsByOp {
			aggregate.ErrorsByOp[op] += count
		}
	}
	if len(aggregate.ErrorsByOp) == 0 {
		aggregate.ErrorsByOp = nil
	}
	return aggregate
}

// ResourceStats forwards to the wrapped provider so interception does not drop
// the concrete provider's counters.
func (p *interceptProvider) ResourceStats() ProviderResourceStats {
	if p == nil {
		return ProviderResourceStats{}
	}
	stats, ok := ResourceStatsOf(p.inner)
	if !ok {
		return ProviderResourceStats{}
	}
	return stats
}

// ResourceStats forwards to the wrapped provider so a read-only mount still
// reports the concrete provider's counters.
func (p *ReadonlyProvider) ResourceStats() ProviderResourceStats {
	if p == nil {
		return ProviderResourceStats{}
	}
	stats, ok := ResourceStatsOf(p.inner)
	if !ok {
		return ProviderResourceStats{}
	}
	return stats
}
