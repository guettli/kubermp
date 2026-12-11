package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// unitEnv describes the cluster and component that a source is rendered for.
type unitEnv struct {
	baseDir     string // absolute directory of the config file
	cluster     string
	component   string
	kubeVersion string
	apiVersions []string
	charts      *chartCache
	// log receives the stderr of successful commands.
	log func(prefix, msg string)
	// verbose also logs optional values files that do not exist.
	verbose bool
}

// renderSources renders all sources of a component, concatenated as one
// YAML stream, piped through PostRender and PostRenderKustomize.
func renderSources(ctx context.Context, env unitEnv, c Component) ([]byte, error) {
	var docs [][]byte

	if c.Helm != nil {
		out, err := renderHelm(ctx, env, c)
		if err != nil {
			return nil, err
		}

		docs = append(docs, out)
	}

	if c.Kustomize != "" {
		out, err := runCommand(ctx, env, c, nil, "kustomize", "build", abs(env.baseDir, c.Kustomize))
		if err != nil {
			return nil, err
		}

		docs = append(docs, out)
	}

	if len(c.Manifests) > 0 {
		out, err := readManifests(env, c.Manifests)
		if err != nil {
			return nil, err
		}

		docs = append(docs, out...)
	}

	if len(c.Command) > 0 {
		out, err := runCommand(ctx, env, c, nil, c.Command[0], c.Command[1:]...)
		if err != nil {
			return nil, err
		}

		docs = append(docs, out)
	}

	stream := joinDocuments(docs)

	if len(c.PostRender) > 0 {
		var err error

		stream, err = runCommand(ctx, env, c, stream, c.PostRender[0], c.PostRender[1:]...)
		if err != nil {
			return nil, err
		}
	}

	if c.PostRenderKustomize != "" {
		return postRenderKustomize(ctx, env, c, stream)
	}

	return stream, nil
}

func renderHelm(ctx context.Context, env unitEnv, c Component) ([]byte, error) {
	h := c.Helm

	chart := abs(env.baseDir, h.Chart)

	if h.Repo != "" {
		var err error

		chart, err = env.charts.get(ctx, h.Repo, h.Chart, h.Version)
		if err != nil {
			return nil, err
		}
	}

	release := h.Release
	if release == "" {
		release = env.component
	}

	// Test hooks are not part of the desired state; --skip-tests=false in
	// helm.args brings them back.
	args := []string{"template", release, chart, "--skip-tests"}

	if c.Namespace != "" {
		args = append(args, "--namespace", c.Namespace)
	}

	for _, v := range h.Values {
		args = append(args, "--values", abs(env.baseDir, v))
	}

	for _, v := range h.OptionalValues {
		path := abs(env.baseDir, v)

		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			if env.verbose && env.log != nil {
				env.log(env.cluster+"/"+env.component, "optional values file does not exist: "+v)
			}

			continue
		}

		args = append(args, "--values", path)
	}

	if env.kubeVersion != "" {
		args = append(args, "--kube-version", env.kubeVersion)
	}

	if len(env.apiVersions) > 0 {
		args = append(args, "--api-versions", strings.Join(env.apiVersions, ","))
	}

	args = append(args, h.Args...)

	return runCommand(ctx, env, c, nil, "helm", args...)
}

// postRenderKustomize builds the kustomization file with the rendered YAML
// as its only resource. Its directory is copied, so it can reference patch
// files in it.
func postRenderKustomize(ctx context.Context, env unitEnv, c Component, stream []byte) ([]byte, error) {
	file := abs(env.baseDir, c.PostRenderKustomize)

	out, err := buildPostRenderKustomize(ctx, env, c, file, stream)
	if err != nil {
		return nil, fmt.Errorf("postRenderKustomize %s: %w", c.PostRenderKustomize, err)
	}

	return out, nil
}

const renderedFile = "kubermp-rendered.yaml"

// copyDir copies the regular files below src to dst, without hidden
// directories such as .git.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error { //nolint:wrapcheck // wrapped by the caller
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err //nolint:wrapcheck // wrapped by the caller
		}

		if e.IsDir() {
			if rel != "." && isHidden(e.Name()) {
				return filepath.SkipDir
			}

			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}

		if !e.Type().IsRegular() {
			return nil
		}

		data, err := os.ReadFile(p) //nolint:gosec // p comes from WalkDir below src
		if err != nil {
			return err //nolint:wrapcheck // wrapped by the caller
		}

		return os.WriteFile(filepath.Join(dst, rel), data, 0o600) //nolint:gosec // rel comes from WalkDir below src
	})
}

func buildPostRenderKustomize(ctx context.Context, env unitEnv, c Component, file string, stream []byte) ([]byte, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}

	var kustomization map[string]any

	err = yaml.Unmarshal(data, &kustomization)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}

	if kustomization == nil {
		kustomization = map[string]any{}
	}

	if _, ok := kustomization["resources"]; ok {
		return nil, errors.New("must not set resources: kubermp adds the rendered YAML as the only resource")
	}

	kustomization["resources"] = []string{renderedFile}

	dir, err := os.MkdirTemp("", "kubermp-kustomize-")
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}
	defer os.RemoveAll(dir)

	err = copyDir(filepath.Dir(file), dir)
	if err != nil {
		return nil, err
	}

	data, err = yaml.Marshal(kustomization)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}

	for _, name := range []string{"kustomization.yml", "Kustomization"} {
		_ = os.Remove(filepath.Join(dir, name))
	}

	for name, content := range map[string][]byte{renderedFile: stream, "kustomization.yaml": data} {
		err = os.WriteFile(filepath.Join(dir, name), content, 0o600)
		if err != nil {
			return nil, err //nolint:wrapcheck // wrapped by the caller
		}
	}

	return runCommand(ctx, env, c, nil, "kustomize", "build", dir)
}

// readManifests reads files and directories (recursive, *.yaml and *.yml),
// each document stream on its own.
func readManifests(env unitEnv, paths []string) ([][]byte, error) {
	var docs [][]byte

	for _, p := range paths {
		files, err := yamlFiles(abs(env.baseDir, p))
		if err != nil {
			return nil, err
		}

		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("read manifest: %w", err)
			}

			docs = append(docs, data)
		}
	}

	return docs, nil
}

func yamlFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("manifests: %w", err)
	}

	if !info.IsDir() {
		return []string{path}, nil
	}

	var files []string

	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		ext := strings.ToLower(filepath.Ext(p))
		if !d.IsDir() && (ext == yamlExt || ext == ".yml") {
			files = append(files, p)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("manifests: %w", err)
	}

	slices.Sort(files)

	return files, nil
}

// joinDocuments concatenates YAML streams. A stream may lack the final
// newline or start with "---"; both are fine for the YAML reader.
func joinDocuments(docs [][]byte) []byte {
	var b bytes.Buffer

	for _, d := range docs {
		b.WriteString("---\n")
		b.Write(d)

		if len(d) > 0 && d[len(d)-1] != '\n' {
			b.WriteByte('\n')
		}
	}

	return b.Bytes()
}

// runCommand runs a command in the directory of the config file and
// returns its stdout. The environment tells a script which cluster and component it renders.
func runCommand(ctx context.Context, env unitEnv, c Component, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = env.baseDir
	// Kill the children of a script too, and do not wait long for them to
	// close stdout: a failed component should stop the render at once.
	killProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second

	cmd.Env = append(os.Environ(),
		"KUBERMP_CLUSTER="+env.cluster,
		"KUBERMP_COMPONENT="+env.component,
		"KUBERMP_NAMESPACE="+c.Namespace,
		"KUBERMP_KUBE_VERSION="+env.kubeVersion,
		"KUBERMP_API_VERSIONS="+strings.Join(env.apiVersions, ","),
		"KUBERMP_CACHE_DIR="+env.charts.dir,
	)

	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("%s: %w\n%s", quoteCommand(name, shortArgs(args)), err, strings.TrimSpace(stderr.String()))
	}

	if stderr.Len() > 0 && env.log != nil {
		env.log(env.cluster+"/"+env.component, stderr.String())
	}

	return stdout.Bytes(), nil
}

// quoteCommand returns the command line for error messages.
func quoteCommand(name string, args []string) string {
	quoted := make([]string, 0, 1+len(args))
	quoted = append(quoted, name)

	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$;&|<>*?()") {
			a = strconv.Quote(a)
		}

		quoted = append(quoted, a)
	}

	return strings.Join(quoted, " ")
}

// shortArgs replaces the value of --api-versions, which can be hundreds of
// entries long, in error messages.
func shortArgs(args []string) []string {
	short := slices.Clone(args)

	for i := range len(short) - 1 {
		if short[i] == "--api-versions" {
			short[i+1] = fmt.Sprintf("<%d API versions>", strings.Count(short[i+1], ",")+1)
		}
	}

	return short
}
