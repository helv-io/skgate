package managed

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Cache cleanup happens only when an upstream is updated or removed.
// A start or restart reuses the existing cache. uvx runs from the uv cache, and
// npx runs from the npm _npx tree, so those trees must stay intact while a child is up.

// DropCache deletes alias's package cache and any leftover update cache beside it.
// The process must already be stopped. Failures are logged and never returned.
func (m *Manager) DropCache(alias string) {
	if !m.o.Enabled {
		return
	}
	cache, err := m.AliasCacheDir(alias)
	if err != nil {
		return
	}
	before := dirSize(cache)
	if err := m.removeAll(cache, alias); err != nil {
		m.o.Logf("managed[%s]: cache remove: %v", alias, err)
		return
	}
	aside := filepath.Join(m.o.CacheDir, ".old-"+alias)
	_ = m.removeAll(aside, alias)
	if before > 0 {
		m.o.Logf("managed[%s]: cache removed, freed %s", alias, formatBytes(before))
	}
}

// DropOrphanCaches removes leftover .old-* directories and cache directories of
// aliases that are no longer configured. configured is every managed alias still
// stored, including disabled ones. Failures are logged and never returned.
func (m *Manager) DropOrphanCaches(configured map[string]bool) {
	if !m.o.Enabled || m.o.CacheDir == "" {
		return
	}
	entries, err := os.ReadDir(m.o.CacheDir)
	if err != nil {
		if !os.IsNotExist(err) {
			m.o.Logf("managed: cache cleanup: %v", err)
		}
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".old-") {
			alias := strings.TrimPrefix(name, ".old-")
			if aliasDirRE.MatchString(alias) {
				_ = m.removeAll(filepath.Join(m.o.CacheDir, name), alias)
			}
			continue
		}
		if !aliasDirRE.MatchString(name) || configured[name] {
			continue
		}
		m.DropCache(name)
	}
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
