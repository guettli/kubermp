package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/guettli/kubenorm/normalize"
)

// staleDirs returns the directories below outDir that kubermp wrote, but
// that are no longer in the config: components of the rendered clusters
// and, if all clusters are rendered, clusters.
func staleDirs(outDir string, cfg *Config, clusters []string, allClusters bool) ([]string, error) {
	var stale []string

	if allClusters {
		dirs, err := subDirs(outDir)
		if err != nil {
			return nil, err
		}

		for _, d := range dirs {
			if _, ok := cfg.Clusters[d]; !ok {
				stale = append(stale, d)
			}
		}
	}

	for _, cluster := range clusters {
		components, err := cfg.clusterComponents(cluster)
		if err != nil {
			return nil, err
		}

		dirs, err := subDirs(filepath.Join(outDir, cluster))
		if err != nil {
			return nil, err
		}

		for _, d := range dirs {
			if _, ok := components[d]; !ok {
				stale = append(stale, filepath.Join(cluster, d))
			}
		}
	}

	return stale, nil
}

func subDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read output directory: %w", err)
	}

	var dirs []string

	for _, e := range entries {
		if e.IsDir() && !isHidden(e.Name()) {
			dirs = append(dirs, e.Name())
		}
	}

	return dirs, nil
}

func isHidden(name string) bool {
	return name != "" && name[0] == '.'
}

// write replaces the directory of every rendered component and removes
// stale directories. Files that kubermp did not write (anything but
// *.yaml) make it stop before it removes a directory.
func write(outDir string, result map[string]normalize.Rendered, stale []string) error {
	dirs := append(slices.Sorted(maps.Keys(result)), stale...)

	for _, d := range dirs {
		err := checkOnlyYAML(filepath.Join(outDir, d))
		if err != nil {
			return err
		}
	}

	for _, d := range dirs {
		err := os.RemoveAll(filepath.Join(outDir, d))
		if err != nil {
			return fmt.Errorf("remove old render: %w", err)
		}
	}

	for _, d := range slices.Sorted(maps.Keys(result)) {
		err := result[d].WriteDir(filepath.Join(outDir, d))
		if err != nil {
			return fmt.Errorf("write %s: %w", d, err)
		}
	}

	return nil
}

// checkOnlyYAML protects files that kubermp did not write, for example if
// outDir points to the wrong directory.
func checkOnlyYAML(dir string) error {
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && filepath.Ext(p) != ".yaml" {
			return fmt.Errorf("refusing to remove %s: it contains %s, which kubermp did not write", dir, p)
		}

		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err //nolint:wrapcheck // the error names the file
}

// check compares the rendered result with the files in outDir and lists
// the differences on w.
func check(outDir string, result map[string]normalize.Rendered, stale []string, w io.Writer) error {
	var diffs []string

	for _, d := range slices.Sorted(maps.Keys(result)) {
		want := result[d]

		have, err := readTree(filepath.Join(outDir, d))
		if err != nil {
			return err
		}

		for _, rel := range slices.Sorted(maps.Keys(want)) {
			old, ok := have[rel]

			switch {
			case !ok:
				diffs = append(diffs, "missing: "+filepath.Join(d, rel))
			case !bytes.Equal(old, want[rel]):
				diffs = append(diffs, "changed: "+filepath.Join(d, rel))
			}
		}

		for _, rel := range slices.Sorted(maps.Keys(have)) {
			if _, ok := want[rel]; !ok {
				diffs = append(diffs, "stale: "+filepath.Join(d, rel))
			}
		}
	}

	for _, d := range stale {
		diffs = append(diffs, "stale: "+d+"/")
	}

	if len(diffs) == 0 {
		return nil
	}

	for _, d := range diffs {
		fmt.Fprintln(w, d)
	}

	fmt.Fprintf(w, "%s is not up to date, run kubermp render\n", outDir)

	return errDifferences
}

// readTree reads all files below dir, keyed by their path relative to dir.
func readTree(dir string) (map[string][]byte, error) {
	files := map[string][]byte{}
	root := os.DirFS(dir)

	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := fs.ReadFile(root, p)
		files[p] = data

		return err //nolint:wrapcheck // wrapped below
	})
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	return files, nil
}
