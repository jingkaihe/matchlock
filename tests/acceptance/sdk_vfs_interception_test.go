//go:build acceptance

package acceptance

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jingkaihe/matchlock/pkg/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVFSInterceptionBlockCreate(t *testing.T) {
	t.Parallel()

	client := launchWithBuilder(t,
		sdk.New("alpine:latest").WithWorkspace("/workspace").MountMemory("/workspace").WithVFSInterception(&sdk.VFSInterceptionConfig{
			Rules: []sdk.VFSHookRule{
				{
					Phase:  sdk.VFSHookPhaseBefore,
					Ops:    []sdk.VFSHookOp{sdk.VFSHookOpCreate},
					Path:   "/workspace/blocked.txt",
					Action: sdk.VFSHookActionBlock,
				},
			},
		}),
	)

	err := client.WriteFile(context.Background(), "/workspace/blocked.txt", []byte("blocked"))
	require.Error(t, err, "blocked path should fail")

	err = client.WriteFile(context.Background(), "/workspace/ok.txt", []byte("ok"))
	require.NoError(t, err, "unmatched path should succeed")
}

func TestVFSInterceptionMutateWrite(t *testing.T) {
	t.Parallel()

	client := launchWithBuilder(t,
		sdk.New("alpine:latest").WithWorkspace("/workspace").MountMemory("/workspace").WithVFSInterception(&sdk.VFSInterceptionConfig{
			Rules: []sdk.VFSHookRule{
				{
					Phase: sdk.VFSHookPhaseBefore,
					Ops:   []sdk.VFSHookOp{sdk.VFSHookOpWrite},
					Path:  "/workspace/mutate.txt",
					MutateHook: func(ctx context.Context, req sdk.VFSMutateRequest) ([]byte, error) {
						return []byte("mutated-by-hook"), nil
					},
				},
			},
		}),
	)

	err := client.WriteFile(context.Background(), "/workspace/mutate.txt", []byte("original"))
	require.NoError(t, err, "WriteFile")

	got, err := client.ReadFile(context.Background(), "/workspace/mutate.txt")
	require.NoError(t, err, "ReadFile")
	assert.Equal(t, []byte("mutated-by-hook"), got)
}

func TestVFSInterceptionDangerousHookAllowsReentry(t *testing.T) {
	t.Parallel()

	client := launchWithBuilder(t,
		sdk.New("alpine:latest").WithWorkspace("/workspace").MountMemory("/workspace").WithVFSInterception(&sdk.VFSInterceptionConfig{
			Rules: []sdk.VFSHookRule{
				{
					Phase:     sdk.VFSHookPhaseAfter,
					Ops:       []sdk.VFSHookOp{sdk.VFSHookOpWrite},
					Path:      "/workspace/*",
					TimeoutMS: 2000,
					DangerousHook: func(ctx context.Context, hookClient *sdk.Client, _ sdk.VFSHookEvent) error {
						_, err := hookClient.Exec(ctx, "echo 1 >> /tmp/hook_runs; if [ ! -f /workspace/hook.log ]; then echo hook > /workspace/hook.log; fi")
						return err
					},
				},
			},
		}),
	)

	_, err := client.Exec(context.Background(), "rm -f /tmp/hook_runs /workspace/hook.log /workspace/trigger.txt")
	require.NoError(t, err, "cleanup")

	err = client.WriteFile(context.Background(), "/workspace/trigger.txt", []byte("trigger"))
	require.NoError(t, err, "WriteFile trigger")

	runs := waitForHookRuns(t, client, 2, 5*time.Second)
	assert.GreaterOrEqual(t, runs, 2, "dangerous hook should re-enter at least once")

	// The command writes /workspace/hook.log only once, so re-entry should be bounded.
	time.Sleep(300 * time.Millisecond)
	finalRuns := currentHookRuns(t, client)
	assert.GreaterOrEqual(t, finalRuns, 2, "dangerous hook re-entry should be visible")
	assert.LessOrEqual(t, finalRuns, 4, "re-entry should stay bounded by command logic")

	hookLog, err := client.ReadFile(context.Background(), "/workspace/hook.log")
	require.NoError(t, err, "hook log should be created")
	assert.Contains(t, string(hookLog), "hook")
}

func TestVFSInterceptionAfterCallbackSuppressesRecursion(t *testing.T) {
	t.Parallel()

	var hookRuns atomic.Int32
	var hookState struct {
		sync.Mutex
		err      error
		duration time.Duration
	}
	recordHook := func(err error, duration time.Duration) {
		hookState.Lock()
		hookState.err = err
		hookState.duration = duration
		hookState.Unlock()
	}
	snapshotHook := func() (error, time.Duration) {
		hookState.Lock()
		defer hookState.Unlock()
		return hookState.err, hookState.duration
	}

	var clientRef *sdk.Client

	client := launchWithBuilder(t,
		sdk.New("alpine:latest").WithWorkspace("/workspace").MountMemory("/workspace").WithVFSInterception(&sdk.VFSInterceptionConfig{
			Rules: []sdk.VFSHookRule{
				{
					Name:      "callback-after-write",
					Phase:     sdk.VFSHookPhaseAfter,
					Ops:       []sdk.VFSHookOp{sdk.VFSHookOpWrite},
					Path:      "/workspace/*",
					TimeoutMS: 2000,
					Hook: func(ctx context.Context, _ sdk.VFSHookEvent) error {
						hookRuns.Add(1)
						start := time.Now()
						var err error
						if clientRef != nil {
							_, err = clientRef.Exec(ctx, "echo callback > /workspace/callback.log")
						}
						recordHook(err, time.Since(start))
						return err
					},
				},
			},
		}),
	)
	clientRef = client

	_, err := client.Exec(context.Background(), "rm -f /workspace/callback.log /workspace/trigger.txt")
	require.NoError(t, err, "cleanup")

	err = client.WriteFile(context.Background(), "/workspace/trigger.txt", []byte("trigger"))
	require.NoError(t, err, "write trigger")

	// The after-write hook runs asynchronously and performs a nested guest
	// exec, so the file appears long after WriteFile returns (~1.5s measured
	// under QEMU/TCG). Poll for the file instead of assuming a fixed delay; a
	// fixed 300ms sleep reads ENOENT and misreports it as a hook failure.
	const callbackTimeout = 15 * time.Second
	deadline := time.Now().Add(callbackTimeout)
	var lastReadErr error
	var data []byte
	for {
		data, lastReadErr = client.ReadFile(context.Background(), "/workspace/callback.log")
		if lastReadErr == nil && strings.Contains(string(data), "callback") {
			break
		}
		if time.Now().After(deadline) {
			hookErr, hookDuration := snapshotHook()
			require.Failf(t, "callback log should exist",
				"waited %s for /workspace/callback.log: last read error=%v, hook runs=%d, hook error=%v, hook elapsed=%s",
				callbackTimeout, lastReadErr, hookRuns.Load(), hookErr, hookDuration)
		}
		time.Sleep(100 * time.Millisecond)
	}

	hookErr, hookDuration := snapshotHook()
	assert.Equal(t, int32(1), hookRuns.Load(),
		"recursive callback events should be suppressed (hook error=%v, hook elapsed=%s)", hookErr, hookDuration)
	assert.Contains(t, string(data), "callback")
}

func waitForHookRuns(t *testing.T, client *sdk.Client, min int, timeout time.Duration) int {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		n := currentHookRuns(t, client)
		if n >= min {
			return n
		}
		if time.Now().After(deadline) {
			require.Failf(t, "wait for hook runs", "timed out waiting for at least %d runs (got %d)", min, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func currentHookRuns(t *testing.T, client *sdk.Client) int {
	t.Helper()

	res, err := client.Exec(context.Background(), "if [ -f /tmp/hook_runs ]; then wc -l < /tmp/hook_runs; else echo 0; fi")
	require.NoError(t, err, "read hook runs")

	n, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	require.NoError(t, err, "parse hook run count from %q", res.Stdout)
	return n
}
