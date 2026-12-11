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
Use it to see what an extends or a cluster entry results in.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printConfig(cmd.OutOrStdout(), configPath, clusters)
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "kubermp.yaml", "Config file")
	cmd.Flags().StringSliceVar(&clusters, "cluster", nil, "Print only these clusters (comma-separated)")

	return cmd
}

// printConfig writes the resolved clusters of the config as YAML.
func printConfig(w io.Writer, configPath string, names []string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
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
			comp.Extends = "" // already merged
			components[c] = comp
		}

		cl := cfg.Clusters[name]
		cl.Components = components
		resolved[name] = cl
	}

	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)

	err = enc.Encode(map[string]any{"clusters": resolved})
	if err != nil {
		return fmt.Errorf("print config: %w", err)
	}

	return enc.Close() //nolint:wrapcheck // flushes the encoder
}
