package main

import (
	"context"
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
// Concurrent calls for the same chart wait for one download.
func (c *chartCache) get(ctx context.Context, repo, chart, version string) (string, error) {
	repoKey := unsafeChars.ReplaceAllString(strings.TrimPrefix(strings.TrimPrefix(repo, "oci://"), "https://"), "_")
	path := filepath.Join(c.dir, "charts", repoKey, unsafeChars.ReplaceAllString(chart+"-"+version, "_")+".tgz")

	c.mu.Lock()

	p, ok := c.pending[path]
	if !ok {
		p = &chartPull{done: make(chan struct{})}
		c.pending[path] = p

		c.mu.Unlock()

		p.path, p.err = pull(ctx, path, repo, chart, version)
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

	args := []string{"pull", chart, "--repo", repo, "--version", version, "--destination", tmp}
	if strings.HasPrefix(repo, "oci://") {
		args = []string{"pull", strings.TrimSuffix(repo, "/") + "/" + chart, "--version", version, "--destination", tmp}
	}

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
		return "", fmt.Errorf("chart cache: %w", err)
	}

	return path, nil
}
