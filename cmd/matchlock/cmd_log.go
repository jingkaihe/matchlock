package main

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/pkg/state"
)

// logSource selects which timeline `matchlock log` reads. The zero value is
// console, so behaviour without --source is unchanged.
type logSource string

const (
	logSourceConsole logSource = "console"
	logSourceEvents  logSource = "events"
	logSourceAll     logSource = "all"

	logSourceFlag = "source"
)

// logSourceValues is the documented, ordered list of accepted --source values.
var logSourceValues = []string{
	string(logSourceConsole),
	string(logSourceEvents),
	string(logSourceAll),
}

var logCmd = newLogCmd()

func newLogCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "log [flags] <id>",
		Short: "Show sandbox logs",
		Long: `Show sandbox logs.

By default this prints the current VM log once. Use -f to follow appended log output.
Use --source to select the console log (default), the structured host event
timeline, or both merged by timestamp.`,
		Args: cobra.ExactArgs(1),
		RunE: runLog,
	}
	cmd.Flags().BoolP("follow", "f", false, "Follow log output")
	cmd.Flags().String(logSourceFlag, string(logSourceConsole),
		"Log source to print (console, events, all)")
	return cmd
}

func init() {
	rootCmd.AddCommand(logCmd)
}

// parseLogSource resolves the --source flag value. An empty value is the
// documented default, and an unknown value is an error that names the valid
// sources instead of silently falling back. The returned error is
// classification-only: it never changes what a valid source prints.
func parseLogSource(raw string) (logSource, error) {
	switch logSource(strings.ToLower(strings.TrimSpace(raw))) {
	case "", logSourceConsole:
		return logSourceConsole, nil
	case logSourceEvents:
		return logSourceEvents, nil
	case logSourceAll:
		return logSourceAll, nil
	}
	return "", errx.With(ErrInvalidLogSource, " %q (valid sources: %s)",
		raw, strings.Join(logSourceValues, ", "))
}

type logRunOptions struct {
	manager *state.Manager
	follow  bool
	source  logSource
	stdout  io.Writer
}

func runLog(cmd *cobra.Command, args []string) error {
	follow, _ := cmd.Flags().GetBool("follow")
	rawSource, _ := cmd.Flags().GetString(logSourceFlag)
	source, err := parseLogSource(rawSource)
	if err != nil {
		return err
	}
	vmID := args[0]

	ctx := context.Background()
	cancel := func() {}
	if follow {
		ctx, cancel = contextWithSignal(context.Background())
	}
	defer cancel()

	mgr := state.NewManager()
	return executeLog(ctx, logRunOptions{
		manager: mgr,
		follow:  follow,
		source:  source,
		stdout:  cmd.OutOrStdout(),
	}, vmID)
}

// executeLog is the testable body of runLog. It writes exactly the bytes the
// selected source produced: instrumentation never rewrites, filters or
// reorders a single-source stream.
func executeLog(ctx context.Context, opts logRunOptions, vmID string) error {
	if _, err := opts.manager.Get(vmID); err != nil {
		return errx.With(ErrVMNotFound, " %s: %w", vmID, err)
	}

	consolePath := opts.manager.ConsoleLogPath(vmID)
	eventsPath := opts.manager.EventsPath(vmID)

	var err error
	switch opts.source {
	case logSourceEvents:
		err = state.CopyEventsFile(ctx, eventsPath, opts.stdout, opts.follow)
	case logSourceAll:
		err = streamMergedLog(ctx, consolePath, eventsPath, opts.follow, opts.stdout)
	default:
		err = state.CopyLogFile(ctx, consolePath, opts.stdout, opts.follow)
	}
	if err != nil {
		if opts.follow && errors.Is(err, context.Canceled) {
			return nil
		}
		return errx.With(ErrReadVMLog, " %s: %w", vmID, err)
	}
	return nil
}
