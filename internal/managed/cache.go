package managed

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Cache pruning uses each tool's own cleanup, and only while that upstream is stopped.
// uvx keeps the environment it is running from inside the uv cache, and uv cache prune
// deletes every cached environment. npx runs from the npm _npx tree. Pruning either
// cache under a live child would break it.

const (
	defaultPruneEvery   = time.Hour
	defaultPruneTimeout = 10 * time.Minute
)

func (o *Options) pruneEvery() time.Duration {
	if o.PruneEvery < 0 {
		return 0
	}
	if o.PruneEvery == 0 {
		return defaultPruneEvery
	}
	return o.PruneEvery
}

func (o *Options) pruneTimeout() time.Duration {
	if o.PruneTimeout > 0 {
		return o.PruneTimeout
	}
	return defaultPruneTimeout
}

// PruneStoppedCaches prunes every per-alias cache whose process is not starting or running.
// It is used at boot for on-demand servers and leftover directories. Failures are logged
// and never returned: a cache that cannot be pruned must not keep a server from starting.
func (m *Manager) PruneStoppedCaches() {
	if !m.o.Enabled || m.o.CacheDir == "" {
		return
	}
	entries, err := os.ReadDir(m.o.CacheDir)
	if err != nil {
		if !os.IsNotExist(err) {
			m.o.Logf("managed: cache prune: %v", err)
		}
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".old-") {
			alias := strings.TrimPrefix(name, ".old-")
			if aliasDirRE.MatchString(alias) && !m.aliasBusy(alias) {
				_ = m.removeAll(filepath.Join(m.o.CacheDir, name), alias)
			}
			continue
		}
		if !aliasDirRE.MatchString(name) {
			continue
		}
		if p := m.Lookup(name); p != nil {
			p.pruneIfStopped()
			continue
		}
		m.pruneCacheDir(name, filepath.Join(m.o.CacheDir, name), nil)
	}
}

func (m *Manager) aliasBusy(alias string) bool {
	p := m.Lookup(alias)
	if p == nil {
		return false
	}
	return p.cacheBusy()
}

func (p *Proc) cacheBusy() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.updating || p.state == StateStarting || p.state == StateRunning
}

// pruneIfStopped prunes this upstream's cache when nothing is using it.
func (p *Proc) pruneIfStopped() {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	if p.cacheBusy() {
		return
	}
	p.pruneCacheLocked()
}

// pruneBeforeStart prunes while this start holds cacheMu and the child is not running yet.
func (p *Proc) pruneBeforeStart() {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	p.pruneCacheLocked()
}

func (p *Proc) maybePrune() {
	every := p.m.o.pruneEvery()
	if every <= 0 {
		return
	}
	p.mu.Lock()
	due := p.lastPrune.IsZero() || time.Since(p.lastPrune) >= every
	p.mu.Unlock()
	if !due {
		return
	}
	p.pruneIfStopped()
}

func (p *Proc) pruneCacheLocked() {
	cache, err := p.m.AliasCacheDir(p.alias)
	if err != nil {
		return
	}
	base, _ := p.m.AliasDir(p.alias)
	home, tmp := "", ""
	if base != "" {
		home, tmp = filepath.Join(base, "home"), filepath.Join(base, "tmp")
	}
	env := p.childEnv(p.Spec(), home, tmp)
	p.m.pruneCacheDir(p.alias, cache, env)
	p.mu.Lock()
	p.lastPrune = time.Now()
	p.mu.Unlock()
}

// pruneCacheDir removes unused uv and npm cache entries under cache. env is the child
// environment when the process exists; nil uses the manager defaults plus this cache's paths.
func (m *Manager) pruneCacheDir(alias, cache string, env []string) {
	if cache == "" {
		return
	}
	if _, err := os.Stat(cache); err != nil {
		return
	}
	if env == nil {
		env = BuildEnv(m.o.Environ(), "", "", CacheEnv(cache))
	}
	before := dirSize(cache)
	ctx, cancel := context.WithTimeout(context.Background(), m.o.pruneTimeout())
	defer cancel()

	uvDir := filepath.Join(cache, "uv")
	if st, err := os.Stat(uvDir); err == nil && st.IsDir() {
		if err := m.runCacheTool(ctx, alias, cache, env, "uv", "cache", "prune"); err != nil {
			m.o.Logf("managed[%s]: cache prune uv: %v", alias, err)
		}
	}

	npmDir := filepath.Join(cache, "npm")
	if st, err := os.Stat(npmDir); err == nil && st.IsDir() {
		if err := m.runCacheTool(ctx, alias, cache, env, "npm", "cache", "verify", "--cache", npmDir); err != nil {
			m.o.Logf("managed[%s]: cache prune npm: %v", alias, err)
		}
		if err := m.pruneNpxCache(alias, npmDir); err != nil {
			m.o.Logf("managed[%s]: cache prune npx: %v", alias, err)
		}
	}

	after := dirSize(cache)
	if after < before {
		m.o.Logf("managed[%s]: cache prune freed %s", alias, formatBytes(before-after))
	}
}

// pruneNpxCache keeps the newest npx install and removes the rest. The process is stopped,
// so none of those trees is in use. The next start reuses the kept install when it still matches.
func (m *Manager) pruneNpxCache(alias, npmDir string) error {
	root := filepath.Join(npmDir, "_npx")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	type item struct {
		path string
		mod  time.Time
	}
	var dirs []item
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, item{path: filepath.Join(root, e.Name()), mod: info.ModTime()})
	}
	if len(dirs) < 2 {
		return nil
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	var first error
	for _, d := range dirs[1:] {
		if err := m.removeAll(d.path, alias); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (m *Manager) runCacheTool(ctx context.Context, alias, dir string, env []string, name string, args ...string) error {
	bin, err := lookPath(name, env, dir)
	if err != nil {
		return nil // runtime not installed: nothing to prune with this tool
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = dir, env
	m.confine(cmd, alias)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		if ctx.Err() != nil {
			msg = "timed out"
		}
		return fmt.Errorf("%s", clipText(msg, 200))
	}
	return nil
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		n += info.Size()
		return nil
	})
	return n
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
