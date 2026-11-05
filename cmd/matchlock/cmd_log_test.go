package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/pkg/state"
)

const logTestVMID = "vm-log"

// logTestBuffer is a mutex-guarded buffer: follow tests read it from a polling
// goroutine while executeLog writes to it.
type logTestBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logTestBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logTestBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newLogFixture registers a VM in an isolated state directory and returns the
// manager plus the VM id. Console and event files are written by the caller.
func newLogFixture(t *testing.T) (*state.Manager, string) {
	t.Helper()

	mgr := state.NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.Register(logTestVMID, map[string]string{"image": "alpine:latest"}))
	require.NoError(t, os.MkdirAll(filepath.Join(mgr.Dir(logTestVMID), "logs"), 0o755))
	return mgr, logTestVMID
}

// newLogFixtureWithBackend is newLogFixture plus a persisted backend, which is
// what decides whether the console is vm.log or QEMU's <id>-serial.log.
func newLogFixtureWithBackend(t *testing.T, backend string) (*state.Manager, string) {
	t.Helper()

	mgr := state.NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.RegisterWithBackend(logTestVMID, map[string]string{"image": "alpine:latest"}, backend))
	require.NoError(t, os.MkdirAll(filepath.Join(mgr.Dir(logTestVMID), "logs"), 0o755))
	return mgr, logTestVMID
}

func qemuSerialLogPath(mgr *state.Manager, vmID string) string {
	return filepath.Join(mgr.Dir(vmID), "logs", vmID+"-serial.log")
}

func writeLogFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func runLogFixture(t *testing.T, mgr *state.Manager, vmID string, source logSource, follow bool) (string, error) {
	t.Helper()

	var out logTestBuffer
	err := executeLog(context.Background(), logRunOptions{
		manager: mgr,
		follow:  follow,
		source:  source,
		stdout:  &out,
	}, vmID)
	return out.String(), err
}

func TestLogSourceFlagDefaultsToConsole(t *testing.T) {
	t.Parallel()

	cmd := newLogCmd()
	flag := cmd.Flags().Lookup(logSourceFlag)
	require.NotNil(t, flag, "--source must be registered")
	assert.Equal(t, string(logSourceConsole), flag.DefValue)

	source, err := parseLogSource(flag.DefValue)
	require.NoError(t, err)
	assert.Equal(t, logSourceConsole, source)
}

func TestParseLogSourceAcceptsDocumentedValues(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"", "console", "events", "all", " EVENTS "} {
		source, err := parseLogSource(raw)
		require.NoError(t, err, "source %q", raw)
		assert.Contains(t, logSourceValues, string(source))
	}

	events, err := parseLogSource("events")
	require.NoError(t, err)
	assert.Equal(t, logSourceEvents, events)

	all, err := parseLogSource("all")
	require.NoError(t, err)
	assert.Equal(t, logSourceAll, all)
}

func TestParseLogSourceRejectsUnknownValueNamingValidSources(t *testing.T) {
	t.Parallel()

	source, err := parseLogSource("syslog")
	require.Error(t, err)
	assert.Empty(t, string(source))
	assert.ErrorIs(t, err, ErrInvalidLogSource)
	for _, valid := range logSourceValues {
		assert.Contains(t, err.Error(), valid)
	}
}

func TestLogCommandRejectsInvalidSource(t *testing.T) {
	t.Parallel()

	cmd := newLogCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"any-vm", "--source=bogus"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidLogSource)
	assert.Contains(t, err.Error(), "console, events, all")
}

func TestLogSourceConsoleIsByteIdentical(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	console := "boot line without timestamp\n[    1.234] kernel message\n{\"ts\":\"2026-10-28T00:00:05Z\",\"event\":\"state\"}\n"
	writeLogFixtureFile(t, mgr.LogPath(vmID), console)

	for _, source := range []logSource{logSourceConsole, ""} {
		out, err := runLogFixture(t, mgr, vmID, source, false)
		require.NoError(t, err)
		assert.Equal(t, console, out, "source %q must not alter console output", source)
	}
}

// TestLogSourceConsoleReadsQEMUSerialLog is the CLI regression for the reported
// defect: on QEMU the guest console is <id>-serial.log while logs/vm.log holds
// only the -D debug log, so --source=console must print the serial file and
// --source=all must merge it, not the empty debug log.
func TestLogSourceConsoleReadsQEMUSerialLog(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixtureWithBackend(t, "qemu")
	console := "Linux version 6.19.8\n[    0.000000] Command line: ...\n"
	writeLogFixtureFile(t, qemuSerialLogPath(mgr, vmID), console)
	writeLogFixtureFile(t, mgr.LogPath(vmID), "qemu debug output only\n")
	writeLogFixtureFile(t, mgr.EventsPath(vmID), "{\"ts\":\"2026-10-28T00:00:01Z\",\"event\":\"session_lost\"}\n")

	consoleOut, err := runLogFixture(t, mgr, vmID, logSourceConsole, false)
	require.NoError(t, err)
	assert.Equal(t, console, consoleOut, "--source=console must print the QEMU guest console")

	allOut, err := runLogFixture(t, mgr, vmID, logSourceAll, false)
	require.NoError(t, err)
	assert.Contains(t, allOut, "Linux version", "--source=all must include the QEMU guest console")
	assert.NotContains(t, allOut, "qemu debug output only", "--source=all must not print QEMU's -D debug log")
}

// TestLogSourceLegacyRowStillReadsVMLog keeps the additive fallback pinned: a VM
// recorded before backends were persisted must keep printing logs/vm.log.
func TestLogSourceLegacyRowStillReadsVMLog(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	console := "legacy boot line\n"
	writeLogFixtureFile(t, mgr.LogPath(vmID), console)

	out, err := runLogFixture(t, mgr, vmID, logSourceConsole, false)
	require.NoError(t, err)
	assert.Equal(t, console, out)
}

func TestLogSourceEventsPrintsRecords(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	events := "{\"ts\":\"2026-10-28T00:00:01Z\",\"event\":\"session_open\",\"session\":\"3:42\"}\n" +
		"{\"ts\":\"2026-10-28T00:00:02Z\",\"event\":\"session_close\",\"reason\":\"read_header\"}\n"
	writeLogFixtureFile(t, mgr.EventsPath(vmID), events)
	writeLogFixtureFile(t, mgr.LogPath(vmID), "console line\n")

	out, err := runLogFixture(t, mgr, vmID, logSourceEvents, false)
	require.NoError(t, err)
	assert.Equal(t, events, out)
}

func TestLogSourceEventsIncludesRotatedGeneration(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	rotated := "{\"ts\":\"2026-10-28T00:00:01Z\",\"event\":\"session_open\"}\n"
	current := "{\"ts\":\"2026-10-28T00:00:09Z\",\"event\":\"op\"}\n"
	writeLogFixtureFile(t, mgr.EventsPath(vmID)+".1", rotated)
	writeLogFixtureFile(t, mgr.EventsPath(vmID), current)

	out, err := runLogFixture(t, mgr, vmID, logSourceEvents, false)
	require.NoError(t, err)
	assert.Equal(t, rotated+current, out)
}

func TestLogSourceAllMergesConsoleAndEventsByTimestamp(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	console := "untimestamped boot line\n" +
		"2026-10-28T00:00:04Z console-after-events\n"
	events := "{\"ts\":\"2026-10-28T00:00:02Z\",\"event\":\"session_open\"}\n" +
		"{\"ts\":\"2026-10-28T00:00:06Z\",\"event\":\"session_close\"}\n"
	writeLogFixtureFile(t, mgr.LogPath(vmID), console)
	writeLogFixtureFile(t, mgr.EventsPath(vmID), events)

	out, err := runLogFixture(t, mgr, vmID, logSourceAll, false)
	require.NoError(t, err)

	ordered := []string{
		"untimestamped boot line",
		"\"event\":\"session_open\"",
		"console-after-events",
		"\"event\":\"session_close\"",
	}
	last := -1
	for _, needle := range ordered {
		idx := strings.Index(out, needle)
		require.GreaterOrEqual(t, idx, 0, "merged output must contain %q: %q", needle, out)
		require.Greater(t, idx, last, "merged output must be timestamp-ordered around %q: %q", needle, out)
		last = idx
	}
}

func TestLogSourceAllKeepsStableOrderForEqualTimestampsAndUnparseableLines(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	console := "2026-10-28T00:00:03Z console-one\n" +
		"no timestamp after a parsed line\n" +
		"2026-10-28T00:00:03Z console-two\n"
	events := "{\"ts\":\"2026-10-28T00:00:03Z\",\"event\":\"op\",\"n\":1}\n" +
		"{\"ts\":\"2026-10-28T00:00:03Z\",\"event\":\"op\",\"n\":2}\n"
	writeLogFixtureFile(t, mgr.LogPath(vmID), console)
	writeLogFixtureFile(t, mgr.EventsPath(vmID), events)

	out, err := runLogFixture(t, mgr, vmID, logSourceAll, false)
	require.NoError(t, err)

	ordered := []string{
		"console-one",
		"no timestamp after a parsed line",
		"console-two",
		"\"n\":1",
		"\"n\":2",
	}
	last := -1
	for _, needle := range ordered {
		idx := strings.Index(out, needle)
		require.GreaterOrEqual(t, idx, 0, "merged output must contain %q: %q", needle, out)
		require.Greater(t, idx, last, "stable order violated around %q: %q", needle, out)
		last = idx
	}
}

func TestLogSourceMissingEventsFileIsNotAnError(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	console := "console only\n"
	writeLogFixtureFile(t, mgr.LogPath(vmID), console)

	eventsOut, err := runLogFixture(t, mgr, vmID, logSourceEvents, false)
	require.NoError(t, err)
	assert.Empty(t, eventsOut)

	allOut, err := runLogFixture(t, mgr, vmID, logSourceAll, false)
	require.NoError(t, err)
	assert.Equal(t, console, allOut)

	consoleOut, err := runLogFixture(t, mgr, vmID, logSourceConsole, false)
	require.NoError(t, err)
	assert.Equal(t, console, consoleOut)
}

func TestLogSourceAllFollowStreamsBothSourcesAndCancels(t *testing.T) {
	t.Parallel()

	mgr, vmID := newLogFixture(t)
	writeLogFixtureFile(t, mgr.LogPath(vmID), "existing console\n")
	writeLogFixtureFile(t, mgr.EventsPath(vmID), "{\"ts\":\"2026-10-28T00:00:01Z\",\"event\":\"session_open\"}\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out logTestBuffer
	done := make(chan error, 1)
	go func() {
		done <- executeLog(ctx, logRunOptions{
			manager: mgr,
			follow:  true,
			source:  logSourceAll,
			stdout:  &out,
		}, vmID)
	}()

	require.Eventually(t, func() bool {
		text := out.String()
		return strings.Contains(text, "existing console") && strings.Contains(text, "session_open")
	}, 2*time.Second, 10*time.Millisecond, "initial content of both sources must be streamed")

	f, err := os.OpenFile(mgr.EventsPath(vmID), os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString("{\"ts\":\"2026-10-28T00:00:07Z\",\"event\":\"session_close\"}\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Eventually(t, func() bool {
		return strings.Contains(out.String(), "session_close")
	}, 2*time.Second, 10*time.Millisecond, "appended events must be streamed")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err, "a cancelled follow must not be reported as a failure")
	case <-time.After(3 * time.Second):
		t.Fatal("executeLog did not return after cancellation")
	}
}

func TestLogSourceUnknownVM(t *testing.T) {
	t.Parallel()

	mgr, _ := newLogFixture(t)
	_, err := runLogFixture(t, mgr, "missing-vm", logSourceEvents, false)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrVMNotFound)
}

func TestLineTimestampParsesDocumentedForms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		line  string
		ok    bool
		year  int
		nano  int
		month time.Month
	}{
		{name: "event json ts", line: "{\"ts\":\"2026-10-28T00:00:01Z\",\"event\":\"op\"}\n", ok: true, year: 2026, month: time.October},
		{name: "slog json time", line: "{\"time\":\"2026-10-28T00:00:02Z\",\"msg\":\"x\"}\n", ok: true, year: 2026, month: time.October},
		{name: "slog text prefix", line: "time=2026-10-28T00:00:03Z level=INFO msg=x\n", ok: true, year: 2026, month: time.October},
		{name: "console rfc3339", line: "2026-10-28T00:00:04Z console\n", ok: true, year: 2026, month: time.October},
		{name: "console space separated", line: "2026-10-28 00:00:05 console\n", ok: true, year: 2026, month: time.October},
		{name: "kernel monotonic only", line: "[    0.123456] Linux version\n", ok: false},
		{name: "plain text", line: "boot line\n", ok: false},
		{name: "broken event json", line: "{\"ts\":\"not-a-time\"}\n", ok: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, ok := lineTimestamp(tc.line)
			require.Equal(t, tc.ok, ok)
			if !tc.ok {
				return
			}
			assert.Equal(t, tc.year, ts.Year())
			assert.Equal(t, tc.month, ts.Month())
			assert.Equal(t, 28, ts.Day())
			assert.Equal(t, time.UTC, ts.Location())
			assert.Equal(t, tc.nano, ts.Nanosecond())
		})
	}
}
