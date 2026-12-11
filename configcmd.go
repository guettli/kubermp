package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func buildConfigCmd() *cobra.Command {
	var (
		configPath string
		clusters   []string
	)

	cmd := &cobra.Command{
		Use:   "config",
		Short: "Print the components of each cluster as kubermp renders them",
		Long: `Print the clusters with their components as kubermp renders them: merged
with the top-level components they extend, and with $(cluster) replaced.
Use it to see what an extends or a cluster entry results in. The output is
a config that renders the same.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printConfig(cmd.OutOrStdout(), cmd.ErrOrStderr(), configPath, clusters)
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "kubermp.yaml", "Config file")
	cmd.Flags().StringSliceVar(&clusters, "cluster", nil, "Print only these clusters (comma-separated)")

	return cmd
}

// printConfig writes the config as YAML, with the components of each
// cluster resolved and no top-level components.
func printConfig(w, stderr io.Writer, configPath string, names []string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	for _, name := range cfg.unusedComponents() {
		fmt.Fprintf(stderr, "Warning: component %q is not used by any cluster\n", name)
	}

	names, err = selectClusters(cfg, names)
	if err != nil {
		return err
	}

	resolved := map[string]Cluster{}

	for _, name := range names {
		components, err := cfg.clusterComponents(name)
		if err != nil {
			return err
		}

		for c, comp := range components {
			if comp.Helm != nil && comp.Helm.Release == "" {
				comp.Helm.Release = c // the default of render
				components[c] = comp
			}
		}

		cl := cfg.Clusters[name]
		cl.Components = components
		resolved[name] = cl
	}

	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)

	out := *cfg
	out.Components = nil // merged into the clusters
	out.Clusters = resolved

	err = enc.Encode(out)
	if err != nil {
		return fmt.Errorf("print config: %w", err)
	}

	return enc.Close() //nolint:wrapcheck // flushes the encoder
}
