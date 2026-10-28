package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/image"
	"github.com/jingkaihe/matchlock/pkg/rpc"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
)

var rpcCmd = &cobra.Command{
	Use:   "rpc",
	Short: "Run in RPC mode (for programmatic access)",
	RunE:  runRPC,
}

func init() {
	rootCmd.AddCommand(rpcCmd)
}

func runRPC(cmd *cobra.Command, args []string) error {
	ctx, cancel := contextWithSignal(context.Background())
	defer cancel()

	factory := func(ctx context.Context, config *api.Config) (rpc.VM, error) {
		if config.Image == "" {
			return nil, fmt.Errorf("image is required")
		}

		builder := image.NewBuilder(&image.BuildOptions{})

		result, err := builder.Build(ctx, config.Image)
		if err != nil {
			return nil, errx.Wrap(ErrBuildRootfs, err)
		}

		// When an expected identity is pinned, verify it against the ACTUAL
		// built/resolved image BEFORE the VM is created or started. A missing,
		// changed or mismatched identity fails closed; a nil expectation preserves
		// legacy behavior.
		if config.ImageIdentity != nil {
			actual := image.IdentityFromResult(result)
			actual.Tag = config.Image
			if err := config.ImageIdentity.Verify(actual); err != nil {
				return nil, errx.Wrap(ErrImageIdentityMismatch, err)
			}
		}

		config.ImageCfg = mergeImageConfigFromOCI(config.ImageCfg, result.OCI)

		return sandbox.New(ctx, config, &sandbox.Options{
			RootfsPaths:   result.LowerPaths,
			RootfsFSTypes: result.LowerFSTypes,
			LogPaths:      currentLogPathMode(),
			LogLevel:      currentLogLevel(),
		})
	}

	imageResolver := func(ctx context.Context, tag string) (*image.Identity, error) {
		return image.Resolve(tag)
	}

	return rpc.RunRPC(ctx, factory, rpc.WithImageResolver(imageResolver))
}

func mergeImageConfigFromOCI(override *api.ImageConfig, oci *image.OCIConfig) *api.ImageConfig {
	var merged *api.ImageConfig
	if oci != nil {
		merged = &api.ImageConfig{
			User:       oci.User,
			WorkingDir: oci.WorkingDir,
			Entrypoint: append([]string(nil), oci.Entrypoint...),
			Cmd:        append([]string(nil), oci.Cmd...),
			Env:        copyEnvMap(oci.Env),
		}
	}
	if override == nil {
		return merged
	}
	if merged == nil {
		merged = &api.ImageConfig{}
	}
	if override.User != "" {
		merged.User = override.User
	}
	if override.WorkingDir != "" {
		merged.WorkingDir = override.WorkingDir
	}
	if override.Entrypoint != nil {
		merged.Entrypoint = append([]string(nil), override.Entrypoint...)
	}
	if override.Cmd != nil {
		merged.Cmd = append([]string(nil), override.Cmd...)
	}
	if override.Env != nil {
		merged.Env = copyEnvMap(override.Env)
	}
	return merged
}

func copyEnvMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
