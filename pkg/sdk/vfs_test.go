package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVFSStatsParsesCounters(t *testing.T) {
	var capturedMethod string
	client, cleanup := newScriptedClient(t, func(req request) response {
		capturedMethod = req.Method
		return response{
			JSONRPC: "2.0",
			Result: []byte(`{
				"requests": 9,
				"errors": 2,
				"sessions_open": 1,
				"sessions_lost": 3,
				"dropped": 4,
				"ops": {"getattr": {"requests": 5, "errors": 1}},
				"errors_by_kind": {"eof": 2}
			}`),
			ID: &req.ID,
		}
	})
	defer cleanup()

	stats, err := client.VFSStats(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "vfs_stats", capturedMethod)
	require.NotNil(t, stats)
	assert.Equal(t, uint64(9), stats.Requests)
	assert.Equal(t, uint64(2), stats.Errors)
	assert.Equal(t, uint64(1), stats.SessionsOpen)
	assert.Equal(t, uint64(3), stats.SessionsLost)
	assert.Equal(t, uint64(4), stats.Dropped)
	assert.Equal(t, uint64(5), stats.Ops["getattr"].Requests)
	assert.Equal(t, uint64(1), stats.Ops["getattr"].Errors)
	assert.Equal(t, uint64(2), stats.ErrorsByKind["eof"])
}

func TestVFSDropSessionSendsMountAndParsesResult(t *testing.T) {
	var capturedMethod, capturedMount string
	client, cleanup := newScriptedClient(t, func(req request) response {
		capturedMethod = req.Method
		if params, ok := req.Params.(map[string]interface{}); ok {
			capturedMount, _ = params["mount"].(string)
		}
		return response{
			JSONRPC: "2.0",
			Result: []byte(`{
				"id": 7,
				"session": "3:5001",
				"mount": "/guest/repo",
				"state": "closed",
				"close_reason": "diagnostic",
				"requests": 9,
				"errors": 1
			}`),
			ID: &req.ID,
		}
	})
	defer cleanup()

	result, err := client.VFSDropSession(context.Background(), "/guest/repo")
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "vfs_drop_session", capturedMethod)
	assert.Equal(t, "/guest/repo", capturedMount)
	assert.Equal(t, uint64(7), result.ID)
	assert.Equal(t, "3:5001", result.Session)
	assert.Equal(t, "/guest/repo", result.Mount)
	assert.Equal(t, "closed", result.State)
	assert.Equal(t, "diagnostic", result.CloseReason)
	assert.Equal(t, uint64(9), result.Requests)
	assert.Equal(t, uint64(1), result.Errors)
}

func TestVFSDropSessionPropagatesRPCError(t *testing.T) {
	client, cleanup := newScriptedClient(t, func(req request) response {
		return response{
			JSONRPC: "2.0",
			Error: &rpcError{
				Code:    ErrCodeVMFailed,
				Message: "vfs session not found: /guest/nope",
			},
			ID: &req.ID,
		}
	})
	defer cleanup()

	_, err := client.VFSDropSession(context.Background(), "/guest/nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/guest/nope")
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	assert.True(t, rpcErr.IsVMError())
}

func TestVFSDropSessionRequiresMount(t *testing.T) {
	// A zero-value client proves the validation happens before any request is
	// sent (a send would panic on the nil stdin).
	client := &Client{}

	_, err := client.VFSDropSession(context.Background(), "  ")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrVFSDropSessionMount)
}

func TestVFSStatsRejectsMalformedResult(t *testing.T) {
	client, cleanup := newScriptedClient(t, func(req request) response {
		return response{
			JSONRPC: "2.0",
			Result:  []byte(`"not-an-object"`),
			ID:      &req.ID,
		}
	})
	defer cleanup()

	_, err := client.VFSStats(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrParseVFSStats)
}

func TestVFSDropSessionRejectsMalformedResult(t *testing.T) {
	client, cleanup := newScriptedClient(t, func(req request) response {
		return response{
			JSONRPC: "2.0",
			Result:  []byte(`{"id":"not-a-number"}`),
			ID:      &req.ID,
		}
	})
	defer cleanup()

	_, err := client.VFSDropSession(context.Background(), "/guest/repo")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrParseVFSDropSession)
}
