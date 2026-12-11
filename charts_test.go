package main

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPullArgs(t *testing.T) {
	t.Parallel()

	got := pullArgs("oci://ghcr.io/org/charts/", "app", "1.2.3", "/tmp/d")
	want := []string{"pull", "oci://ghcr.io/org/charts/app", "--version", "1.2.3", "--destination", "/tmp/d"}

	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	got = pullArgs("https://charts.example.com", "app", "1.2.3", "/tmp/d")
	want = []string{"pull", "app", "--repo", "https://charts.example.com", "--version", "1.2.3", "--destination", "/tmp/d"}

	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A chart from a repository is downloaded once, also if two clusters need
// it at the same time, and taken from the cache in the next render.
func TestRender_ChartRepository(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()

	out, err := exec.CommandContext(t.Context(), "helm", "package", "testdata/project/charts/app", "--destination", repoDir).CombinedOutput()
	if err != nil {
		t.Fatalf("helm package: %v\n%s", err, out)
	}

	var downloads atomic.Int32

	files := http.FileServer(http.Dir(repoDir))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".tgz") {
			downloads.Add(1)
		}

		files.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	out, err = exec.CommandContext(t.Context(), "helm", "repo", "index", repoDir, "--url", server.URL).CombinedOutput()
	if err != nil {
		t.Fatalf("helm repo index: %v\n%s", err, out)
	}

	cfg := copyProject(t)
	writeFile(t, cfg, `
components:
  app:
    namespace: demo
    helm:
      repo: `+server.URL+`
      chart: app
      version: 1.0.0
clusters:
  a:
    components: {app: {}}
  b:
    components: {app: {}}
`)

	cache := t.TempDir()

	for range 2 {
		code, output := runKubermp(t, "render", "-c", cfg, "--cache-dir", cache)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, output)
		}
	}

	if n := downloads.Load(); n != 1 {
		t.Fatalf("chart downloaded %d times, want 1", n)
	}

	got := readFiles(t, filepath.Join(filepath.Dir(cfg), "zz_rendered"))
	if got["a/app/demo/apps_Deployment/app.yaml"] == "" || got["b/app/demo/apps_Deployment/app.yaml"] == "" {
		t.Fatalf("got %v", slices.Sorted(maps.Keys(got)))
	}

	writeFile(t, cfg, `
clusters:
  a:
    components:
      app:
        helm: {repo: `+server.URL+`, chart: app, version: 9.9.9}
`)

	code, output := runKubermp(t, "render", "-c", cfg, "--cache-dir", cache)
	if code != 2 || !strings.Contains(output, "9.9.9") {
		t.Fatalf("exit %d: %s", code, output)
	}
}
