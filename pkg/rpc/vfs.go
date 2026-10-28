package rpc

import (
	"encoding/json"
	"strings"

	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/vfs"
)

// vfsStatsVM is implemented by VM backends that expose always-on host VFS
// counters. *sandbox.Sandbox satisfies it; mocks, non-sandbox implementations
// and older backends that do not implement it get a clear "not supported"
// error instead of a panic, so `vfs_stats` stays additive.
type vfsStatsVM interface {
	VFSStats() sandbox.VFSStats
}

// vfsDropSessionVM is implemented by VM backends that can deliberately close
// the host side of the VFS session attributed to a guest mount path. It is the
// deterministic trigger behind the diagnostic acceptance test.
type vfsDropSessionVM interface {
	VFSDropSession(mount string) (vfs.SessionInfo, error)
}

// unsupportedVFSMethod answers an additive diagnostic method that the active
// VM backend does not implement. The method is known to the server, so this is
// a clear "not supported" error rather than the generic method-not-found.
func unsupportedVFSMethod(req *Request, method string) *Response {
	return &Response{
		JSONRPC: "2.0",
		Error: &Error{
			Code:    ErrCodeInvalidRequest,
			Message: method + " is not supported by this RPC server",
		},
		ID: req.ID,
	}
}

func (h *Handler) noVMMethod(req *Request) *Response {
	return &Response{
		JSONRPC: "2.0",
		Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
		ID:      req.ID,
	}
}

// handleVFSStats returns the always-on host VFS counters plus the event sink
// dropped-record count. It only reads state: no request path is affected.
func (h *Handler) handleVFSStats(req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return h.noVMMethod(req)
	}
	statsVM, ok := vm.(vfsStatsVM)
	if !ok {
		return unsupportedVFSMethod(req, "vfs_stats")
	}
	return &Response{
		JSONRPC: "2.0",
		Result:  statsVM.VFSStats(),
		ID:      req.ID,
	}
}

// handleVFSDropSession closes the host side of the session attributed to the
// requested guest mount path. An unknown mount path is the only error case; a
// successful drop returns the closed session snapshot, including the
// diagnostic close reason.
func (h *Handler) handleVFSDropSession(req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return h.noVMMethod(req)
	}
	dropVM, ok := vm.(vfsDropSessionVM)
	if !ok {
		return unsupportedVFSMethod(req, "vfs_drop_session")
	}

	var params struct {
		Mount string `json:"mount"`
	}
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: ErrCodeInvalidParams, Message: "invalid params: " + err.Error()},
				ID:      req.ID,
			}
		}
	}
	mount := strings.TrimSpace(params.Mount)
	if mount == "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "mount is required"},
			ID:      req.ID,
		}
	}

	info, err := dropVM.VFSDropSession(mount)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}
	return &Response{
		JSONRPC: "2.0",
		Result:  info,
		ID:      req.ID,
	}
}
