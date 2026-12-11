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
	"time"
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

	if args[0] == "render" && !slices.Contains(args, "--cache-dir") {
		args = append(args, "--cache-dir", t.TempDir())
	}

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
	const old = "# Rendered by kubermp, component x. Do not edit.\nkind: ConfigMap\n"
	writeFile(t, filepath.Join(out, "a/app/demo/apps_Deployment/app.yaml"), old)
	writeFile(t, filepath.Join(out, "a/app/demo/ConfigMap/old.yaml"), old)
	writeFile(t, filepath.Join(out, "a/removed/demo/ConfigMap/x.yaml"), old)
	writeFile(t, filepath.Join(out, "gone/c/demo/ConfigMap/x.yaml"), old)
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

	// --check writes nothing, so it lists the file instead of refusing.
	code, output := runKubermp(t, "render", "-c", cfg, "--check")
	if code != 1 || !strings.Contains(output, "stale: a/app/notes.txt") {
		t.Fatalf("check: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "refusing to replace") {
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

	err = os.WriteFile(path, []byte(content), 0o600) //nolint:gosec // test helper
	if err != nil {
		t.Fatal(err)
	}
}

// A config path relative to the working directory, as in "kubermp render
// -c path/kubermp.yaml".
func TestRender_RelativeConfigPath(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	rel, err := filepath.Rel(wd, cfg)
	if err != nil {
		t.Fatal(err)
	}

	code, output := runKubermp(t, "render", "-c", rel)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}
}

// Directories of the user next to the component directories stay.
func TestRender_KeepsUserDirs(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	out := filepath.Join(filepath.Dir(cfg), "zz_rendered")
	own := []string{
		filepath.Join(out, "a", "flux-system", "gotk-sync.yaml"),
		filepath.Join(out, "docs", "notes.yaml"),
	}

	for _, f := range own {
		writeFile(t, f, "kind: Kustomization\n")
	}

	for range 2 {
		code, output := runKubermp(t, "render", "-c", cfg)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, output)
		}
	}

	for _, f := range own {
		_, err := os.Stat(f)
		if err != nil {
			t.Fatalf("own file removed: %v", err)
		}
	}

	code, output := runKubermp(t, "render", "-c", cfg, "--check")
	if code != 0 {
		t.Fatalf("check: exit %d: %s", code, output)
	}
}

// A command that uses KUBERMP_API_VERSIONS gets the final API versions, so
// a second render does not change anything.
func TestRender_CommandSeesAPIVersions(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	writeFile(t, cfg, `
clusters:
  a:
    components:
      operator:
        manifests: [manifests/operator]
      gen:
        namespace: demo
        command:
          - sh
          - -c
          - 'printf "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: apis}\ndata: {apis: \"%s\"}\n" "$KUBERMP_API_VERSIONS"'
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	data, err := os.ReadFile(filepath.Join(filepath.Dir(cfg), "zz_rendered/a/gen/demo/ConfigMap/apis.yaml"))
	if err != nil || !strings.Contains(string(data), "example.com/v1/Widget") {
		t.Fatalf("%v:\n%s", err, data)
	}

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 0 {
		t.Fatalf("check: exit %d: %s", code, output)
	}
}

// Two components that each render their CRD only if the other one's API
// is missing never get stable.
func TestRender_Oscillation(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	crd := func(kind string) string {
		return `printf "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {name: ` + strings.ToLower(kind) + `s.example.com}\nspec: {group: example.com, scope: Namespaced, names: {kind: ` + kind + `, plural: ` + strings.ToLower(kind) + `s}, versions: [{name: v1, served: true, storage: true}]}\n"`
	}
	writeFile(t, cfg, `
clusters:
  a:
    components:
      comp-x:
        command: [sh, -c, 'case "$KUBERMP_API_VERSIONS" in *Yak*) printf "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm-x, namespace: d}\n" ;; *) `+crd("Xen")+` ;; esac']
      comp-y:
        command: [sh, -c, 'case "$KUBERMP_API_VERSIONS" in *Xen*) printf "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm-y, namespace: d}\n" ;; *) `+crd("Yak")+` ;; esac']
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "do not get stable") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

func TestRender_Refuses(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ config, want string }{
		"secret": {`
clusters:
  a:
    components:
      s:
        command: [sh, -c, 'printf "apiVersion: v1\nkind: Secret\nmetadata: {name: s, namespace: d}\nstringData: {k: v}\n"']
`, "renders Secrets"},
		"empty": {`
clusters:
  a:
    components:
      e:
        command: ["true"]
`, "renders no resources"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := copyProject(t)
			writeFile(t, cfg, tc.config)

			code, output := runKubermp(t, "render", "-c", cfg)
			if code != 2 || !strings.Contains(output, tc.want) {
				t.Fatalf("exit %d: %s", code, output)
			}
		})
	}
}

// kubenorm options: own config files and skipOwned.
func TestRender_KubenormOptions(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)
	writeFile(t, filepath.Join(dir, "kubenorm.yaml"), "skipResources:\n  - kind: Service\n")
	writeFile(t, cfg, `
kubenorm:
  config: [kubenorm.yaml]
  skipOwned: true
clusters:
  a:
    components:
      k:
        manifests: [m.yaml]
`)
	writeFile(t, filepath.Join(dir, "m.yaml"), `apiVersion: v1
kind: Service
metadata: {name: s, namespace: d}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: owned
  namespace: d
  ownerReferences: [{apiVersion: v1, kind: ConfigMap, name: o, uid: "1"}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: kept, namespace: d}
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	got := readFiles(t, filepath.Join(dir, "zz_rendered"))
	if len(got) != 1 || got["a/k/d/ConfigMap/kept.yaml"] == "" {
		t.Fatalf("got %v", slices.Sorted(maps.Keys(got)))
	}
}

func TestRender_SkippedResources(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)
	writeFile(t, cfg, "clusters:\n  a:\n    components:\n      k:\n        manifests: [m.yaml]\n")
	writeFile(t, filepath.Join(dir, "m.yaml"), `apiVersion: v1
kind: Pod
metadata: {name: p, namespace: d}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: kept, namespace: d}
`)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 || strings.Contains(output, "skipped") {
		t.Fatalf("exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg, "-v")
	if code != 0 || !strings.Contains(output, "a/k: skipped d/Pod/p.yaml") {
		t.Fatalf("exit %d: %s", code, output)
	}

	writeFile(t, filepath.Join(dir, "m.yaml"), `apiVersion: v1
kind: Secret
metadata: {name: s, namespace: d}
data:
  k: ENC[AES256_GCM,data:x,iv:y,tag:z,type:str]
sops:
  mac: ENC[AES256_GCM,data:x,iv:y,tag:z,type:str]
  version: 3.9.0
`)

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "SOPS-encrypted") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

func TestRender_PostRenderKustomize(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)
	writeFile(t, cfg, "clusters:\n  a:\n    components:\n      k:\n        manifests: [m.yaml]\n        postRenderKustomize: patches/kustomization.yaml\n")
	writeFile(t, filepath.Join(dir, "m.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c, namespace: d}\ndata: {k: old}\n")
	// A leading "---" and patches next to the kustomization and below it.
	writeFile(t, filepath.Join(dir, "patches/kustomization.yaml"), "---\npatches:\n  - path: patch.yaml\n  - path: sub/patch.yaml\n")
	writeFile(t, filepath.Join(dir, "patches/patch.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c, namespace: d}\ndata: {k: new}\n")
	writeFile(t, filepath.Join(dir, "patches/sub/patch.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c, namespace: d}\ndata: {k2: sub}\n")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	data, err := os.ReadFile(filepath.Join(dir, "zz_rendered/a/k/d/ConfigMap/c.yaml"))
	if err != nil || !strings.Contains(string(data), "k: new") || !strings.Contains(string(data), "k2: sub") {
		t.Fatalf("%v: %s", err, data)
	}

	writeFile(t, filepath.Join(dir, "patches/kustomization.yaml"), "resources: [x.yaml]\n")

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "postRenderKustomize patches/kustomization.yaml: must not set resources") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

// A failed component stops the render, also if another one runs a long
// child process.
func TestRender_FailsFast(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	writeFile(t, cfg, `
clusters:
  a:
    components:
      slow:
        command: [sh, -c, "sleep 60; true"]
      broken:
        command: [sh, -c, "sleep 0.2; exit 1"]
`)

	start := time.Now()

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 2 || time.Since(start) > 20*time.Second {
		t.Fatalf("exit %d after %s: %s", code, time.Since(start), output)
	}
}

// Leftovers of an interrupted render, a .DS_Store and CRLF line endings
// (git on Windows) do not get in the way.
func TestRender_Robust(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	out := filepath.Join(filepath.Dir(cfg), "zz_rendered")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	writeFile(t, filepath.Join(out, ".kubermp-123/new/a/x.yaml"), "x\n")
	writeFile(t, filepath.Join(out, "a/app/.DS_Store"), "x")

	deployment := filepath.Join(out, "a/app/demo/apps_Deployment/app.yaml")

	data, err := os.ReadFile(deployment)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, deployment, strings.ReplaceAll(string(data), "\n", "\r\n"))

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 0 {
		t.Fatalf("check: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	_, err = os.Stat(filepath.Join(out, ".kubermp-123"))
	if err == nil {
		t.Fatal("leftover was not removed")
	}
}

// A component removed from the config, whose directory also holds a file
// of the user, is not silently left in place.
func TestRender_RefusesToRemoveMixedStaleDir(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	writeFile(t, filepath.Join(dir, "zz_rendered/a/plain/notes.txt"), "mine\n")

	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, cfg, strings.Replace(string(data), "      plain: {}\n", "", 1))

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 1 || !strings.Contains(output, "stale: a/plain/") {
		t.Fatalf("check: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 2 || !strings.Contains(output, "refusing to remove a/plain: it is no longer in the config, but a/plain/notes.txt") {
		t.Fatalf("exit %d: %s", code, output)
	}
}

// A rendered file that lost its header is not foreign: kubermp writes it
// again.
func TestRender_RewritesEditedFile(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	file := filepath.Join(filepath.Dir(cfg), "zz_rendered/a/plain/demo/ConfigMap/plain.yaml")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	writeFile(t, file, "edited: true\n")

	code, output = runKubermp(t, "render", "-c", cfg, "--check")
	if code != 1 || !strings.Contains(output, "changed: a/plain/demo/ConfigMap/plain.yaml") || strings.Contains(output, "render would fail") {
		t.Fatalf("check: exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	data, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(data), "# "+headerPrefix) {
		t.Fatalf("%v: %s", err, data)
	}
}

func TestRender_Diff(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	out := filepath.Join(filepath.Dir(cfg), "zz_rendered")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	plain := filepath.Join(out, "a/plain/demo/ConfigMap/plain.yaml")

	data, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}

	// changed, stale file, missing file, stale directory
	writeFile(t, plain, string(data)+"extra: line\n")
	writeFile(t, filepath.Join(out, "a/plain/demo/ConfigMap/old.yaml"), "# "+headerPrefix+"\nold: file\n")

	err = os.Remove(filepath.Join(out, "a/script/tools/ConfigMap/info.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(out, "a/gone/x/ConfigMap/g.yaml"), "# "+headerPrefix+"\ng: 1\n")

	var stdout, stderr bytes.Buffer

	code = run(context.Background(), []string{"render", "-c", cfg, "--diff", "--cache-dir", t.TempDir()}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit %d: %s%s", code, stdout.String(), stderr.String())
	}

	want := `--- a/a/plain/demo/ConfigMap/plain.yaml
+++ b/a/plain/demo/ConfigMap/plain.yaml
@@ -6,4 +6,3 @@
 metadata:
   name: plain
   namespace: demo
-extra: line
--- a/a/plain/demo/ConfigMap/old.yaml
+++ /dev/null
@@ -1,2 +0,0 @@
-# Rendered by kubermp
-old: file
--- /dev/null
+++ b/a/script/tools/ConfigMap/info.yaml
@@ -0,0 +1,10 @@
+# Rendered by kubermp, component script. Do not edit.
+apiVersion: v1
+data:
+  cluster: a
+  component: script
+  status: patched
+kind: ConfigMap
+metadata:
+  name: info
+  namespace: tools
--- a/a/gone/x/ConfigMap/g.yaml
+++ /dev/null
@@ -1,2 +0,0 @@
-# Rendered by kubermp
-g: 1
`
	if stdout.String() != want {
		t.Errorf("stdout:\n%s", stdout.String())
	}

	for _, line := range []string{"changed: a/plain/demo/ConfigMap/plain.yaml\n", "stale: a/plain/demo/ConfigMap/old.yaml\n", "missing: a/script/tools/ConfigMap/info.yaml\n", "stale: a/gone/\n"} {
		if !strings.Contains(stderr.String(), line) {
			t.Errorf("stderr misses %q:\n%s", line, stderr.String())
		}
	}

	if strings.Contains(stderr.String(), "+++") {
		t.Errorf("diff on stderr:\n%s", stderr.String())
	}

	// --diff implies --check: nothing was written.
	got, err := os.ReadFile(plain)
	if err != nil || !strings.Contains(string(got), "extra: line") {
		t.Fatalf("file was rewritten: %v", err)
	}
}

func TestRender_Component(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)
	plain := filepath.Join(dir, "zz_rendered/a/plain/demo/ConfigMap/plain.yaml")

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	// Change the source of plain, render only app: plain keeps its output.
	writeFile(t, filepath.Join(dir, "manifests/a/configmap.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: plain, namespace: demo}\ndata: {cluster: changed}\n")

	code, output = runKubermp(t, "render", "-c", cfg, "--component", "app", "-v")
	if code != 0 || strings.Contains(output, "/plain:") || !strings.Contains(output, "a/app: rendered") ||
		!strings.Contains(output, "a/app: optional values file does not exist: values/a-missing.yaml") {
		t.Fatalf("exit %d: %s", code, output)
	}

	data, err := os.ReadFile(plain)
	if err != nil || strings.Contains(string(data), "changed") {
		t.Fatalf("plain was rendered: %v %s", err, data)
	}

	code, output = runKubermp(t, "render", "-c", cfg, "--component", "plain", "--cluster", "a")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	data, err = os.ReadFile(plain)
	if err != nil || !strings.Contains(string(data), "changed") {
		t.Fatalf("plain was not rendered: %v %s", err, data)
	}

	// A typo next to a valid name is an error, too.
	code, output = runKubermp(t, "render", "-c", cfg, "--component", "app,nope")
	if code != 2 || !strings.Contains(output, `--component: "nope" is in none of the clusters a, b`) {
		t.Fatalf("exit %d: %s", code, output)
	}
}

// --component warns about components that should be rendered too.
func TestRender_ComponentWarnings(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)
	dir := filepath.Dir(cfg)

	// Nothing rendered yet: the CRD of operator is missing for app.
	code, output := runKubermp(t, "render", "-c", cfg, "--component", "app", "--cluster", "a")
	if code != 0 || !strings.Contains(output, "a/operator: Warning: not rendered yet") {
		t.Fatalf("exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	// Without its CRD, app sees other API versions.
	err := os.Remove(filepath.Join(dir, "manifests/operator/crd.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, "manifests/operator/cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: op, namespace: demo}\n")

	code, output = runKubermp(t, "render", "-c", cfg, "--component", "operator", "--cluster", "a")
	if code != 0 || !strings.Contains(output, "a/app: Warning: the API versions it sees have changed; render it too") {
		t.Fatalf("exit %d: %s", code, output)
	}
}
