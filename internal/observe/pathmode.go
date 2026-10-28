package observe

import "os"

// LogPathsEnvVar is the environment variable that carries the configured path
// redaction mode into guest processes. The host announces the mode on the
// guest kernel command line (LogPathsKernelArg) and guest-init exports it under
// this name before starting guest-fused and guest-agent, so both sides render
// paths with the same policy.
const LogPathsEnvVar = "MATCHLOCK_LOG_PATHS"

// LogPathsKernelArg is the guest kernel command line field that announces the
// path redaction mode to guest-init.
const LogPathsKernelArg = "matchlock.log_paths="

// PathModeFromEnv resolves the redaction mode from the process environment. It
// never fails: an unset, empty or invalid value selects DefaultPathMode, so a
// guest boot can never be broken by a bad mode. getenv is injected for tests;
// nil means os.Getenv.
func PathModeFromEnv(getenv func(string) string) PathMode {
	if getenv == nil {
		getenv = os.Getenv
	}
	return ParsePathModeLenient(getenv(LogPathsEnvVar))
}

// KernelLogPathsArg renders the kernel command line field for mode, or "" when
// the mode is the default (or unrecognized). Keeping the default absent leaves
// an unconfigured command line byte-identical to before.
func KernelLogPathsArg(mode PathMode) string {
	normalized, err := ParsePathMode(string(mode))
	if err != nil || normalized == DefaultPathMode {
		return ""
	}
	return LogPathsKernelArg + string(normalized)
}
