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
	"strconv"
	"strings"

	"github.com/guettli/kubenorm/normalize"
)

// staleDirs returns the directories below outDir that kubermp wrote, but
// that are no longer in the config: components of the rendered clusters
// and, if all clusters are rendered, clusters. A directory with a file
// that kubermp did not write belongs to the user and is not stale.
func staleDirs(outDir string, cfg *Config, clusters []string, allClusters bool) ([]string, error) {
	var stale []string

	if allClusters {
		dirs, err := subDirs(outDir)
		if err != nil {
			return nil, err
		}

		for _, d := range dirs {
			if _, ok := cfg.Clusters[d]; !ok && writtenByKubermp(filepath.Join(outDir, d)) {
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
			if _, ok := components[d]; !ok && writtenByKubermp(filepath.Join(outDir, cluster, d)) {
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

// headerPrefix starts the first line of every file kubermp writes. kubermp
// removes only directories whose files all start with it.
const headerPrefix = "Rendered by kubermp"

// tmpPrefix starts the names of the temporary directories in outDir.
const tmpPrefix = ".kubermp-"

// write replaces the directory of every rendered component and removes
// stale directories. The new files are written to a temporary directory
// first, so an error while writing leaves the last render as it is. Then
// each component is swapped on its own: the old directory is moved aside,
// the new one moved into place, the old one removed.
func write(outDir string, result map[string]normalize.Rendered, stale []string) error {
	err := os.MkdirAll(outDir, 0o755)
	if err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	removeLeftovers(outDir)

	tmp, err := os.MkdirTemp(outDir, tmpPrefix)
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	dirs := slices.Sorted(maps.Keys(result))

	for _, d := range dirs {
		err := result[d].WriteDir(filepath.Join(tmp, "new", d))
		if err != nil {
			return fmt.Errorf("write %s: %w", d, err)
		}
	}

	for i, d := range dirs {
		err := swap(filepath.Join(tmp, "new", d), filepath.Join(outDir, d), filepath.Join(tmp, "old", strconv.Itoa(i)))
		if err != nil {
			return err
		}
	}

	for _, d := range stale {
		err := os.RemoveAll(filepath.Join(outDir, d))
		if err != nil {
			return fmt.Errorf("remove %s: %w", d, err)
		}
	}

	return nil
}

// swap moves the directory src to dst. An existing dst is moved to old
// first.
func swap(src, dst, old string) error {
	err := os.MkdirAll(filepath.Dir(old), 0o755)
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}

	err = os.Rename(dst, old)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("move last render aside: %w", err)
	}

	err = os.MkdirAll(filepath.Dir(dst), 0o755)
	if err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	err = os.Rename(src, dst)
	if err != nil {
		return fmt.Errorf("move new render into place: %w", err)
	}

	return nil
}

// removeLeftovers removes temporary directories of an interrupted render.
func removeLeftovers(outDir string) {
	entries, _ := os.ReadDir(outDir)

	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), tmpPrefix) {
			_ = os.RemoveAll(filepath.Join(outDir, e.Name()))
		}
	}
}

// checkRenderedByKubermp protects files that kubermp did not write: every
// file in the directories that a render replaces or removes must be a
// *.yaml file with the header of kubermp.
func checkRenderedByKubermp(outDir string, dirs []string) error {
	for _, d := range dirs {
		dir := filepath.Join(outDir, d)
		root := os.DirFS(dir)

		err := fs.WalkDir(root, ".", func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || e.Name() == dsStore {
				return err
			}

			if !isKubermpFile(root, p, e) {
				return fmt.Errorf("refusing to replace %s: %s was not written by kubermp, or was edited; delete it, or move it to a directory that is not a cluster or component", d, filepath.Join(d, p))
			}

			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err //nolint:wrapcheck // the error names the file
		}
	}

	return nil
}

// dsStore is written by the macOS Finder; it does not protect a directory.
const dsStore = ".DS_Store"

// yamlExt is the extension of the files kubenorm writes.
const yamlExt = ".yaml"

// writtenByKubermp reports whether dir contains files, all written by
// kubermp.
func writtenByKubermp(dir string) bool {
	root := os.DirFS(dir)
	found := false

	err := fs.WalkDir(root, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() == dsStore {
			return err
		}

		if !isKubermpFile(root, p, e) {
			return errNotKubermp
		}

		found = true

		return nil
	})

	return err == nil && found
}

var errNotKubermp = errors.New("not written by kubermp")

func isKubermpFile(root fs.FS, name string, e fs.DirEntry) bool {
	return e.Type().IsRegular() && filepath.Ext(name) == yamlExt && hasHeader(root, name)
}

func hasHeader(root fs.FS, name string) bool {
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()

	prefix := "# " + headerPrefix
	buf := make([]byte, len(prefix))

	_, err = io.ReadFull(f, buf)

	return err == nil && string(buf) == prefix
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
			case !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), want[rel]):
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
		if err != nil || d.IsDir() || d.Name() == dsStore {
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
