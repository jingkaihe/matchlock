package state

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "modernc.org/sqlite"
)

// TestConsoleLogPathResolvesPersistedBackend pins the console resolution for
// every backend shape: Firecracker keeps logs/vm.log, QEMU's guest console is
// <id>-serial.log, and a legacy row (empty backend) or an unknown value falls
// back to logs/vm.log.
func TestConsoleLogPathResolvesPersistedBackend(t *testing.T) {
	t.Parallel()

	const id = "vm-console"
	cases := []struct {
		name    string
		backend string
		want    string
	}{
		{name: "firecracker", backend: "firecracker", want: filepath.Join("logs", "vm.log")},
		{name: "qemu", backend: "qemu", want: filepath.Join("logs", id+"-serial.log")},
		{name: "legacy empty", backend: "", want: filepath.Join("logs", "vm.log")},
		{name: "unknown", backend: "bogus", want: filepath.Join("logs", "vm.log")},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := NewManagerWithDir(t.TempDir())
			require.NoError(t, mgr.RegisterWithBackend(id, map[string]string{"image": "alpine:latest"}, tc.backend))
			assert.Equal(t, filepath.Join(mgr.Dir(id), tc.want), mgr.ConsoleLogPath(id))
		})
	}
}

// TestConsoleLogPathQEMUStoppedVM proves console resolution does not depend on
// the VM still running or on the current MATCHLOCK_BACKEND: the persisted
// backend answers for a stopped row, and changing the environment afterwards
// cannot redirect the reader.
func TestConsoleLogPathQEMUStoppedVM(t *testing.T) {
	const id = "vm-console-stopped"
	mgr := NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.RegisterWithBackend(id, map[string]string{"image": "alpine:latest"}, "qemu"))
	require.NoError(t, mgr.Unregister(id))

	t.Setenv("MATCHLOCK_BACKEND", "firecracker")
	assert.Equal(t, filepath.Join(mgr.Dir(id), "logs", id+"-serial.log"), mgr.ConsoleLogPath(id))
}

// TestConsoleLogPathFirecrackerIgnoresQEMUEnvironment is the opposite direction
// of the previous test: a Firecracker row must not be redirected just because
// the current environment asks for QEMU.
func TestConsoleLogPathFirecrackerIgnoresQEMUEnvironment(t *testing.T) {
	const id = "vm-console-fc-env"
	mgr := NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.RegisterWithBackend(id, map[string]string{"image": "alpine:latest"}, "firecracker"))

	t.Setenv("MATCHLOCK_BACKEND", "qemu")
	assert.Equal(t, mgr.LogPath(id), mgr.ConsoleLogPath(id))
}

// TestRegisterDoesNotClobberRecordedBackend covers the upsert path: a later
// backend-less Register (the legacy API) must not erase the QEMU label that
// already decides how the console is read.
func TestRegisterDoesNotClobberRecordedBackend(t *testing.T) {
	t.Parallel()

	const id = "vm-console-upsert"
	mgr := NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.RegisterWithBackend(id, map[string]string{"image": "alpine:latest"}, "qemu"))
	require.NoError(t, mgr.Register(id, map[string]string{"image": "alpine:latest"}))

	assert.Equal(t, filepath.Join(mgr.Dir(id), "logs", id+"-serial.log"), mgr.ConsoleLogPath(id))
}

// TestReadLogAndStreamLogUseQEMUConsolePath is the regression for the reported
// defect: the guest console lives only in <id>-serial.log (vm.log holds QEMU's
// -D debug output), and both product readers must return the console.
func TestReadLogAndStreamLogUseQEMUConsolePath(t *testing.T) {
	t.Parallel()

	const (
		id      = "vm-console-read"
		console = "Linux version 6.19.8\n[    0.000000] Command line: ...\n"
	)
	mgr := NewManagerWithDir(t.TempDir())
	require.NoError(t, mgr.RegisterWithBackend(id, map[string]string{"image": "alpine:latest"}, "qemu"))

	serial := filepath.Join(mgr.Dir(id), "logs", id+"-serial.log")
	require.NoError(t, os.WriteFile(serial, []byte(console), 0o644))
	require.NoError(t, os.WriteFile(mgr.LogPath(id), []byte("qemu debug only\n"), 0o644))

	data, err := mgr.ReadLog(id)
	require.NoError(t, err)
	assert.Equal(t, console, string(data), "ReadLog must return the guest console, not QEMU's -D log")

	var streamed bytes.Buffer
	require.NoError(t, mgr.StreamLog(context.Background(), id, &streamed, false))
	assert.Equal(t, console, streamed.String(), "StreamLog must return the guest console, not QEMU's -D log")
}

// TestConsoleLogPathLegacyRowAfterBackendMigration builds a database exactly as
// the pre-backend code left it (migrations 1-3, a VM row with no backend
// column), reopens it through the product manager, and proves the additive v4
// migration keeps the legacy row readable with the historical console path.
func TestConsoleLogPathLegacyRowAfterBackendMigration(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "vms")
	const id = "vm-legacy-console"
	writePreBackendStateDB(t, baseDir, id)

	mgr := NewManagerWithDir(baseDir)
	require.NoError(t, mgr.ready())
	assert.Equal(t, mgr.LogPath(id), mgr.ConsoleLogPath(id))

	var backend string
	require.NoError(t, mgr.db.QueryRow(`SELECT backend FROM vms WHERE id = ?`, id).Scan(&backend))
	assert.Empty(t, backend, "a legacy row must get the additive column's empty default")
}

func writePreBackendStateDB(t *testing.T, baseDir, vmID string) {
	t.Helper()

	path := stateDBPath(baseDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
  module TEXT NOT NULL,
  version INTEGER NOT NULL,
  name TEXT NOT NULL,
  applied_at TEXT NOT NULL,
  PRIMARY KEY (module, version)
)`)
	require.NoError(t, err)

	for _, m := range stateMigrations() {
		if m.Version > 3 {
			continue
		}
		_, err = db.Exec(m.SQL)
		require.NoError(t, err, "legacy migration %d", m.Version)
		_, err = db.Exec(
			`INSERT INTO schema_migrations (module, version, name, applied_at) VALUES (?, ?, ?, ?)`,
			stateModule, m.Version, m.Name, "2020-01-01T00:00:00Z",
		)
		require.NoError(t, err)
	}

	_, err = db.Exec(
		`INSERT INTO vms (id, pid, status, image, config_json, created_at, updated_at)
		 VALUES (?, 0, 'stopped', 'alpine:latest', NULL, ?, ?)`,
		vmID, "2020-01-01T00:00:00Z", "2020-01-01T00:00:00Z",
	)
	require.NoError(t, err)
}
