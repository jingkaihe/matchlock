package state

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockedBuffer is a bytes.Buffer whose Write and String are mutex-guarded: the
// race detector flagged the snapshot read performed by require.Eventually's
// goroutine against CopyLogFile's concurrent write. The lock exists so this
// test's own polling is race-clean; no product code changes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestReadLogFileMissingReturnsEmpty(t *testing.T) {
	t.Parallel()

	data, err := ReadLogFile(filepath.Join(t.TempDir(), "missing.log"))
	require.NoError(t, err)
	assert.Nil(t, data)
}

func TestCopyLogFileFollow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "vm.log")
	require.NoError(t, os.WriteFile(path, []byte("first\n"), 0644))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out lockedBuffer
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- CopyLogFile(ctx, path, &out, true)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("CopyLogFile did not return after cancellation")
		}
	})

	require.Eventually(t, func() bool {
		return out.String() == "first\n"
	}, 2*time.Second, 20*time.Millisecond)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0644)
	require.NoError(t, err)
	_, err = f.WriteString("second\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Eventually(t, func() bool {
		return out.String() == "first\nsecond\n"
	}, 2*time.Second, 20*time.Millisecond)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestCopyEventsFileReadsRotatedGenerationFirst(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	require.NoError(t, os.WriteFile(path+".1", []byte("rotated-1\nrotated-2\n"), 0644))
	require.NoError(t, os.WriteFile(path, []byte("current-1\n"), 0644))

	var out bytes.Buffer
	require.NoError(t, CopyEventsFile(context.Background(), path, &out, false))
	assert.Equal(t, "rotated-1\nrotated-2\ncurrent-1\n", out.String())
}

func TestCopyEventsFileMissingIsNotAnError(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	require.NoError(t, CopyEventsFile(context.Background(),
		filepath.Join(t.TempDir(), "missing", "events.jsonl"), &out, false))
	assert.Empty(t, out.String())
}

func TestCopyEventsFileFollow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("first\n"), 0644))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- CopyEventsFile(ctx, path, &out, true)
	}()

	require.Eventually(t, func() bool { return out.String() == "first\n" }, time.Second, 10*time.Millisecond)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	require.NoError(t, err)
	_, err = f.WriteString("second\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Eventually(t, func() bool { return out.String() == "first\nsecond\n" }, time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("CopyEventsFile did not return after cancellation")
	}
}

func TestManagerEventsPath(t *testing.T) {
	t.Parallel()

	mgr := NewManagerWithDir(t.TempDir())
	assert.Equal(t, filepath.Join(mgr.Dir("vm-1"), "logs", "events.jsonl"), mgr.EventsPath("vm-1"))
}
