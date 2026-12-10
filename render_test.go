package main

import (
	"bytes"
	"context"
	"flag"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "update testdata/golden")

// copyProject copies testdata/project to a temporary directory and returns
// the path of its config file.
func copyProject(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	err := os.CopyFS(dir, os.DirFS("testdata/project"))
	if err != nil {
		t.Fatal(err)
	}

	// CopyFS drops the executable bit.
	err = os.Chmod(filepath.Join(dir, "scripts", "configmap.sh"), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Join(dir, "kubermp.yaml")
}

func runKubermp(t *testing.T, args ...string) (int, string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	args = append(args, "--cache-dir", t.TempDir())
	code := run(context.Background(), args, &stdout, &stderr)

	return code, stdout.String() + stderr.String()
}

func TestRender_Golden(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	out := filepath.Join(filepath.Dir(cfg), "zz_rendered")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	got := readFiles(t, out)
	golden := filepath.Join("testdata", "golden")

	if *update {
		err := os.RemoveAll(golden)
		if err != nil {
			t.Fatal(err)
		}

		err = os.CopyFS(golden, os.DirFS(out))
		if err != nil {
			t.Fatal(err)
		}
	}

	want := readFiles(t, golden)
	if !maps.EqualFunc(got, want, func(a, b string) bool { return a == b }) {
		for _, f := range slices.Sorted(maps.Keys(got)) {
			if got[f] != want[f] {
				t.Errorf("%s:\n%s\nwant:\n%s", f, got[f], want[f])
			}
		}

		for f := range want {
			if _, ok := got[f]; !ok {
				t.Errorf("missing: %s", f)
			}
		}

		t.Fatal("output differs from testdata/golden, run go test -update")
	}

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 0 {
		t.Fatalf("check after render: exit %d: %s", code, output)
	}
}

func readFiles(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}
	root := os.DirFS(dir)

	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := fs.ReadFile(root, p)
		files[p] = string(data)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return files
}

func TestRender_CheckAndStale(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	out := filepath.Join(filepath.Dir(cfg), "zz_rendered")

	code, output := runKubermp(t, "render", "-c", cfg, "--check")
	if code != 1 || !strings.Contains(output, "missing: a/app/demo/apps_Deployment/app.yaml") {
		t.Fatalf("check before render: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	// A changed file, a file of a deleted resource, a removed component and
	// a removed cluster.
	writeFile(t, filepath.Join(out, "a/app/demo/apps_Deployment/app.yaml"), "changed\n")
	writeFile(t, filepath.Join(out, "a/app/demo/ConfigMap/old.yaml"), "old\n")
	writeFile(t, filepath.Join(out, "a/removed/demo/ConfigMap/x.yaml"), "x\n")
	writeFile(t, filepath.Join(out, "gone/c/demo/ConfigMap/x.yaml"), "x\n")
	// Files next to the component directories are not touched.
	writeFile(t, filepath.Join(out, "a/kustomization.yaml"), "resources: []\n")

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	for _, want := range []string{
		"changed: a/app/demo/apps_Deployment/app.yaml",
		"stale: a/app/demo/ConfigMap/old.yaml",
		"stale: a/removed/",
		"stale: gone/",
	} {
		if code != 1 || !strings.Contains(output, want) {
			t.Fatalf("expected exit 1 and %q, got %d: %s", want, code, output)
		}
	}

	// --cluster renders one cluster and leaves other clusters alone.
	code, output = runKubermp(t, "render", "-c", cfg, "--check", "--cluster", "b")
	if code != 0 {
		t.Fatalf("check of cluster b: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	for _, gone := range []string{"a/app/demo/ConfigMap/old.yaml", "a/removed", "gone"} {
		_, err := os.Stat(filepath.Join(out, gone))
		if err == nil {
			t.Errorf("%s was not removed", gone)
		}
	}

	_, err := os.Stat(filepath.Join(out, "a/kustomization.yaml"))
	if err != nil {
		t.Errorf("a/kustomization.yaml was removed: %v", err)
	}

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 0 {
		t.Fatalf("check after render: exit %d: %s", code, output)
	}
}

func TestRender_RefusesToRemoveOtherFiles(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	notes := filepath.Join(filepath.Dir(cfg), "zz_rendered", "a", "app", "notes.txt")
	writeFile(t, notes, "mine\n")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "refusing to remove") {
		t.Fatalf("exit %d: %s", code, output)
	}

	_, err := os.Stat(notes)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRender_Duplicates(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	writeFile(t, cfg, `
components:
  one:
    manifests: [manifests/operator]
  two:
    manifests: [manifests/operator]
clusters:
  a:
    components: {one: {}, two: {}}
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "_cluster/apiextensions.k8s.io_CustomResourceDefinition/widgets.example.com.yaml: a/one, a/two") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

func TestRender_CommandFails(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	writeFile(t, cfg, `
clusters:
  a:
    components:
      broken:
        command: [sh, -c, "echo oops >&2; exit 3"]
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, `cluster "a", component "broken"`) || !strings.Contains(output, "oops") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}
