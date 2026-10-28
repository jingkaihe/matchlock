package observe

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewEventUsesInjectedClockInUTC(t *testing.T) {
	zone := time.FixedZone("UTC+1", 3600)
	fixed := time.Date(2026, 10, 27, 12, 34, 56, 123000000, zone)

	event := NewEvent(func() time.Time { return fixed })

	parsed, err := time.Parse(time.RFC3339, event.TS)
	require.NoError(t, err, "ts must be RFC3339")
	assert.Equal(t, fixed.UTC(), parsed.UTC())
	assert.Equal(t, time.UTC, parsed.Location())
	assert.True(t, strings.HasSuffix(event.TS, "Z"), "ts must be UTC, got %q", event.TS)
	assert.Equal(t, "2026-10-27T11:34:56.123Z", event.TS)
}

func TestNewEventNilClockIsUsable(t *testing.T) {
	before := time.Now().Add(-time.Minute)

	event := NewEvent(nil)

	parsed, err := time.Parse(time.RFC3339, event.TS)
	require.NoError(t, err)
	assert.False(t, parsed.Before(before), "nil clock must default to time.Now")
	assert.Equal(t, time.UTC, parsed.Location())
}

func TestEventMarshalsToSingleLineWithDocumentedFields(t *testing.T) {
	fixed := time.Date(2026, 10, 27, 12, 34, 56, 0, time.UTC)
	event := NewEvent(func() time.Time { return fixed })
	event.VMID = "vm-123"
	event.Side = SideHost
	event.Component = ComponentVFS
	event.Event = EventSessionClose
	event.Reason = ReasonReadHeader
	event.Path = "/Users/alice/..."
	event.Session = "3:5001"
	event.Mount = "/Users/alice/..."
	event.Provider = &Provider{Type: "host_fs", Path: "/Users/alice/..."}
	event.Op = "read"
	event.Hook = "deny-tmp-writes"
	event.Phase = "before"
	event.Ino = 42
	event.Bytes = 4096
	event.DurMS = 1.5
	event.ErrKind = ErrKindEOF
	event.ErrnoMapped = 5
	event.ErrOriginal = "*os.PathError: read /x: EOF"
	event.Listener = "vsock:3:5001"
	event.NOFILELimit = 4096
	event.NOFILECurrent = 2048
	event.OpenFDs = 42
	event.Counters = &Counters{
		Requests:     10,
		Errors:       2,
		SessionsOpen: 1,
		SessionsLost: 1,
		Dropped:      3,
	}
	event.SessionID = 7
	event.SessionState = "open"
	event.CloseReason = "diagnostic"
	event.SessionRequests = 9
	event.SessionErrors = 1

	line, err := event.MarshalLine()
	require.NoError(t, err)
	require.NotEmpty(t, line)
	assert.NotContains(t, string(line), "\n", "one event must be one JSON line")

	var raw map[string]any
	require.NoError(t, json.Unmarshal(line, &raw))

	documented := []string{
		"ts", "vm_id", "side", "component", "event", "session", "mount",
		"provider", "path", "op", "hook", "phase", "ino", "bytes", "dur_ms",
		"err_kind", "errno_mapped", "err_original", "counters",
		"listener", "nofile_limit", "nofile_cur", "open_fds",
		"session_id", "session_state", "close_reason", "session_requests",
		"session_errors",
	}
	for _, key := range documented {
		assert.Contains(t, raw, key, "documented key %q must be present", key)
	}

	assert.Equal(t, fixed.Format(time.RFC3339), raw["ts"])
	assert.Equal(t, "vm-123", raw["vm_id"])
	assert.Equal(t, SideHost, raw["side"])
	assert.Equal(t, ComponentVFS, raw["component"])
	assert.Equal(t, EventSessionClose, raw["event"])
	assert.Equal(t, "3:5001", raw["session"])
	assert.Equal(t, "/Users/alice/...", raw["path"])
	assert.Equal(t, "read", raw["op"])
	assert.Equal(t, "deny-tmp-writes", raw["hook"])
	assert.Equal(t, "before", raw["phase"])
	assert.Equal(t, float64(42), raw["ino"])
	assert.Equal(t, float64(4096), raw["bytes"])
	assert.Equal(t, 1.5, raw["dur_ms"])
	assert.Equal(t, ErrKindEOF, raw["err_kind"])
	assert.Equal(t, float64(5), raw["errno_mapped"])
	assert.Equal(t, "vsock:3:5001", raw["listener"])
	assert.Equal(t, float64(4096), raw["nofile_limit"])
	assert.Equal(t, float64(2048), raw["nofile_cur"])
	assert.Equal(t, float64(42), raw["open_fds"])
	assert.Equal(t, float64(7), raw["session_id"])
	assert.Equal(t, "open", raw["session_state"])
	assert.Equal(t, "diagnostic", raw["close_reason"])
	assert.Equal(t, float64(9), raw["session_requests"])
	assert.Equal(t, float64(1), raw["session_errors"])

	provider, ok := raw["provider"].(map[string]any)
	require.True(t, ok, "provider must be a JSON object")
	assert.Equal(t, "host_fs", provider["type"])

	counters, ok := raw["counters"].(map[string]any)
	require.True(t, ok, "counters must be a JSON object")
	assert.Equal(t, float64(10), counters["requests"])
	assert.Equal(t, float64(2), counters["errors"])
	assert.Equal(t, float64(1), counters["sessions_open"])
	assert.Equal(t, float64(1), counters["sessions_lost"])
	assert.Equal(t, float64(3), counters["dropped"])
}

func TestEventOmitsOptionalFields(t *testing.T) {
	line, err := Event{TS: "2026-10-27T12:34:56Z"}.MarshalLine()
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(line, &raw))
	assert.Equal(t, map[string]any{"ts": "2026-10-27T12:34:56Z"}, raw)
}

func TestEventEscapesNewlinesInsideMessageFields(t *testing.T) {
	event := Event{TS: "2026-10-27T12:34:56Z", ErrOriginal: "line one\nline two"}

	line, err := event.MarshalLine()
	require.NoError(t, err)
	assert.NotContains(t, string(line), "\n")

	var decoded Event
	require.NoError(t, json.Unmarshal(line, &decoded))
	assert.Equal(t, event.ErrOriginal, decoded.ErrOriginal)
}

func TestEventConstants(t *testing.T) {
	assert.Equal(t, "host", SideHost)
	assert.Equal(t, "guest", SideGuest)
	assert.Equal(t, "vfs", ComponentVFS)
	assert.Equal(t, "exec_relay", ComponentExecRelay)
	assert.Equal(t, "fused", ComponentFused)
	assert.Equal(t, "agent", ComponentAgent)
	assert.Equal(t, "session_open", EventSessionOpen)
	assert.Equal(t, "session_close", EventSessionClose)
	assert.Equal(t, "session_lost", EventSessionLost)
	assert.Equal(t, "op", EventOp)
	assert.Equal(t, "hook_error", EventHookError)
	assert.Equal(t, "accept_error", EventAcceptError)
	assert.Equal(t, "state", EventState)
	assert.Equal(t, "read_header", ReasonReadHeader)
	assert.Equal(t, "read_body", ReasonReadBody)
	assert.Equal(t, "cbor_decode", ReasonCBORDecode)
	assert.Equal(t, "marshal", ReasonMarshal)
	assert.Equal(t, "write", ReasonWrite)
	assert.Equal(t, "session_dump", ReasonSessionDump)
	assert.Equal(t, "session_dump_no_vm", ReasonSessionDumpNoVM)
	assert.Equal(t, "session_dump_unsupported", ReasonSessionDumpUnsupported)
}
