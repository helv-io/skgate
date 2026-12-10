package managed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestUpstreamPath(t *testing.T) {
	const (
		managedDir = "/data/managed"
		cacheDir   = "/data/cache/managed"
	)
	yes := []string{
		"/data/managed/vault/home",
		"/data/managed/vault/home/.config/CLI Tool/data.json",
		"/data/managed/vault/tmp/x",
		"/data/managed/vault/work",
		"/data/managed/vault/repo/pkg",
		"/data/managed/vault/.old-tmp",
		"/data/cache/managed/vault",
		"/data/cache/managed/vault/npm/pkg",
		"/data/cache/managed/.old-vault/npm",
	}
	no := []string{
		"/data/managed",
		"/data/managed/vault",
		"/data/managed/vault/source",
		"/data/managed/.logs/vault.json",
		"/data/managed/.runner-ids.json",
		"/data/cache/managed",
		"/data/cache/npm/pkg",
		"/data/managed-other/vault/home",
		"/etc/passwd",
	}
	for _, p := range yes {
		if !UpstreamPath(p, managedDir, cacheDir) {
			t.Errorf("want upstream: %s", p)
		}
	}
	for _, p := range no {
		if UpstreamPath(p, managedDir, cacheDir) {
			t.Errorf("want not upstream: %s", p)
		}
	}
}

// Re-owning a directory before listing it would hide the files inside a mode-0700
// directory. The nested file has to be handed back first.
func TestChownBelowEntersBeforeReowning(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "private")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(private, "data.json")
	if err := os.WriteFile(data, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := chownPath
	var got []string
	chownPath = func(p string, _, _ int) error {
		got = append(got, p)
		if st, err := os.Lstat(p); err == nil && st.IsDir() {
			return os.Chmod(p, 0)
		}
		return nil
	}
	t.Cleanup(func() {
		chownPath = orig
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	if err := chownBelow(dir, 61153, 61153); err != nil {
		t.Fatal(err)
	}
	fileAt, dirAt := -1, -1
	for i, p := range got {
		switch p {
		case data:
			fileAt = i
		case private:
			dirAt = i
		}
	}
	if fileAt < 0 || dirAt < 0 || fileAt > dirAt {
		t.Fatalf("nested file must be handed back before its private directory: %v", got)
	}
}

func TestHandBackFixesNestedPrivateFilesAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root := t.TempDir()
	managedDir := filepath.Join(root, "managed")
	cacheDir := filepath.Join(root, "cache", "managed")
	if err := os.MkdirAll(managedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	const (
		alias  = "vault"
		runner = 61153
		skgid  = 1000
	)
	b, _ := json.Marshal(map[string]int{alias: runner})
	if err := os.WriteFile(filepath.Join(managedDir, runnerIDsFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(managedDir, alias, "home")
	private := filepath.Join(home, ".config", "CLI Tool")
	data := filepath.Join(private, "data.json")
	cachePrivate := filepath.Join(cacheDir, alias, "npm")
	cacheFile := filepath.Join(cachePrivate, "pkg")
	for _, p := range []string{data, cacheFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The top looks finished: runner uid, skgate's group, mode 0750. The private
	// directory and the file inside it are the broken state a restart used to leave.
	if err := os.Lchown(home, runner, skgid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(home, ".config"), private, cachePrivate} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Lchown(p, runner, runner); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Lchown(data, skgid, skgid); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(cacheFile, skgid, skgid); err != nil {
		t.Fatal(err)
	}

	orig := chownPath
	var calls int
	chownPath = func(p string, uid, gid int) error {
		calls++
		return orig(p, uid, gid)
	}
	t.Cleanup(func() { chownPath = orig })

	walked, present, err := RestoreOwned(managedDir, cacheDir, skgid, skgid)
	if err != nil {
		t.Fatal(err)
	}
	if walked != 2 || present != 2 {
		t.Fatalf("walked=%d present=%d, want 2 2", walked, present)
	}
	if u, g := mustIDs(t, data); u != runner || g != runner {
		t.Fatalf("data.json %d:%d", u, g)
	}
	if u, g := mustIDs(t, cacheFile); u != runner || g != runner {
		t.Fatalf("cache file %d:%d", u, g)
	}
	if fi, err := os.Lstat(private); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("private dir %v %v", fi, err)
	}
	if u, g := mustIDs(t, private); u != runner || g != runner {
		t.Fatalf("private dir owner %d:%d", u, g)
	}
	if u, g := mustIDs(t, home); u != runner || g != skgid {
		t.Fatalf("home %d:%d, want %d:%d", u, g, runner, skgid)
	}
	if fi, _ := os.Lstat(home); fi.Mode().Perm() != 0o750 {
		t.Fatalf("home mode %v", fi.Mode().Perm())
	}
	if calls == 0 {
		t.Fatal("the repair did not chown anything")
	}
	if u, g := mustIDs(t, filepath.Join(managedDir, handedFile)); u != skgid || g != skgid {
		t.Fatalf("hand-back record %d:%d, want %d:%d", u, g, skgid, skgid)
	}
	calls = 0
	walked, present, err = RestoreOwned(managedDir, cacheDir, skgid, skgid)
	if err != nil {
		t.Fatal(err)
	}
	if walked != 0 || present != 2 || calls != 0 {
		t.Fatalf("second pass walked=%d present=%d chowns=%d, want 0 2 0", walked, present, calls)
	}
}

func mustIDs(t *testing.T, path string) (int, int) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	u, g, ok := idsOf(fi)
	if !ok {
		t.Fatalf("no owner for %s", path)
	}
	return u, g
}
