package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/guettli/kubenorm/normalize"
	"golang.org/x/sync/errgroup"
)

// maxRounds limits how often a component is rendered again because the
// API versions of the CRDs changed.
const maxRounds = 5

// renderOptions are the options of the render command.
type renderOptions struct {
	configPath string
	clusters   []string // empty: all
	jobs       int
	check      bool
	cacheDir   string
	stderr     io.Writer
}

// unit is one component of one cluster.
type unit struct {
	cluster   string
	name      string
	component Component

	// apiVersions were passed to helm in the last render, nil before.
	apiVersions []string
	rendered    bool
	// raw is the parsed output of the sources, not normalized.
	raw []normalize.Resource
}

var errDifferences = errors.New("differences found")

// renderAll renders the clusters of the config and writes them to the
// output directory, or with check compares them with it.
func renderAll(ctx context.Context, opts renderOptions) error {
	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	baseDir := filepath.Dir(opts.configPath)
	outDir := filepath.Join(baseDir, cfg.OutDir)

	clusters, err := selectClusters(cfg, opts.clusters)
	if err != nil {
		return err
	}

	normOpts, err := normalizeOptions(baseDir, cfg.Kubenorm)
	if err != nil {
		return err
	}

	charts := newChartCache(opts.cacheDir)
	result := map[string]normalize.Rendered{} // cluster/component -> files

	for _, cluster := range clusters {
		rendered, err := renderCluster(ctx, cfg, cluster, baseDir, outDir, normOpts, charts, opts.jobs)
		if err != nil {
			return err
		}

		maps.Copy(result, rendered)
	}

	stale, err := staleDirs(outDir, cfg, clusters, len(opts.clusters) == 0)
	if err != nil {
		return err
	}

	if opts.check {
		return check(outDir, result, stale, opts.stderr)
	}

	return write(outDir, result, stale)
}

func selectClusters(cfg *Config, names []string) ([]string, error) {
	if len(names) == 0 {
		return slices.Sorted(maps.Keys(cfg.Clusters)), nil
	}

	for _, n := range names {
		if _, ok := cfg.Clusters[n]; !ok {
			return nil, fmt.Errorf("unknown cluster %q", n)
		}
	}

	return slices.Sorted(slices.Values(slices.Compact(slices.Sorted(slices.Values(names))))), nil
}

func normalizeOptions(baseDir string, k KubenormConfig) (*normalize.Options, error) {
	files := make([]string, 0, len(k.Config))
	for _, f := range k.Config {
		files = append(files, filepath.Join(baseDir, f))
	}

	cfg, err := normalize.LoadConfig(true, files...)
	if err != nil {
		return nil, fmt.Errorf("kubenorm config: %w", err)
	}

	return &normalize.Options{Config: cfg, SkipOwned: k.SkipOwned}, nil
}

// renderCluster renders all components of a cluster. Charts see the API
// versions of the CRDs of all other components, so a component is rendered
// again if they change, until they are stable.
func renderCluster(ctx context.Context, cfg *Config, cluster, baseDir, outDir string,
	normOpts *normalize.Options, charts *chartCache, jobs int,
) (map[string]normalize.Rendered, error) {
	components, err := cfg.clusterComponents(cluster)
	if err != nil {
		return nil, err
	}

	units := make([]*unit, 0, len(components))
	for _, name := range slices.Sorted(maps.Keys(components)) {
		units = append(units, &unit{cluster: cluster, name: name, component: components[name]})
	}

	// Before the first round, the CRDs of the last render tell the API
	// versions, so usually one round is enough.
	crds := committedCRDs(filepath.Join(outDir, cluster), components)

	c := cfg.Clusters[cluster]

	for round := 1; ; round++ {
		todo := make([]*unit, 0, len(units))

		for _, u := range units {
			if !u.rendered || (u.component.Helm != nil && !slices.Equal(u.apiVersions, apiVersionsFor(c, crds, u.name))) {
				todo = append(todo, u)
			}
		}

		if len(todo) == 0 {
			break
		}

		if round > maxRounds {
			return nil, fmt.Errorf("cluster %q: the API versions of the CRDs do not get stable after %d rounds (components %s)", cluster, maxRounds, unitNames(todo))
		}

		err := renderUnits(ctx, todo, crds, c, baseDir, charts, jobs)
		if err != nil {
			return nil, err
		}

		for _, u := range units {
			crds[u.name] = onlyCRDs(u.raw)
		}
	}

	return normalizeCluster(cluster, units, crds, normOpts)
}

func renderUnits(ctx context.Context, todo []*unit, crds map[string][]normalize.Resource, c Cluster,
	baseDir string, charts *chartCache, jobs int,
) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(jobs)

	for _, u := range todo {
		apiVersions := apiVersionsFor(c, crds, u.name)

		g.Go(func() error {
			env := unitEnv{
				baseDir:     baseDir,
				cluster:     u.cluster,
				component:   u.name,
				kubeVersion: c.KubeVersion,
				apiVersions: apiVersions,
				charts:      charts,
			}

			out, err := renderSources(ctx, env, u.component)
			if err != nil {
				return fmt.Errorf("cluster %q, component %q: %w", u.cluster, u.name, err)
			}

			raw, err := normalize.ParseYAML(out, u.cluster+"/"+u.name)
			if err != nil {
				return fmt.Errorf("cluster %q, component %q: %w", u.cluster, u.name, err)
			}

			u.raw = raw
			u.apiVersions = apiVersions
			u.rendered = true

			return nil
		})
	}

	return g.Wait() //nolint:wrapcheck // the errors carry cluster and component
}

// apiVersionsFor returns the API versions a component sees: those of the
// cluster config and of the CRDs of all other components. Not its own: a
// chart that renders its CRD only if the API is missing would otherwise
// flip between two results.
func apiVersionsFor(c Cluster, crds map[string][]normalize.Resource, component string) []string {
	var others []normalize.Resource

	for name, list := range crds {
		if name != component {
			others = append(others, list...)
		}
	}

	versions := append(slices.Clone(c.APIVersions), normalize.CRDAPIVersions(others)...)
	slices.Sort(versions)

	return slices.Compact(versions)
}

func onlyCRDs(resources []normalize.Resource) []normalize.Resource {
	var crds []normalize.Resource

	for _, r := range resources {
		u := r.Unstructured()
		if u.GetKind() == "CustomResourceDefinition" && strings.HasPrefix(u.GetAPIVersion(), "apiextensions.k8s.io/") {
			crds = append(crds, r)
		}
	}

	return crds
}

// committedCRDs reads the CRDs of the last render of a cluster, per
// component. Components that are no longer in the config are ignored.
func committedCRDs(clusterDir string, components map[string]Component) map[string][]normalize.Resource {
	crds := map[string][]normalize.Resource{}

	for name := range components {
		dir := filepath.Join(clusterDir, name)

		_, err := os.Stat(dir)
		if err != nil {
			continue
		}

		// Only a hint: a broken file costs one more round, not the render.
		resources, err := normalize.ReadPaths([]string{dir}, nil)
		if err == nil {
			crds[name] = onlyCRDs(resources)
		}
	}

	return crds
}

// normalizeCluster normalizes the output of every component with the CRDs
// of the whole cluster and rejects resources that two components render.
func normalizeCluster(cluster string, units []*unit, crds map[string][]normalize.Resource,
	normOpts *normalize.Options,
) (map[string]normalize.Rendered, error) {
	var all []normalize.Resource
	for _, name := range slices.Sorted(maps.Keys(crds)) {
		all = append(all, crds[name]...)
	}

	// Process changes the resources in place: the CRDs that all components
	// know must not change while a component is normalized.
	withCRDs := normOpts.WithCRDs(normalize.CloneResources(all))

	result := map[string]normalize.Rendered{}

	var processed []normalize.Resource

	for _, u := range units {
		opts := *withCRDs
		opts.AddNamespaceIfMissing = u.component.Namespace

		kept, err := opts.Process(u.raw)
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, u.name, err)
		}

		processed = append(processed, kept...)

		rendered, err := normalize.Render(kept, "Rendered by kubermp, component "+u.name+". Do not edit.")
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, u.name, err)
		}

		result[filepath.Join(cluster, u.name)] = rendered
	}

	dups := normalize.Duplicates(processed)
	if len(dups) > 0 {
		var b strings.Builder

		for _, d := range dups {
			fmt.Fprintf(&b, "\n  %s: %s", d.Path, strings.Join(d.Sources, ", "))
		}

		return nil, fmt.Errorf("cluster %q: resources rendered by more than one component:%s", cluster, b.String())
	}

	return result, nil
}

func unitNames(units []*unit) string {
	names := make([]string, 0, len(units))
	for _, u := range units {
		names = append(names, u.name)
	}

	return strings.Join(names, ", ")
}
