package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestTargetIDs(t *testing.T) {
	cases := []struct {
		name     string
		env      map[string]string
		uid, gid int
		wantErr  bool
	}{
		{"defaults", nil, 1000, 1000, false},
		{"custom", map[string]string{"PUID": "1500", "PGID": "1600"}, 1500, 1600, false},
		{"only puid", map[string]string{"PUID": "99"}, 99, 1000, false},
		{"spaces", map[string]string{"PUID": " 42 ", "PGID": " 43"}, 42, 43, false},
		{"empty strings", map[string]string{"PUID": "", "PGID": ""}, 1000, 1000, false},
		{"root uid refused", map[string]string{"PUID": "0"}, 0, 0, true},
		{"root gid refused", map[string]string{"PGID": "0"}, 0, 0, true},
		{"nobody uid refused", map[string]string{"PUID": "65534"}, 0, 0, true},
		{"nogroup gid refused", map[string]string{"PGID": "65534"}, 0, 0, true},
		{"garbage", map[string]string{"PUID": "abc"}, 0, 0, true},
		{"negative", map[string]string{"PGID": "-5"}, 0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			uid, gid, err := targetIDs(env(c.env))
			if (err != nil) != c.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, c.wantErr)
			}
			if !c.wantErr && (uid != c.uid || gid != c.gid) {
				t.Fatalf("got %d:%d want %d:%d", uid, gid, c.uid, c.gid)
			}
		})
	}
}

func TestNeedsDrop(t *testing.T) {
	if !needsDrop(0) || needsDrop(1000) || needsDrop(65532) {
		t.Fatal("needsDrop must be true only for euid 0")
	}
}

func TestNeedsChown(t *testing.T) {
	if needsChown(1000, 1000, 1000, 1000) {
		t.Fatal("same owner must not chown")
	}
	if !needsChown(0, 1000, 1000, 1000) || !needsChown(1000, 0, 1000, 1000) || !needsChown(0, 0, 1000, 1000) {
		t.Fatal("differing owner must chown")
	}
}

func TestDataDir(t *testing.T) {
	if got := dataDir("/data/skgate.db"); got != "/data" {
		t.Fatalf("got %q", got)
	}
	if got := dataDir("/srv/x/y/db.sqlite"); got != "/srv/x/y" {
		t.Fatalf("got %q", got)
	}
}

// Chowning to the current owner must be a no-op, and must not fail or count changes.
func TestChownTreeNoopWhenOwnerMatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "b", "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, failed := chownTree(dir, os.Getuid(), os.Getgid(), nil)
	if changed != 0 || failed != 0 {
		t.Fatalf("changed=%d failed=%d, want 0 0", changed, failed)
	}
}

func TestChownTreeMissingDirIsNotFatal(t *testing.T) {
	_, failed := chownTree(filepath.Join(t.TempDir(), "nope"), 1000, 1000, nil)
	if failed == 0 {
		t.Log("missing dir reported without failure count (ok)")
	}
}

// When root, chown for real to another id and check it took effect.
func TestChownTreeAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	changed, failed := chownTree(dir, 1234, 5678, nil)
	if failed != 0 || changed != 2 {
		t.Fatalf("changed=%d failed=%d", changed, failed)
	}
	fi, _ := os.Lstat(f)
	if u, g, ok := fileOwner(fi); ok && (u != 1234 || g != 5678) {
		t.Fatalf("owner %d:%d", u, g)
	}
	if c, _ := chownTree(dir, 1234, 5678, nil); c != 0 {
		t.Fatalf("second pass changed %d, want 0", c)
	}
}

func TestPrepareAndDropSkipsWhenNotRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("would drop privileges of the test process")
	}
	if err := prepareAndDrop(filepath.Join(t.TempDir(), "x.db"), "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestRefuseNobody(t *testing.T) {
	for _, c := range [][2]int{{65534, 65534}, {65534, 1000}, {1000, 65534}, {61000, 1000}, {1000, 64999}} {
		err := refuseNobody(c[0], c[1])
		if err == nil || !strings.Contains(err.Error(), "SECRETS_KEY") || strings.Contains(err.Error(), "\n") {
			t.Errorf("%v: %v", c, err)
		}
	}
	for _, c := range [][2]int{{1000, 1000}, {0, 0}, {65532, 65532}, {60999, 65000}} {
		if err := refuseNobody(c[0], c[1]); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
}

func TestPrivateDBTakesAwayGroupAndOtherAccess(t *testing.T) {
	db := filepath.Join(t.TempDir(), "s.db")
	for _, f := range []string{db, db + "-wal", db + "-shm"} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	privateDB(db) // a missing -journal is fine
	for _, f := range []string{db, db + "-wal", db + "-shm"} {
		if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", f, fi.Mode().Perm())
		}
	}
}

func TestOwnershipCurrentNeedsStampAndTop(t *testing.T) {
	dir := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	if ownershipCurrent(dir, uid, gid, "", "") {
		t.Fatal("missing stamp must not count as done")
	}
	if err := os.WriteFile(filepath.Join(dir, ownerStamp), []byte("5:5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ownershipCurrent(dir, uid, gid, "", "") {
		t.Fatal("a stamp for another id must not count")
	}
	if err := os.WriteFile(filepath.Join(dir, ownerStamp), []byte(itoa(uid)+":"+itoa(gid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !ownershipCurrent(dir, uid, gid, "", "") {
		t.Fatal("stamp and top match")
	}
	if err := os.WriteFile(filepath.Join(dir, "extra"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !ownershipCurrent(dir, uid, gid, "", "") {
		t.Fatal("a child we already own must not force a walk")
	}
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func TestOwnDataSkipsWalkWhenStampMatches(t *testing.T) {
	dir := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	nested := filepath.Join(dir, "sub", "f")
	if err := os.MkdirAll(filepath.Dir(nested), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var n int
	chownSeen = func(string) { n++ }
	t.Cleanup(func() { chownSeen = nil })
	if _, failed := ownData(dir, "", "", uid, gid); failed != 0 || n == 0 {
		t.Fatalf("first pass failed=%d seen=%d", failed, n)
	}
	if _, err := os.Stat(filepath.Join(dir, ownerStamp)); err != nil {
		t.Fatal(err)
	}
	n = 0
	changed, failed := ownData(dir, "", "", uid, gid)
	if changed != 0 || failed != 0 || n != 0 {
		t.Fatalf("second pass changed=%d failed=%d seen=%d", changed, failed, n)
	}
}

func TestChownTreeDoesNotDescendIntoUpstreamPaths(t *testing.T) {
	dir := t.TempDir()
	managedDir := filepath.Join(dir, "managed")
	cacheDir := filepath.Join(dir, "cache", "managed")
	data := filepath.Join(managedDir, "vault", "home", ".config", "CLI Tool", "data.json")
	source := filepath.Join(managedDir, "vault", "source")
	cacheFile := filepath.Join(cacheDir, "vault", "npm", "pkg")
	db := filepath.Join(dir, "skgate.db")
	for _, p := range []string{data, source, cacheFile, db} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	chownSeen = func(p string) { seen[p] = true }
	t.Cleanup(func() { chownSeen = nil })
	if _, failed := chownTree(dir, os.Getuid(), os.Getgid(), skipUpstream(managedDir, cacheDir)); failed != 0 {
		t.Fatalf("failed=%d", failed)
	}
	if seen[data] || seen[cacheFile] {
		t.Fatalf("walk entered an upstream tree: data=%v cache=%v", seen[data], seen[cacheFile])
	}
	if !seen[source] || !seen[db] {
		t.Fatalf("walk missed skgate's own files: source=%v db=%v", seen[source], seen[db])
	}
}

func TestDataChownLeavesUpstreamTreesAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	managedDir := filepath.Join(dir, "managed")
	cacheDir := filepath.Join(dir, "cache", "managed")
	home := filepath.Join(managedDir, "vault", "home")
	private := filepath.Join(home, ".config", "CLI Tool")
	data := filepath.Join(private, "data.json")
	kept := filepath.Join(private, "kept")
	odd := filepath.Join(managedDir, "vault", "extra", "nested")
	source := filepath.Join(managedDir, "vault", "source")
	cacheFile := filepath.Join(cacheDir, "vault", "npm", "pkg")
	db := filepath.Join(dir, "skgate.db")
	for _, p := range []string{data, kept, odd, source, cacheFile, db} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const runner = 61153
	for _, p := range []string{home, filepath.Join(home, ".config"), private, filepath.Join(cacheDir, "vault"), filepath.Dir(cacheFile)} {
		if err := os.Lchown(p, runner, runner); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(kept, runner, runner); err != nil {
		t.Fatal(err)
	}
	// A runner-owned directory that is not one of the known names is still left alone.
	if err := os.Lchown(filepath.Dir(odd), runner, runner); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(odd, runner, runner); err != nil {
		t.Fatal(err)
	}
	// data.json and the cache file stay root-owned, inside trees the global pass must not enter.
	seen := map[string]bool{}
	chownSeen = func(p string) { seen[p] = true }
	t.Cleanup(func() { chownSeen = nil })
	if _, failed := ownData(dir, managedDir, cacheDir, 1000, 1000); failed != 0 {
		t.Fatalf("failed=%d", failed)
	}
	if u, g := mustOwner(t, data); u != 0 || g != 0 {
		t.Fatalf("global pass re-owned upstream data.json to %d:%d", u, g)
	}
	if u, g := mustOwner(t, kept); u != runner || g != runner {
		t.Fatalf("global pass re-owned runner file to %d:%d", u, g)
	}
	if u, g := mustOwner(t, odd); u != runner || g != runner {
		t.Fatalf("global pass re-owned runner tree to %d:%d", u, g)
	}
	if u, g := mustOwner(t, cacheFile); u != 0 || g != 0 {
		t.Fatalf("global pass re-owned cache file to %d:%d", u, g)
	}
	if u, g := mustOwner(t, source); u != 1000 || g != 1000 {
		t.Fatalf("source %d:%d, want 1000:1000", u, g)
	}
	if u, g := mustOwner(t, db); u != 1000 || g != 1000 {
		t.Fatalf("db %d:%d, want 1000:1000", u, g)
	}
	if seen[data] || seen[kept] || seen[cacheFile] || seen[odd] {
		t.Fatal("walk entered an upstream tree")
	}
	if fi, err := os.Lstat(private); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("private dir mode %v %v", fi, err)
	}
	seen = map[string]bool{}
	if changed, failed := ownData(dir, managedDir, cacheDir, 1000, 1000); changed != 0 || failed != 0 || len(seen) != 0 {
		t.Fatalf("second pass changed=%d failed=%d seen=%d", changed, failed, len(seen))
	}
	// A new top-level file forces one more walk, which still leaves the upstream tree alone.
	extra := filepath.Join(dir, "extra")
	if err := os.WriteFile(extra, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(extra, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, failed := ownData(dir, managedDir, cacheDir, 1000, 1000); failed != 0 {
		t.Fatal(failed)
	}
	if u, _ := mustOwner(t, extra); u != 1000 {
		t.Fatalf("extra %d", u)
	}
	if u, _ := mustOwner(t, data); u != 0 {
		t.Fatalf("upstream file changed on the forced walk: %d", u)
	}
}

func mustOwner(t *testing.T, path string) (int, int) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	u, g, ok := fileOwner(fi)
	if !ok {
		t.Fatalf("no owner for %s", path)
	}
	return u, g
}
