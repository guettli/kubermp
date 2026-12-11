package main

import (
	"strings"
	"testing"
)

func TestConfigCommand(t *testing.T) {
	t.Parallel()

	cfg := copyProject(t)

	code, output := runKubermp(t, "config", "-c", cfg, "--cluster", "b")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, output)
	}

	// canary extends app: merged, with its own release.
	for _, want := range []string{"  b:\n", "      canary:\n", "          chart: charts/app\n", "          release: canary\n", "          - manifests/b\n"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}

	if strings.Contains(output, "extends") || strings.Contains(output, "  a:\n") {
		t.Errorf("unexpected output:\n%s", output)
	}

	code, output = runKubermp(t, "config", "-c", cfg, "--cluster", "nope")
	if code != 2 {
		t.Fatalf("unknown cluster: exit %d: %s", code, output)
	}
}
