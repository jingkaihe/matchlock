package sdk

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jingkaihe/matchlock/internal/errx"
)

// VFSStatsOp is the per-operation counter snapshot returned by VFSStats.
type VFSStatsOp struct {
	Requests uint64 `json:"requests"`
	Errors   uint64 `json:"errors"`
}

// VFSStats is the host VFS diagnostic counter snapshot returned by the
// vfs_stats JSON-RPC method. It is always-on and never depends on the logging
// level.
type VFSStats struct {
	Requests     uint64 `json:"requests"`
	Errors       uint64 `json:"errors"`
	SessionsOpen uint64 `json:"sessions_open"`
	SessionsLost uint64 `json:"sessions_lost"`
	// Dropped counts event records discarded because the host event sink queue
	// was full. It is a visibility signal, not an operation failure.
	Dropped      uint64                `json:"dropped"`
	Ops          map[string]VFSStatsOp `json:"ops,omitempty"`
	ErrorsByKind map[string]uint64     `json:"errors_by_kind,omitempty"`
}

// VFSDropSessionResult describes the session a vfs_drop_session call closed.
type VFSDropSessionResult struct {
	ID          uint64 `json:"id"`
	Session     string `json:"session,omitempty"`
	Mount       string `json:"mount,omitempty"`
	State       string `json:"state"`
	CloseReason string `json:"close_reason,omitempty"`
	Requests    uint64 `json:"requests"`
	Errors      uint64 `json:"errors"`
}

// VFSStats returns the host VFS counters. It is a read-only diagnostic and
// never affects a running request.
func (c *Client) VFSStats(ctx context.Context) (*VFSStats, error) {
	result, err := c.sendRequestCtx(ctx, "vfs_stats", nil, nil)
	if err != nil {
		return nil, err
	}

	var parsed VFSStats
	if err := json.Unmarshal(result, &parsed); err != nil {
		return nil, errx.Wrap(ErrParseVFSStats, err)
	}
	return &parsed, nil
}

// VFSDropSession deliberately closes the host side of the VFS session
// attributed to the given guest mount path. It exists so a diagnostic test can
// reproduce a lost VFS session deterministically; normal clients never call
// it. Other mounts are unaffected.
func (c *Client) VFSDropSession(ctx context.Context, mount string) (*VFSDropSessionResult, error) {
	trimmed := strings.TrimSpace(mount)
	if trimmed == "" {
		return nil, ErrVFSDropSessionMount
	}

	params := map[string]string{"mount": trimmed}
	result, err := c.sendRequestCtx(ctx, "vfs_drop_session", params, nil)
	if err != nil {
		return nil, err
	}

	var parsed VFSDropSessionResult
	if err := json.Unmarshal(result, &parsed); err != nil {
		return nil, errx.Wrap(ErrParseVFSDropSession, err)
	}
	return &parsed, nil
}
