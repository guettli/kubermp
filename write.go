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

	udiff "github.com/aymanbagabas/go-udiff"
	"github.com/guettli/kubenorm/normalize"
)

// staleDirs returns the directories below outDir that are no longer in the
// config and contain files that kubermp wrote: components of the rendered
// clusters and, if all clusters are rendered, clusters. A directory without
// such files belongs to the user and is not stale.
func staleDirs(outDir string, cfg *Config, clusters []string, allClusters bool) ([]string, error) {
	var stale []string

	if allClusters {
		dirs, err := subDirs(outDir)
		if err != nil {
			return nil, err
		}

		for _, d := range dirs {
			if _, ok := cfg.Clusters[d]; !ok && hasKubermpFile(filepath.Join(outDir, d)) {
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
			if _, ok := components[d]; !ok && hasKubermpFile(filepath.Join(outDir, cluster, d)) {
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

// foreignFile returns the first file below outDir/d that kubermp did not
// write: not a *.yaml file with the kubermp header, and not a file of
// rendered, which kubermp writes again anyway. It returns "" if there is
// none.
func foreignFile(outDir, d string, rendered normalize.Rendered) (string, error) {
	root := os.DirFS(filepath.Join(outDir, d))
	foreign := ""

	err := fs.WalkDir(root, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() == dsStore {
			return err
		}

		if _, ok := rendered[p]; ok || isKubermpFile(root, p, e) {
			return nil
		}

		foreign = filepath.Join(d, p)

		return fs.SkipAll
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", d, err)
	}

	return foreign, nil
}

// dsStore is written by the macOS Finder; it does not protect a directory.
const dsStore = ".DS_Store"

// yamlExt is the extension of the files kubenorm writes.
const yamlExt = ".yaml"

// hasKubermpFile reports whether kubermp wrote a file below dir.
func hasKubermpFile(dir string) bool {
	root := os.DirFS(dir)
	found := false

	_ = fs.WalkDir(root, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}

		found = isKubermpFile(root, p, e)
		if found {
			return fs.SkipAll
		}

		return nil
	})

	return found
}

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
// the differences on w. If diffOut is not nil, it gets a unified diff.
func check(outDir string, result map[string]normalize.Rendered, stale []string, w, diffOut io.Writer) error {
	var diffs []string

	for _, d := range slices.Sorted(maps.Keys(result)) {
		want := result[d]

		have, err := readTree(filepath.Join(outDir, d))
		if err != nil {
			return err
		}

		for _, rel := range slices.Sorted(maps.Keys(want)) {
			old, ok := have[rel]
			old = bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n"))

			switch {
			case !ok:
				diffs = append(diffs, "missing: "+filepath.Join(d, rel))
				writeDiff(diffOut, filepath.Join(d, rel), nil, want[rel])
			case !bytes.Equal(old, want[rel]):
				diffs = append(diffs, "changed: "+filepath.Join(d, rel))
				writeDiff(diffOut, filepath.Join(d, rel), old, want[rel])
			}
		}

		for _, rel := range slices.Sorted(maps.Keys(have)) {
			if _, ok := want[rel]; !ok {
				diffs = append(diffs, "stale: "+filepath.Join(d, rel))
				writeDiff(diffOut, filepath.Join(d, rel), have[rel], nil)
			}
		}
	}

	for _, d := range stale {
		diffs = append(diffs, "stale: "+d+"/")

		err := writeRemovedDiff(diffOut, outDir, d)
		if err != nil {
			return err
		}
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

// writeDiff writes a unified diff of one file to w, if w is not nil. A
// nil from or to is a missing file.
func writeDiff(w io.Writer, rel string, from, to []byte) {
	if w == nil {
		return
	}

	rel = filepath.ToSlash(rel)
	oldName, newName := "a/"+rel, "b/"+rel

	if from == nil {
		oldName = "/dev/null"
	}

	if to == nil {
		newName = "/dev/null"
	}

	fmt.Fprint(w, udiff.Unified(oldName, newName, string(from), string(to)))
}

// writeRemovedDiff writes the diff that removes the stale directory d.
func writeRemovedDiff(w io.Writer, outDir, d string) error {
	if w == nil {
		return nil
	}

	have, err := readTree(filepath.Join(outDir, d))
	if err != nil {
		return err
	}

	for _, rel := range slices.Sorted(maps.Keys(have)) {
		writeDiff(w, filepath.Join(d, rel), have[rel], nil)
	}

	return nil
}
