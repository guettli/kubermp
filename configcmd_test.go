package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestConfigCommand(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)

	code, output := runKubermp(t, "config", "-c", cfg, "--cluster", "b")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	var got Config

	err := yaml.Unmarshal([]byte(output), &got)
	if err != nil {
		t.Fatalf("%v:\n%s", err, output)
	}

	// canary extends app with its own release; app gets the default release.
	canary := got.Clusters["b"].Components["canary"]
	app := got.Clusters["b"].Components["app"]

	if len(got.Clusters) != 1 || canary.Namespace != "demo" || canary.Helm.Chart != "charts/app" ||
		canary.Helm.Release != "canary" || app.Helm.Release != "app" || got.OutDir != "zz_rendered" {
		t.Fatalf("got:\n%s", output)
	}

	code, output = runKubermp(t, "config", "-c", cfg, "--cluster", "nope")
	if code != 2 || !strings.Contains(output, `unknown cluster "nope"`) {
		t.Fatalf("unknown cluster: exit %d: %s", code, output)
	}
}

// The printed config renders the same as the original.
func TestConfigCommand_RoundTrip(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)

	code, output := runKubermp(t, "render", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	code, output = runKubermp(t, "config", "-c", cfg)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	printed := filepath.Join(filepath.Dir(cfg), "printed.yaml")

	err := os.WriteFile(printed, []byte(output), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	code, output = runKubermp(t, "render", "-c", printed, "--check")
	if code != 0 {
		t.Fatalf("check: exit %d: %s", code, output)
	}
}
