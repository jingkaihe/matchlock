package main

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// normalizeDocText collapses whitespace and lowercases the document so the
// docs checks can assert on phrases that are wrapped across lines in Markdown.
// It changes no assertion semantics: every required token is still required to
// appear somewhere in the document.
func normalizeDocText(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// TestVFSObservabilityDocsDocumentOperatorSurfaces locks the operator-facing
// VFS observability surface added by this work. An operator diagnoses a lost
// VFS session from these two documents alone, so every documented flag, path
// and RPC method must stay present in both README.md and
// docs/vfs-interception.md and must match the implementation's spelling.
func TestVFSObservabilityDocsDocumentOperatorSurfaces(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err, "read README.md relative to cmd/matchlock")
	docs, err := os.ReadFile("../../docs/vfs-interception.md")
	require.NoError(t, err, "read docs/vfs-interception.md relative to cmd/matchlock")

	documents := map[string]string{
		"README.md":                normalizeDocText(string(readme)),
		"docs/vfs-interception.md": normalizeDocText(string(docs)),
	}

	requiredPhrases := []string{
		// Host event timeline and schema.
		"<state dir>/logs/events.jsonl",
		"events.jsonl.1",
		"<state dir>/logs/vm.log",
		"`ts`",
		"`vm_id`",
		"`side`",
		"`component`",
		"`event`",
		"`reason`",
		"`session`",
		"`mount`",
		"`provider`",
		"`op`",
		"`ino`",
		"`bytes`",
		"`dur_ms`",
		"`err_kind`",
		"`errno_mapped`",
		"`err_original`",
		"`counters`",
		"session_open",
		"session_close",
		"session_lost",
		"hook_error",
		"accept_error",

		// Path redaction modes and flag/env names.
		"--log-paths",
		"MATCHLOCK_LOG_PATHS",
		"`prefix`",
		"`full`",
		"`hash`",

		// Guest mount status document.
		"/run/matchlock/vfs-status",
		"sha256(mount path)",
		"`last_error`",
		"`last_op`",
		"`requests`",

		// CLI surfaces.
		"matchlock log",
		"--source=console",
		"--source=events",
		"--source=all",
		"matchlock inspect <id> --probe-mounts",
		"host_side",
		"guest_session",
		"probe=live|persisted",
		"<state dir>/vfs/host-status.json",

		// Signal and RPC surfaces.
		"SIGUSR1",
		"session_dump",
		"vfs_stats",
		"vfs_drop_session",
		"close_reason=diagnostic",
	}

	for name, document := range documents {
		for _, phrase := range requiredPhrases {
			assert.Contains(t, document, strings.ToLower(phrase),
				"%s must document %q", name, phrase)
		}
	}
}

// TestVFSObservabilityDocsStateVisibilityOnlyConstraint locks the hard
// constraint that this work adds visibility and changes no behaviour: no
// reconnect, no retries, no new timeouts and an unchanged EIO for the guest.
func TestVFSObservabilityDocsStateVisibilityOnlyConstraint(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err, "read README.md relative to cmd/matchlock")
	docs, err := os.ReadFile("../../docs/vfs-interception.md")
	require.NoError(t, err, "read docs/vfs-interception.md relative to cmd/matchlock")

	constraints := []string{
		"visibility-only",
		"no reconnect",
		"no retry",
		"no new timeouts",
		"unchanged (`eio`)",
		"kill",
		"gc",
		"exec",
	}

	for name, text := range map[string]string{
		"README.md":                normalizeDocText(string(readme)),
		"docs/vfs-interception.md": normalizeDocText(string(docs)),
	} {
		for _, constraint := range constraints {
			assert.Contains(t, text, strings.ToLower(constraint),
				"%s must state the visibility-only constraint %q", name, constraint)
		}
	}
}
