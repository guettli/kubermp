package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"sigs.k8s.io/yaml"
)

const defaultOutDir = "zz_rendered"

// Config is the content of kubermp.yaml.
type Config struct {
	// OutDir receives one directory per cluster, relative to the config file.
	OutDir string `json:"outDir,omitempty"`

	// Kubenorm holds the options of the normalization.
	Kubenorm KubenormConfig `json:"kubenorm,omitzero"`

	// Components can be used by several clusters.
	Components map[string]Component `json:"components,omitempty"`

	// Clusters maps the cluster name to its components.
	Clusters map[string]Cluster `json:"clusters"`
}

// KubenormConfig holds the options of kubenorm.
type KubenormConfig struct {
	// Config are kubenorm config files, merged with the common config of
	// kubenorm.
	Config []string `json:"config,omitempty"`

	// SkipOwned drops resources with an ownerReference.
	SkipOwned bool `json:"skipOwned,omitempty"`
}

// Cluster is one target cluster.
type Cluster struct {
	// KubeVersion is passed to helm template --kube-version.
	KubeVersion string `json:"kubeVersion,omitempty"`

	// APIVersions are passed to helm template --api-versions, in addition to
	// the API versions of the rendered CRDs. Use it for APIs that no
	// rendered CRD provides (aggregated APIs, CRDs installed by others).
	APIVersions []string `json:"apiVersions,omitempty"`

	// Components maps the name of a component to its settings. An entry
	// with the name of a top-level component extends it, see merge.
	Components map[string]Component `json:"components"`
}

// Component is one unit of rendering. Its sources are rendered, their
// output is concatenated, piped through PostRender and normalized into its
// own directory.
type Component struct {
	// Namespace is passed to helm template --namespace and set on
	// namespaced resources without namespace.
	Namespace string `json:"namespace,omitempty"`

	Helm      *HelmSource `json:"helm,omitempty"`
	Kustomize string      `json:"kustomize,omitempty"`
	Manifests []string    `json:"manifests,omitempty"`
	Command   []string    `json:"command,omitempty"`

	// PostRender is a command that reads the rendered YAML on stdin and
	// writes the changed YAML to stdout.
	PostRender []string `json:"postRender,omitempty"`
}

// HelmSource renders a Helm chart with helm template.
type HelmSource struct {
	// Repo is the URL of a chart repository, or oci://registry/path. Empty:
	// Chart is a local directory or .tgz.
	Repo    string `json:"repo,omitempty"`
	Chart   string `json:"chart,omitempty"`
	Version string `json:"version,omitempty"`

	// Release defaults to the name of the component.
	Release string `json:"release,omitempty"`

	Values []string `json:"values,omitempty"`

	// Args are passed to helm template, e.g. ["--include-crds"].
	Args []string `json:"args,omitempty"`
}

var nameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9._]*[a-z0-9])?$`)

// loadConfig reads and validates a config file.
func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var cfg Config

	err = yaml.UnmarshalStrict(data, &cfg)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	if cfg.OutDir == "" {
		cfg.OutDir = defaultOutDir
	}

	err = cfg.validate()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return &cfg, nil
}

func (c *Config) validate() error {
	if filepath.IsAbs(c.OutDir) || !filepath.IsLocal(c.OutDir) {
		return fmt.Errorf("outDir %q must be a relative path below the config file", c.OutDir)
	}

	if len(c.Clusters) == 0 {
		return errors.New("no clusters")
	}

	for _, name := range slices.Sorted(maps.Keys(c.Components)) {
		if !nameRegex.MatchString(name) {
			return fmt.Errorf("component %q: invalid name (lowercase letters, digits, '-', '.', '_')", name)
		}
	}

	for _, cluster := range slices.Sorted(maps.Keys(c.Clusters)) {
		if !nameRegex.MatchString(cluster) {
			return fmt.Errorf("cluster %q: invalid name (lowercase letters, digits, '-', '.', '_')", cluster)
		}

		components, err := c.clusterComponents(cluster)
		if err != nil {
			return err
		}

		if len(components) == 0 {
			return fmt.Errorf("cluster %q: no components", cluster)
		}
	}

	return nil
}

// clusterComponents returns the components of a cluster, merged with the
// top-level components of the same name.
func (c *Config) clusterComponents(cluster string) (map[string]Component, error) {
	result := map[string]Component{}

	for name, override := range c.Clusters[cluster].Components {
		if !nameRegex.MatchString(name) {
			return nil, fmt.Errorf("cluster %q, component %q: invalid name (lowercase letters, digits, '-', '.', '_')", cluster, name)
		}

		merged := override
		if base, ok := c.Components[name]; ok {
			merged = merge(base, override)
		}

		err := merged.validate()
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, name, err)
		}

		result[name] = merged
	}

	return result, nil
}

// merge returns base, extended by the settings of a cluster: helm values
// and args are appended, other fields replace those of base.
func merge(base, override Component) Component {
	m := base

	setIfNotEmpty(&m.Namespace, override.Namespace)
	setIfNotEmpty(&m.Kustomize, override.Kustomize)

	if override.Manifests != nil {
		m.Manifests = override.Manifests
	}

	if override.Command != nil {
		m.Command = override.Command
	}

	if override.PostRender != nil {
		m.PostRender = override.PostRender
	}

	if override.Helm != nil {
		if base.Helm == nil {
			m.Helm = override.Helm
		} else {
			h := *base.Helm
			o := override.Helm

			setIfNotEmpty(&h.Repo, o.Repo)
			setIfNotEmpty(&h.Chart, o.Chart)
			setIfNotEmpty(&h.Version, o.Version)
			setIfNotEmpty(&h.Release, o.Release)

			h.Values = append(slices.Clone(h.Values), o.Values...)
			h.Args = append(slices.Clone(h.Args), o.Args...)
			m.Helm = &h
		}
	}

	return m
}

func setIfNotEmpty(dst *string, src string) {
	if src != "" {
		*dst = src
	}
}

func (c Component) validate() error {
	if c.Helm == nil && c.Kustomize == "" && c.Manifests == nil && c.Command == nil {
		return errors.New("no source: set helm, kustomize, manifests or command")
	}

	if c.Helm != nil {
		if c.Helm.Chart == "" {
			return errors.New("helm.chart is missing")
		}

		if c.Helm.Repo != "" && c.Helm.Version == "" {
			return errors.New("helm.version is missing: a chart from a repository must be pinned")
		}
	}

	return nil
}
