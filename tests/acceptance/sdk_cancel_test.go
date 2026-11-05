//go:build acceptance

package acceptance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelGuestPathSeq makes the marker/log paths unique per test. The guest
// filesystem is per-VM, but a unique name keeps concurrent runs from confusing
// one test's evidence with another's.
var cancelGuestPathSeq atomic.Int64

func cancelGuestPath(name string) string {
	return fmt.Sprintf("/tmp/matchlock-cancel-%s-%d", name, cancelGuestPathSeq.Add(1))
}

func TestExecCancelKillsProcess(t *testing.T) {
	t.Parallel()
	client := launchAlpine(t)

	// Start a long-running sleep, then cancel it after 1s.
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	start := time.Now()
	_, err := client.Exec(ctx, "sleep 60")
	elapsed := time.Since(start)

	require.Error(t, err, "expected error from cancelled exec")
	require.True(t, errors.Is(err, context.DeadlineExceeded), "expected DeadlineExceeded, got: %v", err)
	assert.Less(t, elapsed, 5*time.Second, "cancel took too long")
}

func TestExecStreamCancelKillsProcess(t *testing.T) {
	t.Parallel()
	client := launchAlpine(t)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	var stdout strings.Builder
	var stderr strings.Builder
	start := time.Now()
	_, err := client.ExecStream(ctx, "sleep 60", &stdout, &stderr)
	elapsed := time.Since(start)

	require.Error(t, err, "expected error from cancelled exec_stream")
	require.True(t, errors.Is(err, context.DeadlineExceeded), "expected DeadlineExceeded, got: %v", err)
	assert.Less(t, elapsed, 5*time.Second, "cancel took too long")
}

func TestExecCancelProcessActuallyDies(t *testing.T) {
	t.Parallel()
	client := launchAlpine(t)

	// The script records that it started before it sleeps. Asserting only on
	// the marker is ambiguous: a missing marker is equally consistent with the
	// guest never starting the script (a too-early cancel, common under
	// QEMU/TCG) and with the script running but surviving the cancel. The log
	// lets the test cancel only after the guest has demonstrably reached the
	// point under test, so a missing marker really means the process was not
	// killed.
	marker := cancelGuestPath("marker")
	logPath := cancelGuestPath("log")
	script := fmt.Sprintf(
		`sh -c 'touch %s && echo started >> %s && echo touching >> %s && sleep 60 && echo still-alive >> %s && rm %s'`,
		marker, logPath, logPath, logPath, marker,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := client.Exec(ctx, script)
		done <- err
	}()

	// Poll with a separate exec until the script has created the marker and
	// reached the sleep. Only then is a cancel meaningful.
	require.Eventually(t, func() bool {
		pollCtx, pollCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer pollCancel()
		result, err := client.Exec(pollCtx, "cat "+logPath)
		if err != nil {
			return false
		}
		return strings.Contains(result.Stdout, "touching")
	}, 30*time.Second, 100*time.Millisecond, "cancelled script never started before the cancel")

	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, "cancelled exec should return context.Canceled")
	case <-time.After(30 * time.Second):
		require.FailNow(t, "cancelled exec did not return", "Exec did not observe the cancellation within 30s")
	}

	// Wait for the process group SIGTERM to propagate and kill the sleep child.
	time.Sleep(2 * time.Second)

	// The marker file should still exist (sleep was killed before rm ran).
	result, err := client.Exec(context.Background(), "test -f "+marker+" && echo exists")
	require.NoError(t, err, "check marker")
	assert.Equal(t, "exists", strings.TrimSpace(result.Stdout), "marker file missing - cancelled process was not killed")

	// The sleep process should no longer be running.
	// Use pgrep with -x for exact match on "sleep" to avoid matching the
	// sh -c wrapper that contains "sleep" in its command line.
	result, err = client.Exec(context.Background(), "pgrep -x sleep || echo gone")
	require.NoError(t, err, "check process")
	assert.Equal(t, "gone", strings.TrimSpace(result.Stdout), "sleep process still running after cancel: %s", result.Stdout)
}

func TestExecCancelGracefulShutdown(t *testing.T) {
	t.Parallel()
	client := launchAlpine(t)

	// Prove the guest agent sends SIGTERM before SIGKILL by observing timing.
	// A process that handles SIGTERM exits immediately; one that only dies to
	// SIGKILL takes >=5s (the cancelGracePeriod). We cancel once the guest has
	// started the command and check how long the process takes to die.
	//
	// The extra commands before "sleep 60" both record guest-side evidence that
	// the command really started (otherwise "pgrep -x sleep" could report
	// "gone" vacuously) and prevent busybox exec optimization so sh stays as
	// PID 1 and sleep is a child process. The process-group SIGTERM kills sleep
	// (not PID 1, so no signal protection). If only SIGKILL were sent, sleep
	// would survive until the 5s grace period.
	marker := cancelGuestPath("graceful-marker")
	logPath := cancelGuestPath("graceful-log")
	script := fmt.Sprintf(
		`echo started >> %s && touch %s && echo touching >> %s && true; sleep 60`,
		logPath, marker, logPath,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := client.Exec(ctx, script)
		done <- err
	}()

	require.Eventually(t, func() bool {
		pollCtx, pollCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer pollCancel()
		result, err := client.Exec(pollCtx, "cat "+logPath)
		if err != nil {
			return false
		}
		return strings.Contains(result.Stdout, "touching")
	}, 30*time.Second, 100*time.Millisecond, "graceful-shutdown script never started before the cancel")

	cancel()

	// Check quickly - if SIGTERM worked, sleep dies within ~1s of cancel.
	// If only SIGKILL, it would take 5+ seconds.
	time.Sleep(1 * time.Second)

	result, err := client.Exec(context.Background(), "pgrep -x sleep || echo gone")
	require.NoError(t, err, "check process")
	assert.Equal(t, "gone", strings.TrimSpace(result.Stdout), "sleep still running 1s after cancel - SIGTERM may not be reaching child processes: %s", result.Stdout)

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, "cancelled exec should return context.Canceled")
	case <-time.After(30 * time.Second):
		require.FailNow(t, "cancelled exec did not return", "Exec did not observe the cancellation within 30s")
	}
}

func TestExecManualCancelViaContext(t *testing.T) {
	t.Parallel()
	client := launchAlpine(t)

	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := client.Exec(ctx, "sleep 60")
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, 5*time.Second, "cancel took too long")
}
