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

func TestPruneRemovesUnusedUvAndStaleNpxAndLogsFreed(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  rm -rf "$UV_CACHE_DIR/archive-v0/stale" "$UV_CACHE_DIR/environments-v2"
  mkdir -p "$UV_CACHE_DIR/archive-v0/current"
  echo kept > "$UV_CACHE_DIR/archive-v0/current/ok"
  echo pruned > "$UV_CACHE_DIR/pruned"
  exit 0
fi
exit 0
`
	npm := `
if [ "$1" = cache ] && [ "$2" = verify ]; then
  rm -rf "$NPM_CONFIG_CACHE/_cacache/garbage"
  echo verified > "$NPM_CONFIG_CACHE/verified"
  exit 0
fi
exit 0
`
	m, ls := testMgr(t, stubCacheTools(t, uv, npm))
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
	if _, err := os.Stat(filepath.Join(cache, "uv", "environments-v2")); err == nil {
		t.Fatal("cached uv environments must be removed while stopped")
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

	// idempotent: a second prune finds nothing more to drop and does not fail
	p.pruneIfStopped()
}

func TestPruneDoesNotRunWhileTheProcessIsRunning(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  echo pruned > "$UV_CACHE_DIR/pruned"
  rm -rf "$UV_CACHE_DIR/archive-v0/live"
fi
exit 0
`
	m, _ := testMgr(t, stubCacheTools(t, uv, "exit 0"))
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

func TestPruneFailureDoesNotBlockStart(t *testing.T) {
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
		t.Fatalf("start must succeed when prune fails: %+v", p.Status())
	}
	if !strings.Contains(ls.String(), "managed[a]: cache prune uv:") {
		t.Fatalf("prune failure must be logged:\n%s", ls.String())
	}
}

func TestStartPrunesCacheBeforeTheChildRuns(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  rm -rf "$UV_CACHE_DIR/archive-v0/stale"
  echo pruned > "$UV_CACHE_DIR/pruned"
fi
exit 0
`
	m, _ := testMgr(t, stubCacheTools(t, uv, "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "stale", "blob"), "stale")
	initSession(t, serve(t, p).URL, nil)
	if _, err := os.Stat(filepath.Join(cache, "uv", "archive-v0", "stale")); err == nil {
		t.Fatal("start must prune unused cache entries first")
	}
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err != nil {
		t.Fatal("start must run uv cache prune")
	}
}

func TestUpdateStillClearsTheWholeCache(t *testing.T) {
	m, _ := testMgr(t, stubCacheTools(t, "exit 0", "exit 0"))
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	initSession(t, serve(t, p).URL, nil)
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "marker"), "old")
	if err := p.Update(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache, "marker")); err == nil {
		t.Fatal("update must still clear the package cache")
	}
}

func TestPruneStoppedCachesAtBoot(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  rm -rf "$UV_CACHE_DIR/archive-v0/stale"
  echo pruned > "$UV_CACHE_DIR/pruned"
fi
exit 0
`
	m, _ := testMgr(t, stubCacheTools(t, uv, "exit 0"))
	cache, _ := m.AliasCacheDir("idle")
	writeFile(t, filepath.Join(cache, "uv", "archive-v0", "stale", "blob"), "stale")
	aside := filepath.Join(m.o.CacheDir, ".old-idle")
	writeFile(t, filepath.Join(aside, "leftover"), "old")
	m.PruneStoppedCaches()
	if _, err := os.Stat(filepath.Join(cache, "uv", "pruned")); err != nil {
		t.Fatal("boot prune must clean a stopped upstream")
	}
	if _, err := os.Stat(aside); err == nil {
		t.Fatal("leftover aside cache must be removed")
	}
}

func TestPeriodicPruneWhenStopped(t *testing.T) {
	uv := `
if [ "$1" = cache ] && [ "$2" = prune ]; then
  echo pruned >> "$UV_CACHE_DIR/pruned"
fi
exit 0
`
	m, _ := testMgr(t, func(o *Options) {
		stubCacheTools(t, uv, "exit 0")(o)
		o.PruneEvery = 40 * time.Millisecond
		o.Tick = 15 * time.Millisecond
	})
	p, _ := m.Proc(pkgSpec("a", "pkg-a"))
	cache, _ := m.AliasCacheDir("a")
	writeFile(t, filepath.Join(cache, "uv", "keep"), "x")
	waitFor2(t, "periodic prune", 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(cache, "uv", "pruned"))
		return err == nil
	})
	_ = p
}

func TestFormatBytes(t *testing.T) {
	if formatBytes(500) != "500 B" || formatBytes(2048) != "2.0 KB" || formatBytes(3<<20) != "3.0 MB" {
		t.Fatalf("%s %s %s", formatBytes(500), formatBytes(2048), formatBytes(3<<20))
	}
}
