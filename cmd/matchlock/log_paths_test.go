package main

import (
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// newLogPathsTestConfig wires the real --log-paths registration into a fresh
// FlagSet and Viper so the flag/env precedence is tested without mutating the
// process-global rootCmd or viper state.
func newLogPathsTestConfig(t *testing.T) (*pflag.FlagSet, *viper.Viper) {
	t.Helper()

	fs := pflag.NewFlagSet("log-paths-test", pflag.ContinueOnError)
	v := viper.New()
	v.SetEnvPrefix("MATCHLOCK")
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
	require.NoError(t, registerLogPathsFlag(fs, v))
	return fs, v
}

func TestLogPathsFlagRegisteredOnRoot(t *testing.T) {
	flag := rootCmd.PersistentFlags().Lookup(logPathsKey)
	require.NotNil(t, flag, "--log-paths must be a persistent flag")
	assert.Equal(t, string(observe.DefaultPathMode), flag.DefValue,
		"the default must keep the existing prefix redaction policy")
	assert.Contains(t, flag.Usage, "prefix, full, hash")
}

func TestResolveLogPathModeFromFlag(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  observe.PathMode
	}{
		{name: "default", value: string(observe.DefaultPathMode), want: observe.PathModePrefix},
		{name: "full", value: "full", want: observe.PathModeFull},
		{name: "hash", value: "hash", want: observe.PathModeHash},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs, v := newLogPathsTestConfig(t)
			require.NoError(t, fs.Set(logPathsKey, tt.value))

			mode, err := resolveLogPathModeValue(v.GetString(logPathsKey))
			require.NoError(t, err)
			assert.Equal(t, tt.want, mode)
		})
	}
}

func TestResolveLogPathModeDefaultsToPrefix(t *testing.T) {
	_, v := newLogPathsTestConfig(t)

	mode, err := resolveLogPathModeValue(v.GetString(logPathsKey))
	require.NoError(t, err)
	assert.Equal(t, observe.PathModePrefix, mode)
}

func TestResolveLogPathModeHonorsEnvironmentWhenFlagUnset(t *testing.T) {
	t.Setenv(observe.LogPathsEnvVar, "hash")

	_, v := newLogPathsTestConfig(t)

	mode, err := resolveLogPathModeValue(v.GetString(logPathsKey))
	require.NoError(t, err)
	assert.Equal(t, observe.PathModeHash, mode,
		"MATCHLOCK_LOG_PATHS must select the mode when --log-paths is unset")
}

func TestResolveLogPathModeFlagBeatsEnvironment(t *testing.T) {
	t.Setenv(observe.LogPathsEnvVar, "hash")

	fs, v := newLogPathsTestConfig(t)
	require.NoError(t, fs.Set(logPathsKey, "full"))

	mode, err := resolveLogPathModeValue(v.GetString(logPathsKey))
	require.NoError(t, err)
	assert.Equal(t, observe.PathModeFull, mode)
}

func TestResolveLogPathModeRejectsInvalidValue(t *testing.T) {
	fs, v := newLogPathsTestConfig(t)
	require.NoError(t, fs.Set(logPathsKey, "bogus"))

	mode, err := resolveLogPathModeValue(v.GetString(logPathsKey))
	require.Error(t, err, "an invalid --log-paths must not silently fall back")
	assert.ErrorIs(t, err, ErrInvalidLogPaths)
	assert.ErrorIs(t, err, observe.ErrInvalidPathMode)
	assert.Contains(t, err.Error(), "bogus")
	assert.Contains(t, err.Error(), "prefix, full, hash")
	assert.Equal(t, observe.DefaultPathMode, mode)
}

func TestResolveLogPathModeRejectsInvalidEnvironment(t *testing.T) {
	t.Setenv(observe.LogPathsEnvVar, "bogus")

	_, v := newLogPathsTestConfig(t)

	_, err := resolveLogPathModeValue(v.GetString(logPathsKey))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidLogPaths)
	assert.Contains(t, err.Error(), "prefix, full, hash")
}

// TestRootLoggingRejectsInvalidLogPaths exercises the real startup validation
// path used by every command, not just the pure resolver. The environment
// override is enough to make the global viper return the invalid value without
// mutating process-global overrides (which viper cannot unset).
func TestRootLoggingRejectsInvalidLogPaths(t *testing.T) {
	t.Setenv(observe.LogPathsEnvVar, "bogus")

	err := configureRootLogging(rootCmd, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidLogPaths)
	assert.Contains(t, err.Error(), "prefix, full, hash")
}
