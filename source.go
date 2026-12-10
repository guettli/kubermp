package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// unitEnv describes the unit that a source is rendered for.
type unitEnv struct {
	baseDir     string // absolute directory of the config file
	cluster     string
	component   string
	kubeVersion string
	apiVersions []string
	charts      *chartCache
	// warn receives the stderr of successful commands.
	warn func(prefix, msg string)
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

	args := []string{"template", release, chart}

	if c.Namespace != "" {
		args = append(args, "--namespace", c.Namespace)
	}

	for _, v := range h.Values {
		args = append(args, "--values", abs(env.baseDir, v))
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
// as its only resource.
func postRenderKustomize(ctx context.Context, env unitEnv, c Component, stream []byte) ([]byte, error) {
	patch, err := os.ReadFile(abs(env.baseDir, c.PostRenderKustomize))
	if err != nil {
		return nil, fmt.Errorf("postRenderKustomize: %w", err)
	}

	dir, err := os.MkdirTemp("", "kubermp-kustomize-")
	if err != nil {
		return nil, fmt.Errorf("postRenderKustomize: %w", err)
	}
	defer os.RemoveAll(dir)

	kustomization := append([]byte("resources:\n  - rendered.yaml\n"), patch...)

	for name, data := range map[string][]byte{"rendered.yaml": stream, "kustomization.yaml": kustomization} {
		err = os.WriteFile(filepath.Join(dir, name), data, 0o600)
		if err != nil {
			return nil, fmt.Errorf("postRenderKustomize: %w", err)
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
// returns its stdout. The environment tells a script which unit it renders.
func runCommand(ctx context.Context, env unitEnv, c Component, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = env.baseDir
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
		return nil, fmt.Errorf("%s %s: %w\n%s", name, strings.Join(shortArgs(args), " "), err, strings.TrimSpace(stderr.String()))
	}

	if stderr.Len() > 0 && env.warn != nil {
		env.warn(env.cluster+"/"+env.component, stderr.String())
	}

	return stdout.Bytes(), nil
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
