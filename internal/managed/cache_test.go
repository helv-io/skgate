package managed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWarmStartDoesNotTouchTheCache(t *testing.T) {
	m, ls := testMgr(t, stubRunner(t, `true`))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "warm", "env"), "cached")
	initSession(t, serve(t, p).URL, nil)
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "warm", "env")); err != nil {
		t.Fatal("a warm start must keep the cached environment")
	}
	p.Stop()
	initSession(t, serve(t, p).URL, nil)
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "warm", "env")); err != nil {
		t.Fatal("a restart must keep the cached environment")
	}
	if strings.Contains(ls.String(), "cache ") {
		t.Fatalf("start and restart must not clean the cache:\n%s", ls.String())
	}
}

func TestUpdateStillClearsTheWholeCache(t *testing.T) {
	m, _ := testMgr(t, stubRunner(t, `true`))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	initSession(t, serve(t, p).URL, nil)
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "marker"), "old")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "old", "env"), "previous")
	if err := p.Update(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache, "marker")); err == nil {
		t.Fatal("update must still clear the package cache")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "old", "env")); err == nil {
		t.Fatal("update must drop the previous uv environment")
	}
	if p.Status().State != StateRunning {
		t.Fatalf("update must restart: %+v", p.Status())
	}
}

func TestDropCacheRemovesOnlyThatAlias(t *testing.T) {
	m, ls := testMgr(t, nil)
	a, _ := m.AliasCacheDir("a")
	b, _ := m.AliasCacheDir("b")
	writeFile(t, filepath.Join(a, "uv", "blob"), strings.Repeat("x", 2048))
	writeFile(t, filepath.Join(b, "uv", "blob"), "keep")
	writeFile(t, filepath.Join(m.o.CacheDir, ".old-a", "leftover"), "old")
	m.DropCache("a")
	if _, err := os.Stat(a); err == nil {
		t.Fatal("uninstall must delete the alias cache")
	}
	if _, err := os.Stat(filepath.Join(m.o.CacheDir, ".old-a")); err == nil {
		t.Fatal("uninstall must delete the leftover update cache")
	}
	if _, err := os.Stat(filepath.Join(b, "uv", "blob")); err != nil {
		t.Fatal("another alias cache must stay")
	}
	if !strings.Contains(ls.String(), "managed[a]: cache removed, freed ") {
		t.Fatalf("freed size must be logged:\n%s", ls.String())
	}
}

func TestDropOrphanCachesAtBoot(t *testing.T) {
	m, _ := testMgr(t, nil)
	keep, _ := m.AliasCacheDir("idle")
	disabled, _ := m.AliasCacheDir("off")
	orphan, _ := m.AliasCacheDir("gone")
	writeFile(t, filepath.Join(keep, "uv", "warm"), "cached")
	writeFile(t, filepath.Join(disabled, "uv", "warm"), "cached")
	writeFile(t, filepath.Join(orphan, "uv", "stale"), "stale")
	aside := filepath.Join(m.o.CacheDir, ".old-idle")
	writeFile(t, filepath.Join(aside, "leftover"), "old")
	m.DropOrphanCaches(map[string]bool{"idle": true, "off": true})
	if _, err := os.Stat(filepath.Join(keep, "uv", "warm")); err != nil {
		t.Fatal("boot must keep a configured upstream's cache")
	}
	if _, err := os.Stat(filepath.Join(disabled, "uv", "warm")); err != nil {
		t.Fatal("boot must keep a disabled upstream's cache")
	}
	if _, err := os.Stat(orphan); err == nil {
		t.Fatal("boot must delete a cache whose alias is no longer configured")
	}
	if _, err := os.Stat(aside); err == nil {
		t.Fatal("leftover aside cache must be removed")
	}
}

func TestFormatBytes(t *testing.T) {
	if formatBytes(500) != "500 B" || formatBytes(2048) != "2.0 KB" || formatBytes(3<<20) != "3.0 MB" {
		t.Fatalf("%s %s %s", formatBytes(500), formatBytes(2048), formatBytes(3<<20))
	}
}
