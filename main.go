// kubermp renders Helm charts, kustomizations, static manifests and the
// output of scripts into plain, normalized YAML for the Rendered Manifests
// Pattern.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()
	os.Exit(code)
}

// run executes the CLI and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	root := buildRootCmd() //nolint:contextcheck // RunE gets ctx from cmd.Context()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)

	err := root.ExecuteContext(ctx)

	switch {
	case err == nil:
		return 0
	case errors.Is(err, errDifferences):
		return 1
	default:
		fmt.Fprintln(stderr, "Error:", err)
		return 2
	}
}

func buildRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "kubermp",
		Short: "Render Kubernetes manifests for the Rendered Manifests Pattern",
		Long: `kubermp renders Helm charts, kustomizations, static manifests and the output
of scripts into plain YAML, one file per resource, normalized by kubenorm.
The result is committed to git and applied by a GitOps tool.

The config is kubermp.yaml, see https://github.com/guettli/kubermp.

Exit codes: 0 ok, 1 render --check or --diff found differences, 2 error.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(buildRenderCmd(), buildConfigCmd(), buildVersionCmd())

	return root
}

func buildRenderCmd() *cobra.Command {
	opts := renderOptions{}

	cmd := &cobra.Command{
		Use:   "render",
		Short: "Render all components of all clusters into the output directory",
		Long: `Render all components of all clusters (or of --cluster) and write each
component to OUTDIR/CLUSTER/COMPONENT/, replacing the last render.
Directories of components and clusters that are no longer in the config are
removed; with --cluster, other clusters are left alone. With --component,
only these components are rendered (not the ones that extend them) and
nothing is removed; the other components keep their last render, and their
CRDs are read from it. kubermp refuses to
replace or remove a directory with a file it did not write.

With --check nothing is written: kubermp lists on stderr the files that
differ and exits 1 if the output directory is not up to date. Use it in CI.
--diff also prints a unified diff to stdout, with paths relative to the
output directory (patch -p1 -d OUTDIR).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.cacheDir == "" {
				dir, err := defaultCacheDir()
				if err != nil {
					return err
				}

				opts.cacheDir = dir
			}

			if opts.jobs < 0 {
				return errors.New("--jobs must not be negative")
			}

			if opts.jobs == 0 {
				opts.jobs = runtime.NumCPU()
			}

			if opts.diff {
				opts.check = true
			}

			opts.stdout = cmd.OutOrStdout()
			opts.stderr = cmd.ErrOrStderr()

			return renderAll(cmd.Context(), opts)
		},
	}

	cmd.Flags().StringVarP(&opts.configPath, "config", "c", "kubermp.yaml", "Config file")
	cmd.Flags().StringSliceVar(&opts.clusters, "cluster", nil, "Render only these clusters (comma-separated)")
	cmd.Flags().StringSliceVar(&opts.components, "component", nil, "Render only these components (comma-separated); the others keep their last render")
	cmd.Flags().IntVarP(&opts.jobs, "jobs", "j", 0, "Components rendered in parallel (0: number of CPUs)")
	cmd.Flags().BoolVar(&opts.check, "check", false, "Do not write; exit 1 if the output directory is not up to date")
	cmd.Flags().BoolVar(&opts.diff, "diff", false, "Like --check, and print a unified diff of the differences to stdout")
	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "Print every rendered component with its duration and round, the resources kubenorm drops, and missing optional values files")
	cmd.Flags().StringVar(&opts.cacheDir, "cache-dir", "", "Chart cache (default $KUBERMP_CACHE_DIR or the user cache directory)")

	return cmd
}

func buildVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), buildVersion())
		},
	}
}

func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown)"
	}

	return info.Main.Version
}
