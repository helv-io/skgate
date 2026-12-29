package managed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stubCacheTools(t *testing.T, uvBody, npmBody string) func(*Options) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("uv", uvBody)
	write("npm", npmBody)
	write("npx", `exec "`+os.Args[0]+`"`)
	return func(o *Options) {
		o.Environ = func() []string { return []string{"PATH=" + dir + ":/usr/bin:/bin"} }
		o.PruneEvery = -1 // tests drive prune themselves, except the periodic case
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const uvPruneStub = `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  rm -rf "$UV_CACHE_DIR/archive-v0/stale" "$UV_CACHE_DIR/environments-v2"
  echo pruned >> "$UV_CACHE_DIR/pruned"
  exit 0
fi
exit 0
`

func TestPruneRemovesUnusedUvAndStaleNpxAndLogsFreed(t *testing.T) {
	npm := `
if [ "$1" = cache ] && [ "$2" = verify ]; then
  rm -rf "$NPM_CONFIG_CACHE/_cacache/garbage"
  echo verified > "$NPM_CONFIG_CACHE/verified"
  exit 0
fi
exit 0
`
	m, ls := testMgr(t, stubCacheTools(t, uvPruneStub, npm))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "stale", "blob"), strings.Repeat("x", 4096))
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "current", "ok"), "old")
	writeFile(t, filepath.Join(cache, "uv", "environments-v2", "env", "pyvenv.cfg"), "home")
	writeFile(t, filepath.Join(cache, "npm", "_cacache", "garbage", "blob"), strings.Repeat("y", 2048))
	oldNpx := filepath.Join(cache, "npm", "_npx", "old")
	newNpx := filepath.Join(cache, "npm", "_npx", "new")
	writeFile(t, filepath.Join(oldNpx, "pkg"), "old")
	writeFile(t, filepath.Join(newNpx, "pkg"), "new")
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldNpx, past, past); err != nil {
		t.Fatal(err)
	}

	other, _ := m.AliasCacheDir("b")
	writeFile(t, filepath.Join(other, "uv", "archive-v0", "stale", "blob"), "keep-b")

	p.pruneIfStopped()

	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "stale")); err == nil {
		t.Fatal("unused uv archive must be removed")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err != nil {
		t.Fatal("uv cache prune must run")
	}
	if _, err := os.Stat(filepath.Join(cache, "npm", "_cacache", "garbage")); err == nil {
		t.Fatal("npm cache verify must drop unused content")
	}
	if _, err := os.Stat(oldNpx); err == nil {
		t.Fatal("stale npx install must be removed")
	}
	if _, err := os.Stat(filepath.Join(newNpx, "pkg")); err != nil {
		t.Fatal("newest npx install must stay")
	}
	if _, err := os.Stat(filepath.Join(other, "uv", "archive-v0", "stale", "blob")); err != nil {
		t.Fatal("another upstream's cache must stay")
	}
	if !strings.Contains(ls.String(), "managed[a]: cache prune freed ") {
		t.Fatalf("freed size must be logged:\n%s", ls.String())
	}

	p.pruneIfStopped()
}

func TestPruneDoesNotRunWhileTheProcessIsRunning(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, uvPruneStub, "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	initSession(t, serve(t, p).URL, nil)
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "live", "bin"), "running")
	p.pruneIfStopped()
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "live", "bin")); err != nil {
		t.Fatal("a running server's uv environment must stay")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err == nil {
		t.Fatal("uv cache prune must not run while the server is running")
	}
}

func TestWarmStartDoesNotPrune(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, uvPruneStub, "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "warm", "env"), "cached")
	initSession(t, serve(t, p).URL, nil)
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err == nil {
		t.Fatal("a start must not prune the cache")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "warm", "env")); err != nil {
		t.Fatal("a warm start must keep the cached environment")
	}
	p.Stop()
	initSession(t, serve(t, p).URL, nil)
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err == nil {
		t.Fatal("a restart must not prune the cache")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "warm", "env")); err != nil {
		t.Fatal("a restart must keep the cached environment")
	}
}

func TestStartDoesNotPruneWhenPruneWouldFail(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  echo "cannot prune" >&2
  exit 2
fi
exit 0
`
	m, ls := testMgr(t, stubCacheTools(t, uv, "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "x"), "x")
	initSession(t, serve(t, p).URL, nil)
	if p.Status().State != StateRunning {
		t.Fatalf("start must succeed: %+v", p.Status())
	}
	if strings.Contains(ls.String(), "cache prune") {
		t.Fatalf("start must not prune:\n%s", ls.String())
	}
}

func TestUpdateStillClearsTheWholeCache(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, uvPruneStub, "exit 0"))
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

func TestUpdateOfStoppedUpstreamPrunes(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, uvPruneStub, "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	initSession(t, serve(t, p).URL, nil)
	p.Stop(true)
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "stale", "blob"), "stale")
	if err := p.Update(); err != nil {
		t.Fatal(err)
	}
	if p.Status().State != StateStopped {
		t.Fatalf("stopped update must stay stopped: %+v", p.Status())
	}
	// the wipe recreates an empty cache; prune then runs on that stopped cache
	if _, err := os.Stat(filepath.Join(cache, "marker")); err == nil {
		t.Fatal("update must clear the old cache")
	}
}

func TestPruneStoppedCachesAtBoot(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, uvPruneStub, "exit 0"))
	configured, _ := m.Proc(pkgSpec("idle", "pkg-idle"))
	_ = configured
	keep, _ := m.AliasCacheDir("idle")
	writeFile(t, filepath.Join(keep, "uv", "archive-v0", "warm", "env"), "cached")
	orphan, _ := m.AliasCacheDir("gone")
	writeFile(t, filepath.Join(orphan, "uv", "archive-v0", "stale", "blob"), "stale")
	aside := filepath.Join(m.o.CacheDir, ".old-idle")
	writeFile(t, filepath.Join(aside, "leftover"), "old")
	m.PruneStoppedCaches()
	if _, err := os.Stat(filepath.Join(keep, "uv", "archive-v0", "warm", "env")); err != nil {
		t.Fatal("boot must keep a configured upstream's cache")
	}
	if _, err := os.Stat(filepath.Join(keep, "uv", "pruned")); err == nil {
		t.Fatal("boot must not prune a configured upstream")
	}
	if _, err := os.Stat(filepath.Join(orphan, "uv", "pruned")); err != nil {
		t.Fatal("boot must prune a cache with no configured upstream")
	}
	if _, err := os.Stat(aside); err == nil {
		t.Fatal("leftover aside cache must be removed")
	}
}

func TestPeriodicPruneWhenStopped(t *testing.T) {
	m, _ := testMgr(t, func(o *Options) {
		stubCacheTools(t, uvPruneStub, "exit 0")(o)
		o.PruneEvery = 40 * time.Millisecond
		o.Tick = 15 * time.Millisecond
	})
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "keep"), "x")
	p.mu.Lock()
	p.stoppedAt = time.Now().Add(-time.Second)
	p.mu.Unlock()
	waitFor2(t, "periodic prune", 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(cache, "uv", "pruned"))
		return err == nil
	})
}

func TestFormatBytes(t *testing.T) {
	if formatBytes(500) != "500 B" || formatBytes(2048) != "2.0 KB" || formatBytes(3<<20) != "3.0 MB" {
		t.Fatalf("%s %s %s", formatBytes(500), formatBytes(2048), formatBytes(3<<20))
	}
}
