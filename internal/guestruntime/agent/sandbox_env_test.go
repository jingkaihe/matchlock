//go:build linux

package guestagent

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jingkaihe/matchlock/internal/observe"
)

func TestFilterSandboxEnvDropsInternalVariables(t *testing.T) {
	environ := []string{
		"PATH=/usr/bin",
		"MATCHLOCK_CMD=/bin/sh",
		"MATCHLOCK_ARG_0=-c",
		"MATCHLOCK_USER=work",
		observe.LogPathsEnvVar + "=hash",
		sandboxLauncherEnvKey + "=1",
		"HOME=/home/work",
	}

	filtered := filterSandboxEnv(environ)

	assert.Equal(t, []string{"PATH=/usr/bin", "HOME=/home/work"}, filtered)
}

func TestFilterSandboxEnvKeepsSimilarPrefixes(t *testing.T) {
	environ := []string{
		"MATCHLOCK_LOG_PATHS_EXTRA=hash",
		"MATCHLOCK_BACKEND=qemu",
		"A_MATCHLOCK_CMD=x",
	}

	assert.Equal(t, environ, filterSandboxEnv(environ))
}
