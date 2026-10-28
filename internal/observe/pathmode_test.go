package observe

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPathModeFromEnvIsLenient(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  PathMode
	}{
		{name: "unset", value: "", want: PathModePrefix},
		{name: "empty", value: "  ", want: PathModePrefix},
		{name: "invalid", value: "bogus", want: PathModePrefix},
		{name: "prefix", value: "prefix", want: PathModePrefix},
		{name: "full", value: "full", want: PathModeFull},
		{name: "hash", value: "hash", want: PathModeHash},
		{name: "case and space insensitive", value: " FULL ", want: PathModeFull},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(key string) string {
				assert.Equal(t, LogPathsEnvVar, key)
				return tt.value
			}
			assert.Equal(t, tt.want, PathModeFromEnv(getenv))
		})
	}
}

func TestPathModeFromEnvReadsProcessEnvironment(t *testing.T) {
	t.Setenv(LogPathsEnvVar, "hash")
	assert.Equal(t, PathModeHash, PathModeFromEnv(nil))

	t.Setenv(LogPathsEnvVar, "not-a-mode")
	assert.Equal(t, PathModePrefix, PathModeFromEnv(nil))
}

func TestKernelLogPathsArg(t *testing.T) {
	tests := []struct {
		name string
		mode PathMode
		want string
	}{
		{name: "zero value", mode: "", want: ""},
		{name: "prefix default is absent", mode: PathModePrefix, want: ""},
		{name: "invalid falls back to absent", mode: PathMode("bogus"), want: ""},
		{name: "full", mode: PathModeFull, want: LogPathsKernelArg + "full"},
		{name: "hash", mode: PathModeHash, want: LogPathsKernelArg + "hash"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, KernelLogPathsArg(tt.mode))
		})
	}
}

func TestKernelLogPathsArgIsParseableByGuest(t *testing.T) {
	// The field the host emits must round-trip through the guest parser, which
	// is the same PathModeFromEnv/ParsePathModeLenient path guest-init and the
	// guest runtimes use.
	for _, mode := range []PathMode{PathModeFull, PathModeHash} {
		field := KernelLogPathsArg(mode)
		assert.Contains(t, field, LogPathsKernelArg)
		value := field[len(LogPathsKernelArg):]
		assert.Equal(t, mode, ParsePathModeLenient(value))
	}
}
