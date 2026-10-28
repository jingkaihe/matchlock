package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jingkaihe/matchlock/pkg/lifecycle"
	"github.com/jingkaihe/matchlock/pkg/state"
)

type inspectOutput struct {
	VM        state.VMState      `json:"vm"`
	Lifecycle lifecycle.Record   `json:"lifecycle"`
	History   []lifecycle.Record `json:"history"`
}

// inspectOutputWithProbe adds the additive `probe` section. The embedded
// inspectOutput keeps the existing document byte-identical without the flag.
type inspectOutputWithProbe struct {
	inspectOutput
	Probe *inspectProbeOutput `json:"probe"`
}

var inspectCmd = &cobra.Command{
	Use:     "inspect <id>",
	Aliases: []string{"stat"},
	Short:   "Inspect VM state and lifecycle history",
	Args:    cobra.ExactArgs(1),
	RunE:    runInspect,
}

func init() {
	inspectCmd.Flags().Bool("probe-mounts", false,
		"Probe the host VFS side and guest session state of every configured mount (read-only)")
	rootCmd.AddCommand(inspectCmd)
}

func runInspect(cmd *cobra.Command, args []string) error {
	vmID := args[0]
	probeMounts, _ := cmd.Flags().GetBool("probe-mounts")

	mgr := state.NewManager()
	vmState, err := mgr.Get(vmID)
	if err != nil {
		return err
	}

	store := lifecycle.NewStore(mgr.Dir(vmID))
	rec, err := store.Load()
	if err != nil {
		return err
	}
	history, err := store.History()
	if err != nil {
		return err
	}

	out := inspectOutput{
		VM:        vmState,
		Lifecycle: *rec,
		History:   history,
	}

	var probe *inspectProbeOutput
	if probeMounts {
		report := buildInspectProbe(cmd.Context(), mgr, vmState, rec, currentLogPathMode(), defaultInspectProbeOptions())
		probe = &report
	}

	data, err := renderInspectOutput(out, probe)
	if err != nil {
		return err
	}
	if probe != nil {
		writeInspectProbeSummary(cmd.ErrOrStderr(), *probe)
	}
	fmt.Println(string(data))
	return nil
}
