package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMerge(t *testing.T) {
	t.Parallel()

	base := Component{
		Namespace: "a",
		Helm: &HelmSource{
			Repo: "https://example.com", Chart: "c", Version: "1.0.0",
			Values: []string{"common.yaml"}, Args: []string{"--include-crds"},
		},
	}
	override := Component{
		Helm: &HelmSource{Version: "2.0.0", Values: []string{"cluster.yaml"}},
	}

	got := merge(base, override)
	want := Component{
		Namespace: "a",
		Helm: &HelmSource{
			Repo: "https://example.com", Chart: "c", Version: "2.0.0",
			Values: []string{"common.yaml", "cluster.yaml"}, Args: []string{"--include-crds"},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got.Helm, want.Helm)
	}

	// The base stays unchanged: other clusters use it, too.
	if base.Helm.Version != "1.0.0" || len(base.Helm.Values) != 1 {
		t.Fatalf("base changed: %+v", base.Helm)
	}
}

func TestLoadConfig_Errors(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ config, want string }{
		"unknown field":   {"clusters: {a: {components: {x: {manifest: [m]}}}}", "field manifest not found"},
		"no clusters":     {"components: {x: {manifests: [m]}}", "no clusters"},
		"no components":   {"clusters: {a: {components: {}}}", `cluster "a": no components`},
		"no source":       {"clusters: {a: {components: {x: {namespace: n}}}}", "no source"},
		"unpinned chart":  {"clusters: {a: {components: {x: {helm: {repo: 'https://e.com', chart: c}}}}}", "needs an exact version"},
		"bad name":        {"clusters: {A: {components: {x: {manifests: [m]}}}}", `cluster "A": invalid name`},
		"outDir outside":  {"outDir: ../x\nclusters: {a: {components: {x: {manifests: [m]}}}}", "must be a directory below the config file"},
		"bad component":   {"clusters: {a: {components: {X: {manifests: [m]}}}}", `component "X": invalid name`},
		"helm w/o chart":  {"clusters: {a: {components: {x: {helm: {version: '1'}}}}}", "helm.chart is missing"},
		"outDir dot":      {"outDir: .\nclusters: {a: {components: {x: {manifests: [m]}}}}", "must be a directory below"},
		"version range":   {"clusters: {a: {components: {x: {helm: {repo: 'https://e.com', chart: c, version: '^1.0'}}}}}", "needs an exact version"},
		"empty command":   {"clusters: {a: {components: {x: {manifests: [m], command: []}}}}", "command is empty"},
		"typo":            {"components: {reloader: {manifests: [m]}}\nclusters: {a: {components: {realoder: {}}}}", "no top-level component of this name"},
		"bad extends":     {"clusters: {a: {components: {x: {extends: nope}}}}", `extends "nope": no top-level component`},
		"extends cycle":   {"components: {p: {extends: q}, q: {extends: p}}\nclusters: {a: {components: {x: {extends: p}}}}", "is there a cycle"},
		"version 1.0":     {"clusters: {a: {components: {x: {helm: {repo: 'https://e.com', chart: c, version: '1.0'}}}}}", "needs an exact version"},
		"local version":   {"clusters: {a: {components: {x: {helm: {chart: c, version: 1.0.0}}}}}", "helm.version needs helm.repo"},
		"merged no chart": {"components: {x: {manifests: [m]}}\nclusters: {a: {components: {x: {helm: {values: [v]}}}}}", "helm.chart is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "kubermp.yaml")

			err := os.WriteFile(path, []byte(tc.config), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			_, err = loadConfig(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// YAML 1.2: names like "no" and "1.10" stay strings.
func TestLoadConfig_YAML12(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "kubermp.yaml")

	err := os.WriteFile(path, []byte("clusters:\n  no:\n    components:\n      y: {namespace: n, manifests: [m]}\n  1.10:\n    components: {y: {manifests: [m]}}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := cfg.Clusters["1.10"]; !ok || cfg.Clusters["no"].Components["y"].Namespace != "n" {
		t.Fatalf("got %+v", cfg.Clusters)
	}
}

func TestUnusedComponents(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Components: map[string]Component{"base": {}, "foo": {}, "idle": {}, "mid": {Extends: "root"}, "root": {}},
		Clusters: map[string]Cluster{"a": {Components: map[string]Component{
			"foo": {Extends: "base"}, // extends wins over the top-level foo
			"mid": {},                // the top-level mid extends root
		}}},
	}

	got := cfg.unusedComponents()
	if !reflect.DeepEqual(got, []string{"foo", "idle"}) {
		t.Fatalf("got %v", got)
	}
}
