package main

import (
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
)

// logPathsKey is the viper key shared by the --log-paths flag and the
// MATCHLOCK_LOG_PATHS environment variable.
const logPathsKey = "log-paths"

// logPathsUsage documents the accepted values without duplicating the parser.
const logPathsUsage = "Path redaction in structured event logs (prefix, full, hash)"

// registerLogPathsFlag registers --log-paths and binds it to v. Registering it
// on a caller-supplied FlagSet/Viper keeps the wiring testable without touching
// the process-global command and config state.
func registerLogPathsFlag(fs *pflag.FlagSet, v *viper.Viper) error {
	fs.String(logPathsKey, string(observe.DefaultPathMode), logPathsUsage)
	return errx.Wrap(ErrInvalidLogPaths, v.BindPFlag(logPathsKey, fs.Lookup(logPathsKey)))
}

// resolveLogPathMode resolves the configured redaction mode from the flag or
// MATCHLOCK_LOG_PATHS. An invalid value is an error: the CLI must fail fast
// instead of silently falling back to a different redaction policy.
func resolveLogPathMode() (observe.PathMode, error) {
	return resolveLogPathModeValue(viper.GetString(logPathsKey))
}

func resolveLogPathModeValue(raw string) (observe.PathMode, error) {
	mode, err := observe.ParsePathMode(raw)
	if err != nil {
		return mode, errx.With(ErrInvalidLogPaths, " %q: %w", raw, err)
	}
	return mode, nil
}

// currentLogPathMode returns the resolved mode for callers that only need to
// hand it on (for example the sandbox options that carry it to the guest).
// Startup validation has already rejected invalid values, so this never falls
// back silently in a real CLI run.
func currentLogPathMode() observe.PathMode {
	mode, err := resolveLogPathMode()
	if err != nil {
		return observe.DefaultPathMode
	}
	return mode
}
