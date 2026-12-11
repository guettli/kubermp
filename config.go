package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const defaultOutDir = "zz_rendered"

// maxExtends limits chains of components that extend each other.
const maxExtends = 10

// Config is the content of kubermp.yaml. The field comments are the
// descriptions of kubermp.schema.json, so they use the YAML names.
type Config struct {
	// Directory for the output, one subdirectory per cluster, relative to
	// the config file. Default: zz_rendered.
	OutDir string `jsonschema:"default=zz_rendered" yaml:"outDir,omitempty"`

	// Allow core/v1 Secrets in the output. They hold credentials, which do
	// not belong in git.
	AllowSecrets bool `yaml:"allowSecrets,omitempty"`

	// Options of the normalization with kubenorm.
	Kubenorm KubenormConfig `yaml:"kubenorm,omitempty"`

	// Components that clusters can use. A cluster renders only the
	// components it lists.
	Components map[string]Component `yaml:"components,omitempty"`

	// The clusters, by name. Each gets a directory in outDir.
	Clusters map[string]Cluster `jsonschema:"required" yaml:"clusters"`
}

// KubenormConfig holds the options of kubenorm.
type KubenormConfig struct {
	// kubenorm config files, merged with the common config of kubenorm.
	Config []string `yaml:"config,omitempty"`

	// Drop resources with an ownerReference and resources that Kubernetes
	// creates itself.
	SkipOwned bool `yaml:"skipOwned,omitempty"`
}

// Cluster is one target cluster.
type Cluster struct {
	// Passed to helm template --kube-version. Quote it: "1.34.0".
	KubeVersion string `yaml:"kubeVersion,omitempty"`

	// Passed to helm template --api-versions, in addition to the API
	// versions of the rendered CRDs. For APIs that no rendered CRD
	// provides (aggregated APIs, CRDs installed by others).
	APIVersions []string `yaml:"apiVersions,omitempty"`

	// The components of the cluster, by name. An entry with the name of a
	// top-level component extends it; an empty entry uses it as it is.
	Components map[string]Component `jsonschema:"required" yaml:"components"`
}

// Component is rendered into its own directory per cluster. Its sources
// are rendered, their output is concatenated, piped through postRender and
// postRenderKustomize, and normalized.
type Component struct {
	// Name of a top-level component that this one extends: helm values,
	// optionalValues and args are appended, other fields replace it.
	Extends string `yaml:"extends,omitempty"`

	// Passed to helm template --namespace, and set on namespaced resources
	// without namespace.
	Namespace string `yaml:"namespace,omitempty"`

	// Render a chart with helm template.
	Helm *HelmSource `yaml:"helm,omitempty"`

	// Directory for kustomize build.
	Kustomize string `yaml:"kustomize,omitempty"`

	// Static YAML files and directories (recursive, *.yaml and *.yml).
	Manifests []string `yaml:"manifests,omitempty"`

	// Command that writes YAML to stdout. It runs in the directory of the
	// config file and gets KUBERMP_CLUSTER, KUBERMP_COMPONENT, ... in the
	// environment.
	Command []string `jsonschema:"minItems=1" yaml:"command,omitempty"`

	// Command that reads the rendered YAML on stdin and writes the changed
	// YAML to stdout.
	PostRender []string `jsonschema:"minItems=1" yaml:"postRender,omitempty"`

	// Kustomization file without resources, e.g. with patches: kubermp adds
	// the rendered YAML as its resource and runs kustomize build in a copy
	// of the file's directory. Runs after postRender.
	PostRenderKustomize string `yaml:"postRenderKustomize,omitempty"`
}

// HelmSource renders a Helm chart with helm template.
type HelmSource struct {
	// URL of a chart repository (https://, http://) or oci://registry/path.
	// Empty: chart is a local directory or .tgz.
	Repo string `yaml:"repo,omitempty"`

	// Chart name, or a local path if repo is empty.
	Chart string `yaml:"chart,omitempty"`

	// Exact chart version like 1.2.3; required with repo, not allowed
	// without.
	Version string `yaml:"version,omitempty"`

	// Release name. Default: the name of the component.
	Release string `yaml:"release,omitempty"`

	// Values files.
	Values []string `yaml:"values,omitempty"`

	// Values files, passed after values, skipped if they do not exist.
	OptionalValues []string `yaml:"optionalValues,omitempty"`

	// More arguments for helm template, e.g. [--include-crds].
	Args []string `yaml:"args,omitempty"`
}

var (
	nameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9._]*[a-z0-9])?$`)
	// versionRegex accepts exact versions only: a range would be resolved
	// once and then served from the cache forever.
	versionRegex = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
)

const nameRule = "lowercase letters, digits, '-', '.', '_'"

// loadConfig reads and validates a config file.
func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var cfg Config

	// YAML 1.2: "no", "y" and "1.10" stay strings.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	err = dec.Decode(&cfg)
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
	if !filepath.IsLocal(c.OutDir) || filepath.Clean(c.OutDir) == "." {
		return fmt.Errorf("outDir %q must be a directory below the config file", c.OutDir)
	}

	if len(c.Clusters) == 0 {
		return errors.New("no clusters")
	}

	for _, name := range slices.Sorted(maps.Keys(c.Components)) {
		if !nameRegex.MatchString(name) {
			return fmt.Errorf("component %q: invalid name (%s)", name, nameRule)
		}
	}

	for _, cluster := range slices.Sorted(maps.Keys(c.Clusters)) {
		if !nameRegex.MatchString(cluster) {
			return fmt.Errorf("cluster %q: invalid name (%s)", cluster, nameRule)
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

// unusedComponents returns the top-level components that no cluster uses,
// directly or with extends.
func (c *Config) unusedComponents() []string {
	used := map[string]bool{}

	var mark func(name string, comp Component, depth int)

	mark = func(name string, comp Component, depth int) {
		if comp.Extends != "" && depth < maxExtends {
			// extends wins over the top-level component of the same name.
			used[comp.Extends] = true
			mark(comp.Extends, c.Components[comp.Extends], depth+1)

			return
		}

		used[name] = true

		// A top-level component of the same name can extend another one.
		if top, ok := c.Components[name]; ok && depth == 0 && top.Extends != "" {
			mark(name, top, depth+1)
		}
	}

	for _, cl := range c.Clusters {
		for name, comp := range cl.Components {
			mark(name, comp, 0)
		}
	}

	var unused []string

	for _, name := range slices.Sorted(maps.Keys(c.Components)) {
		if !used[name] {
			unused = append(unused, name)
		}
	}

	return unused
}

// clusterComponents returns the components of a cluster, merged with the
// top-level components they extend, with $(cluster) replaced in paths.
func (c *Config) clusterComponents(cluster string) (map[string]Component, error) {
	result := map[string]Component{}

	for name, override := range c.Clusters[cluster].Components {
		if !nameRegex.MatchString(name) {
			return nil, fmt.Errorf("cluster %q, component %q: invalid name (%s)", cluster, name, nameRule)
		}

		merged, err := c.resolve(name, override)
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, name, err)
		}

		merged = expandCluster(merged, cluster)

		err = merged.validate()
		if err != nil {
			if _, known := c.Components[name]; !known && merged.Extends == "" && !merged.hasSource() {
				return nil, fmt.Errorf("cluster %q, component %q: no top-level component of this name, and no source (helm, kustomize, manifests or command)", cluster, name)
			}

			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, name, err)
		}

		result[name] = merged
	}

	return result, nil
}

// resolve merges a cluster component with the top-level component it
// extends: the one named by Extends, else the one of the same name.
func (c *Config) resolve(name string, comp Component) (Component, error) {
	for depth := 0; ; depth++ {
		baseName := comp.Extends
		if baseName == "" && depth == 0 {
			baseName = name
		}

		if baseName == "" {
			return comp, nil
		}

		base, ok := c.Components[baseName]
		if !ok {
			if comp.Extends != "" {
				return comp, fmt.Errorf("extends %q: no top-level component of this name", comp.Extends)
			}

			return comp, nil
		}

		if depth >= maxExtends {
			return comp, fmt.Errorf("extends: more than %d levels, is there a cycle?", maxExtends)
		}

		comp.Extends = ""
		comp = merge(base, comp)
	}
}

// merge returns base, extended by override: helm values, optionalValues
// and args are appended, other fields replace those of base. Sources of both are kept,
// so an override that adds a source type renders both.
func merge(base, override Component) Component {
	m := base

	setIfNotEmpty(&m.Namespace, override.Namespace)
	setIfNotEmpty(&m.Kustomize, override.Kustomize)
	setIfNotEmpty(&m.PostRenderKustomize, override.PostRenderKustomize)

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
			h.OptionalValues = append(slices.Clone(h.OptionalValues), o.OptionalValues...)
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

// expandCluster replaces $(cluster) in the paths, arguments, namespace and
// release of c.
func expandCluster(c Component, cluster string) Component {
	r := strings.NewReplacer("$(cluster)", cluster)
	all := func(list []string) []string {
		if list == nil {
			return nil
		}

		out := make([]string, len(list))
		for i, s := range list {
			out[i] = r.Replace(s)
		}

		return out
	}

	c.Namespace = r.Replace(c.Namespace)
	c.Kustomize = r.Replace(c.Kustomize)
	c.Manifests = all(c.Manifests)
	c.Command = all(c.Command)
	c.PostRender = all(c.PostRender)
	c.PostRenderKustomize = r.Replace(c.PostRenderKustomize)

	if c.Helm != nil {
		h := *c.Helm
		h.Chart = r.Replace(h.Chart)
		h.Release = r.Replace(h.Release)
		h.Values = all(h.Values)
		h.OptionalValues = all(h.OptionalValues)
		h.Args = all(h.Args)
		c.Helm = &h
	}

	return c
}

// usesAPIVersions reports whether the output can depend on the API
// versions: helm gets them as --api-versions, commands as
// KUBERMP_API_VERSIONS.
func (c Component) usesAPIVersions() bool {
	return c.Helm != nil || len(c.Command) > 0 || len(c.PostRender) > 0
}

func (c Component) hasSource() bool {
	return c.Helm != nil || c.Kustomize != "" || len(c.Manifests) > 0 || len(c.Command) > 0
}

func (c Component) validate() error {
	if !c.hasSource() {
		return errors.New("no source: set helm, kustomize, manifests or command")
	}

	if c.Command != nil && len(c.Command) == 0 {
		return errors.New("command is empty")
	}

	if c.PostRender != nil && len(c.PostRender) == 0 {
		return errors.New("postRender is empty")
	}

	if c.Helm == nil {
		return nil
	}

	if c.Helm.Chart == "" {
		return errors.New("helm.chart is missing")
	}

	if c.Helm.Repo == "" {
		if c.Helm.Version != "" {
			return errors.New("helm.version needs helm.repo: a local chart has its version in Chart.yaml")
		}

		return nil
	}

	if !strings.HasPrefix(c.Helm.Repo, "oci://") && !strings.HasPrefix(c.Helm.Repo, "https://") && !strings.HasPrefix(c.Helm.Repo, "http://") {
		return fmt.Errorf("helm.repo %q: must start with https://, http:// or oci://", c.Helm.Repo)
	}

	if !versionRegex.MatchString(c.Helm.Version) {
		return fmt.Errorf("helm.version %q: a chart from a repository needs an exact version like 1.2.3", c.Helm.Version)
	}

	return nil
}
