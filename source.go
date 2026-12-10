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
	baseDir     string // directory of the config file
	cluster     string
	component   string
	kubeVersion string
	apiVersions []string
	charts      *chartCache
}

// renderSources renders all sources of a component, concatenated as one
// YAML stream, piped through PostRender.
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
		out, err := runCommand(ctx, env, c, nil, "kustomize", "build", env.abs(c.Kustomize))
		if err != nil {
			return nil, err
		}

		docs = append(docs, out)
	}

	if c.Manifests != nil {
		out, err := readManifests(env, c.Manifests)
		if err != nil {
			return nil, err
		}

		docs = append(docs, out...)
	}

	if c.Command != nil {
		out, err := runCommand(ctx, env, c, nil, c.Command[0], c.Command[1:]...)
		if err != nil {
			return nil, err
		}

		docs = append(docs, out)
	}

	stream := joinDocuments(docs)

	if c.PostRender == nil {
		return stream, nil
	}

	return runCommand(ctx, env, c, stream, c.PostRender[0], c.PostRender[1:]...)
}

func renderHelm(ctx context.Context, env unitEnv, c Component) ([]byte, error) {
	h := c.Helm

	chart := env.abs(h.Chart)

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
		args = append(args, "--values", env.abs(v))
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

// readManifests reads files and directories (recursive, *.yaml and *.yml),
// each document stream on its own.
func readManifests(env unitEnv, paths []string) ([][]byte, error) {
	var docs [][]byte

	for _, p := range paths {
		files, err := yamlFiles(env.abs(p))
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

		ext := filepath.Ext(p)
		if !d.IsDir() && (ext == ".yaml" || ext == ".yml") {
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
	)

	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return stdout.Bytes(), nil
}

func (e unitEnv) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}

	return filepath.Join(e.baseDir, p)
}
