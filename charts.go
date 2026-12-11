package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// chartCache downloads every chart version once. A pinned chart version
// does not change, so a cached chart is never downloaded again.
type chartCache struct {
	dir string

	mu      sync.Mutex
	pending map[string]*chartPull
}

type chartPull struct {
	done chan struct{}
	path string
	err  error
}

func newChartCache(dir string) *chartCache {
	return &chartCache{dir: dir, pending: map[string]*chartPull{}}
}

// defaultCacheDir returns $KUBERMP_CACHE_DIR or the user cache dir.
func defaultCacheDir() (string, error) {
	if dir := os.Getenv("KUBERMP_CACHE_DIR"); dir != "" {
		return dir, nil
	}

	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("cache directory: %w", err)
	}

	return filepath.Join(dir, "kubermp"), nil
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// get returns the path of the chart archive, downloading it on a miss.
// Concurrent calls for the same chart wait for one download. A failed
// download is not remembered.
func (c *chartCache) get(ctx context.Context, repo, chart, version string) (string, error) {
	sum := sha256.Sum256([]byte(repo + "\x00" + chart + "\x00" + version))
	name := unsafeChars.ReplaceAllString(chart+"-"+version, "_") + "-" + hex.EncodeToString(sum[:8]) + ".tgz"
	path := filepath.Join(c.dir, "charts", name)

	c.mu.Lock()

	p, ok := c.pending[path]
	if !ok {
		p = &chartPull{done: make(chan struct{})}
		c.pending[path] = p

		c.mu.Unlock()

		p.path, p.err = pull(ctx, path, repo, chart, version)
		if p.err != nil {
			c.mu.Lock()
			delete(c.pending, path)
			c.mu.Unlock()
		}

		close(p.done)
	} else {
		c.mu.Unlock()
	}

	select {
	case <-p.done:
		return p.path, p.err
	case <-ctx.Done():
		return "", fmt.Errorf("pull chart %s: %w", chart, ctx.Err())
	}
}

// pull downloads the chart to path, unless it is there already. The archive
// is moved into place only after helm pull succeeded, so a failed or
// interrupted download never leaves a broken archive in the cache.
func pull(ctx context.Context, path, repo, chart, version string) (string, error) {
	info, err := os.Stat(path)
	if err == nil && info.Size() > 0 {
		return path, nil
	}

	err = os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return "", fmt.Errorf("chart cache: %w", err)
	}

	tmp, err := os.MkdirTemp(filepath.Dir(path), ".pull-")
	if err != nil {
		return "", fmt.Errorf("chart cache: %w", err)
	}
	defer os.RemoveAll(tmp)

	args := pullArgs(repo, chart, version, tmp)

	out, err := exec.CommandContext(ctx, "helm", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("helm %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	files, err := filepath.Glob(filepath.Join(tmp, "*.tgz"))
	if err != nil || len(files) != 1 {
		return "", fmt.Errorf("helm pull %s %s: expected one .tgz, got %v", chart, version, files)
	}

	err = os.Rename(files[0], path)
	if err != nil {
		// Another process may have moved the same chart into place first
		// (rename does not replace an existing file on Windows).
		info, statErr := os.Stat(path)
		if statErr != nil || info.Size() == 0 {
			return "", fmt.Errorf("chart cache: %w", err)
		}
	}

	return path, nil
}

// pullArgs returns the arguments of helm pull for a chart repository or an
// OCI registry.
func pullArgs(repo, chart, version, dest string) []string {
	ref := []string{chart, "--repo", repo}
	if strings.HasPrefix(repo, "oci://") {
		ref = []string{strings.TrimSuffix(repo, "/") + "/" + chart}
	}

	return append(append([]string{"pull"}, ref...), "--version", version, "--destination", dest)
}
