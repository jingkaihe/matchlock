package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// recordedHookEvent is the subset of the shared observe.Event schema the hook
// tests assert on.
type recordedHookEvent struct {
	TS          string  `json:"ts"`
	Side        string  `json:"side"`
	Component   string  `json:"component"`
	Event       string  `json:"event"`
	Hook        string  `json:"hook"`
	Phase       string  `json:"phase"`
	Op          string  `json:"op"`
	Path        string  `json:"path"`
	DurMS       float64 `json:"dur_ms"`
	ErrKind     string  `json:"err_kind"`
	ErrOriginal string  `json:"err_original"`
}

type hookEventFixture struct {
	hooks *HookEngine
	sink  *observe.Sink
	path  string
}

func newHookEventFixture(t *testing.T) *hookEventFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	hooks := NewHookEngine(nil)
	hooks.SetEventSink(sink)
	return &hookEventFixture{hooks: hooks, sink: sink, path: path}
}

// records flushes the hook worker and the sink, then returns every emitted
// record.
func (f *hookEventFixture) records(t *testing.T) []recordedHookEvent {
	t.Helper()
	f.hooks.Close()
	require.NoError(t, f.sink.Close())
	raw, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)

	var records []recordedHookEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec recordedHookEvent
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "record line %q", line)
		records = append(records, rec)
	}
	return records
}

func TestHookEngineBlockEmitsSingleHookErrorRecord(t *testing.T) {
	fixture := newHookEventFixture(t)
	fixture.hooks.hooks = compileHooksFromRules([]HookRule{
		{
			Name:        "deny-tmp-writes",
			Phase:       HookPhaseBefore,
			Ops:         []HookOp{HookOpCreate},
			PathPattern: "/blocked.txt",
			Action:      HookActionBlock,
		},
	})
	provider := NewInterceptProvider(NewMemoryProvider(), fixture.hooks)

	_, err := provider.Create("/blocked.txt", 0o644)
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrPermission, "a block must keep returning the same error")

	records := fixture.records(t)
	require.Len(t, records, 1, "exactly one hook_error record per failing hook")

	record := records[0]
	assert.Equal(t, observe.EventHookError, record.Event)
	assert.Equal(t, observe.SideHost, record.Side)
	assert.Equal(t, observe.ComponentVFS, record.Component)
	assert.Equal(t, "deny-tmp-writes", record.Hook)
	assert.Equal(t, string(HookPhaseBefore), record.Phase)
	assert.Equal(t, string(HookOpCreate), record.Op)
	assert.Equal(t, "/blocked.txt", record.Path)
	assert.Equal(t, observe.ErrKindOther, record.ErrKind)
	assert.Contains(t, record.ErrOriginal, "operation not permitted")
	assert.GreaterOrEqual(t, record.DurMS, 0.0)
}

func TestHookEngineAllowsOperationWithNoErrorRecord(t *testing.T) {
	fixture := newHookEventFixture(t)
	fixture.hooks.hooks = compileHooksFromRules([]HookRule{
		{
			Name:        "allow-all",
			Phase:       HookPhaseBefore,
			Ops:         []HookOp{HookOpCreate},
			PathPattern: "/*",
			Action:      HookActionBlock,
			ActionFunc: func(ctx context.Context, req HookRequest) HookAction {
				return HookActionAllow
			},
		},
	})
	provider := NewInterceptProvider(NewMemoryProvider(), fixture.hooks)

	h, err := provider.Create("/allowed.txt", 0o644)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	assert.Empty(t, fixture.records(t), "a successful hook must not emit hook_error")
}

func TestHookEngineAfterObservedErrorEmitsHookErrorRecord(t *testing.T) {
	fixture := newHookEventFixture(t)
	fixture.hooks.hooks = normalizeHooks([]Hook{
		{
			Name:    "audit-stat",
			Phase:   HookPhaseAfter,
			Matcher: OpPathMatcher{Ops: []HookOp{HookOpStat}},
			After: AfterHookFunc(func(ctx context.Context, req HookRequest, result HookResult) {
			}),
		},
	})
	provider := NewInterceptProvider(NewMemoryProvider(), fixture.hooks)

	_, err := provider.Stat("/missing.txt")
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist, "the operation result must be unchanged")

	records := fixture.records(t)
	require.Len(t, records, 1)
	assert.Equal(t, "audit-stat", records[0].Hook)
	assert.Equal(t, string(HookPhaseAfter), records[0].Phase)
	assert.Equal(t, string(HookOpStat), records[0].Op)
	assert.Equal(t, "/missing.txt", records[0].Path)
	assert.Equal(t, observe.ErrKindOther, records[0].ErrKind)
}

func TestHookEngineNilSinkKeepsBehaviour(t *testing.T) {
	hooks := NewHookEngine([]HookRule{
		{
			Name:        "block-all",
			Phase:       HookPhaseBefore,
			Ops:         []HookOp{HookOpCreate},
			PathPattern: "/*",
			Action:      HookActionBlock,
		},
	})
	t.Cleanup(hooks.Close)
	provider := NewInterceptProvider(NewMemoryProvider(), hooks)

	_, err := provider.Create("/blocked.txt", 0o644)
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrPermission)
}

func TestHookEngineRecordUsesRedactedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	hooks := NewHookEngine([]HookRule{
		{
			Name:        "block-deep",
			Phase:       HookPhaseBefore,
			Ops:         []HookOp{HookOpMkdir},
			PathPattern: "",
			Action:      HookActionBlock,
		},
	})
	hooks.SetEventSink(sink)

	provider := NewInterceptProvider(NewMemoryProvider(), hooks)
	err := provider.Mkdir("/a/b/c/d", 0o755)
	require.Error(t, err)

	hooks.Close()
	require.NoError(t, sink.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	var rec recordedHookEvent
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec))
	assert.Equal(t, "/a/b/...", rec.Path, "hook records must not carry the full path by default")
	assert.NotContains(t, rec.Path, "c/d")
}
