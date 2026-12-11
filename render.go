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
	"sync"
	"time"

	"github.com/guettli/kubenorm/normalize"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// maxRounds limits how often a component is rendered again because the
// API versions of the CRDs changed.
const maxRounds = 5

// crdDir is where kubenorm writes the CRDs of a component.
const crdDir = "_cluster/apiextensions.k8s.io_CustomResourceDefinition"

// renderOptions are the options of the render command.
type renderOptions struct {
	configPath string
	clusters   []string // empty: all
	components []string // empty: all
	jobs       int
	check      bool
	diff       bool // with check: print a unified diff to stdout
	verbose    bool
	cacheDir   string
	stdout     io.Writer
	stderr     io.Writer
}

// renderer holds what all clusters share.
type renderer struct {
	cfg      *Config
	baseDir  string // absolute directory of the config file
	outDir   string // absolute
	normOpts *normalize.Options
	charts   *chartCache
	jobs     *semaphore.Weighted
	// only lists the components to render; empty: all. The others keep
	// their last render, and their CRDs come from it.
	only     []string
	verbose  bool
	stderr   io.Writer
	stderrMu sync.Mutex
}

// unit is one component of one cluster.
type unit struct {
	cluster   string
	name      string
	component Component

	// apiVersions were passed to the sources in the last render.
	apiVersions []string
	rendered    bool
	// raw is the parsed output of the sources, not normalized.
	raw []normalize.Resource
}

var errDifferences = errors.New("differences found")

// renderAll renders the clusters of the config and writes them to the
// output directory, or with check compares them with it.
func renderAll(ctx context.Context, opts renderOptions) error {
	configPath, err := filepath.Abs(opts.configPath)
	if err != nil {
		return fmt.Errorf("config path: %w", err)
	}

	cacheDir, err := filepath.Abs(opts.cacheDir)
	if err != nil {
		return fmt.Errorf("cache directory: %w", err)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	r := &renderer{
		cfg:     cfg,
		baseDir: filepath.Dir(configPath),
		charts:  newChartCache(cacheDir),
		jobs:    semaphore.NewWeighted(int64(opts.jobs)),
		only:    opts.components,
		verbose: opts.verbose,
		stderr:  opts.stderr,
	}
	r.outDir = filepath.Join(r.baseDir, cfg.OutDir)

	for _, name := range cfg.unusedComponents() {
		fmt.Fprintf(opts.stderr, "Warning: component %q is not used by any cluster\n", name)
	}

	clusters, err := selectClusters(cfg, opts.clusters)
	if err != nil {
		return err
	}

	err = checkComponentNames(cfg, clusters, opts.components)
	if err != nil {
		return err
	}

	r.normOpts, err = r.normalizeOptions()
	if err != nil {
		return err
	}

	result, err := r.renderClusters(ctx, clusters)
	if err != nil {
		return err
	}

	var stale []string

	if len(r.only) == 0 {
		stale, err = staleDirs(r.outDir, cfg, clusters, len(opts.clusters) == 0)
		if err != nil {
			return err
		}
	}

	return finish(r.outDir, result, stale, opts)
}

// finish writes the result, or with --check compares it with outDir.
func finish(outDir string, result map[string]normalize.Rendered, stale []string, opts renderOptions) error {
	err := checkOwnFiles(outDir, result, stale)

	if opts.check {
		// --check lists the files anyway; say why render would fail.
		if err != nil {
			fmt.Fprintf(opts.stderr, "Note: render would fail: %v\n", err)
		}

		var diffOut io.Writer
		if opts.diff {
			diffOut = opts.stdout
		}

		return check(outDir, result, stale, opts.stderr, diffOut)
	}

	if err != nil {
		return err
	}

	return write(outDir, result, stale)
}

// checkOwnFiles refuses to replace or remove a directory with a file that
// kubermp did not write.
func checkOwnFiles(outDir string, result map[string]normalize.Rendered, stale []string) error {
	for _, d := range slices.Sorted(maps.Keys(result)) {
		f, err := foreignFile(outDir, d, result[d])
		if err != nil {
			return err
		}

		if f != "" {
			return fmt.Errorf("refusing to replace %s: %s was not written by kubermp; delete it, or move it out of the cluster and component directories", d, f)
		}
	}

	for _, d := range stale {
		f, err := foreignFile(outDir, d, nil)
		if err != nil {
			return err
		}

		if f != "" {
			return fmt.Errorf("refusing to remove %s: it is no longer in the config, but %s was not written by kubermp; delete it, or delete the kubermp files in %s to keep the directory", d, f, d)
		}
	}

	return nil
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

	return slices.Compact(slices.Sorted(slices.Values(names))), nil
}

func (r *renderer) normalizeOptions() (*normalize.Options, error) {
	files := make([]string, 0, len(r.cfg.Kubenorm.Config))
	for _, f := range r.cfg.Kubenorm.Config {
		files = append(files, abs(r.baseDir, f))
	}

	cfg, err := normalize.LoadConfig(true, files...)
	if err != nil {
		return nil, fmt.Errorf("kubenorm config: %w", err)
	}

	return &normalize.Options{Config: cfg, SkipOwned: r.cfg.Kubenorm.SkipOwned}, nil
}

// renderClusters renders the clusters in parallel. The components of all
// clusters share the --jobs limit.
func (r *renderer) renderClusters(ctx context.Context, clusters []string) (map[string]normalize.Rendered, error) {
	g, ctx := errgroup.WithContext(ctx)
	results := make([]map[string]normalize.Rendered, len(clusters))

	for i, cluster := range clusters {
		g.Go(func() error {
			rendered, err := r.renderCluster(ctx, cluster)
			results[i] = rendered

			return err
		})
	}

	err := g.Wait()
	if err != nil {
		return nil, err //nolint:wrapcheck // the errors carry cluster and component
	}

	all := map[string]normalize.Rendered{} // cluster/component -> files
	for _, res := range results {
		maps.Copy(all, res)
	}

	return all, nil
}

// renderCluster renders all components of a cluster. Every component sees
// the API versions of the CRDs of all other components, so a component is
// rendered again if they change, until they are stable.
func (r *renderer) renderCluster(ctx context.Context, cluster string) (map[string]normalize.Rendered, error) {
	components, err := r.cfg.clusterComponents(cluster)
	if err != nil {
		return nil, err
	}

	units := r.selectUnits(cluster, components)
	if len(units) == 0 {
		return map[string]normalize.Rendered{}, nil // none of r.only
	}

	// Before the first round, the CRDs of the last render tell the API
	// versions, so usually one round is enough.
	crds := committedCRDs(filepath.Join(r.outDir, cluster), components)
	committed := maps.Clone(crds)
	c := r.cfg.Clusters[cluster]

	for round := 1; ; round++ {
		todo := make([]*unit, 0, len(units))

		for _, u := range units {
			if !u.rendered || u.component.usesAPIVersions() && !slices.Equal(u.apiVersions, apiVersionsFor(c, crds, u.name)) {
				todo = append(todo, u)
			}
		}

		if len(todo) == 0 {
			break
		}

		if round > maxRounds {
			return nil, fmt.Errorf("cluster %q: the API versions of the CRDs do not get stable after %d rounds (components %s)", cluster, maxRounds, unitNames(todo))
		}

		err := r.renderUnits(ctx, todo, crds, c, round)
		if err != nil {
			return nil, err
		}

		for _, u := range units {
			crds[u.name] = onlyCRDs(u.raw)
		}
	}

	if len(r.only) > 0 {
		r.warnNotRendered(cluster, components, committed, crds)
	}

	return r.normalizeCluster(cluster, units, crds)
}

// selectUnits returns the units of the components to render.
func (r *renderer) selectUnits(cluster string, components map[string]Component) []*unit {
	units := make([]*unit, 0, len(components))

	for _, name := range slices.Sorted(maps.Keys(components)) {
		if len(r.only) == 0 || slices.Contains(r.only, name) {
			units = append(units, &unit{cluster: cluster, name: name, component: components[name]})
		}
	}

	return units
}

// checkComponentNames fails if a name of --component is in none of the
// clusters.
func checkComponentNames(cfg *Config, clusters, names []string) error {
	for _, n := range names {
		found := slices.ContainsFunc(clusters, func(c string) bool {
			_, ok := cfg.Clusters[c].Components[n]
			return ok
		})
		if !found {
			return fmt.Errorf("--component: %q is in none of the clusters %s", n, strings.Join(clusters, ", "))
		}
	}

	return nil
}

// warnNotRendered warns, with --component, about the components that were
// not rendered but should be: they have no render yet, so the others miss
// their CRDs, or the API versions they see have changed.
func (r *renderer) warnNotRendered(cluster string, components map[string]Component, before, after map[string][]normalize.Resource) {
	c := r.cfg.Clusters[cluster]

	for _, name := range slices.Sorted(maps.Keys(components)) {
		if slices.Contains(r.only, name) {
			continue
		}

		_, err := os.Stat(filepath.Join(r.outDir, cluster, name))

		switch {
		case err != nil:
			r.log(cluster+"/"+name, "Warning: not rendered yet, so the others do not see its CRDs; render it too")
		case components[name].usesAPIVersions() &&
			!slices.Equal(apiVersionsFor(c, before, name), apiVersionsFor(c, after, name)):
			r.log(cluster+"/"+name, "Warning: the API versions it sees have changed; render it too")
		}
	}
}

func (r *renderer) renderUnits(ctx context.Context, todo []*unit, crds map[string][]normalize.Resource, c Cluster, round int) error {
	g, ctx := errgroup.WithContext(ctx)

	for _, u := range todo {
		apiVersions := apiVersionsFor(c, crds, u.name)

		g.Go(func() error {
			err := r.jobs.Acquire(ctx, 1)
			if err != nil {
				return fmt.Errorf("cluster %q, component %q: %w", u.cluster, u.name, err)
			}
			defer r.jobs.Release(1)

			start := time.Now()
			env := unitEnv{
				baseDir:     r.baseDir,
				cluster:     u.cluster,
				component:   u.name,
				kubeVersion: c.KubeVersion,
				apiVersions: apiVersions,
				charts:      r.charts,
				log:         r.log,
				verbose:     r.verbose,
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

			if r.verbose {
				r.log(u.cluster+"/"+u.name, fmt.Sprintf("rendered %d resources in %.1fs (round %d)", len(raw), time.Since(start).Seconds(), round))
			}

			return nil
		})
	}

	return g.Wait() //nolint:wrapcheck // the errors carry cluster and component
}

// log writes msg to stderr, every line prefixed with CLUSTER/COMPONENT.
func (r *renderer) log(prefix, msg string) {
	r.stderrMu.Lock()
	defer r.stderrMu.Unlock()

	for line := range strings.Lines(msg) {
		fmt.Fprintf(r.stderr, "%s: %s", prefix, line)

		if !strings.HasSuffix(line, "\n") {
			fmt.Fprintln(r.stderr)
		}
	}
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
		dir := filepath.Join(clusterDir, name, filepath.FromSlash(crdDir))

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
func (r *renderer) normalizeCluster(cluster string, units []*unit, crds map[string][]normalize.Resource,
) (map[string]normalize.Rendered, error) {
	var all []normalize.Resource
	for _, name := range slices.Sorted(maps.Keys(crds)) {
		all = append(all, crds[name]...)
	}

	// Process changes the resources in place: the CRDs that all components
	// know must not change while a component is normalized.
	withCRDs := r.normOpts.WithCRDs(normalize.CloneResources(all))

	result := map[string]normalize.Rendered{}

	var processed []normalize.Resource

	for _, u := range units {
		opts := *withCRDs
		opts.AddNamespaceIfMissing = u.component.Namespace

		kept, skipped, err := opts.ProcessSkipped(u.raw)
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, u.name, err)
		}

		err = r.reportSkipped(u, skipped)
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, u.name, err)
		}

		err = r.checkResources(kept)
		if err != nil {
			return nil, fmt.Errorf("cluster %q, component %q: %w", cluster, u.name, err)
		}

		processed = append(processed, kept...)

		rendered, err := normalize.Render(kept, headerPrefix+", component "+u.name+". Do not edit.")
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

// reportSkipped prints, with --verbose, the resources that kubenorm drops
// (Pods, Events, skip rules of the config, ...). SOPS-encrypted documents are an error:
// normalizing them would break their MAC.
func (r *renderer) reportSkipped(u *unit, skipped []normalize.Skipped) error {
	for _, s := range skipped {
		res := s.Resource
		if res.SOPSEncrypted {
			return fmt.Errorf("%s is SOPS-encrypted: kubermp cannot normalize it; apply encrypted files from outside the output directory", res.RelPath())
		}

		if r.verbose {
			r.log(u.cluster+"/"+u.name, "skipped "+res.RelPath()+": "+s.String())
		}
	}

	return nil
}

// checkResources rejects an empty component (an empty directory would make
// the GitOps tool delete everything it applied before) and Secrets.
func (r *renderer) checkResources(resources []normalize.Resource) error {
	if len(resources) == 0 {
		return errors.New("renders no resources; remove it from the cluster if that is intended")
	}

	if r.cfg.AllowSecrets {
		return nil
	}

	var secrets []string

	for _, res := range resources {
		u := res.Unstructured()
		if u.GetAPIVersion() == "v1" && u.GetKind() == "Secret" {
			secrets = append(secrets, res.RelPath())
		}
	}

	if len(secrets) > 0 {
		return fmt.Errorf("renders Secrets, which do not belong in git (set allowSecrets: true to allow them): %s", strings.Join(secrets, ", "))
	}

	return nil
}

func unitNames(units []*unit) string {
	names := make([]string, 0, len(units))
	for _, u := range units {
		names = append(names, u.name)
	}

	return strings.Join(names, ", ")
}

// abs resolves p relative to dir.
func abs(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}

	return filepath.Join(dir, p)
}
