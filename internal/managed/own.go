package managed

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// handedFile records directories whose contents have been given to their runner.
// It is written only after a full walk, so a directory that merely looks right at the
// top is walked once and repaired. The next call sees the record and does not walk.
const handedFile = ".handed.json"

// chownPath is os.Lchown. Tests replace it to observe calls and to simulate losing access.
var chownPath = lchown

// UpstreamPath reports whether path is a directory handed to one managed upstream
// (its home, work, tmp, repo or cache) or anything inside one. The startup chown of the
// data directory must not walk or re-own these: they belong to the upstream, and walking
// them is what made a restart slow.
func UpstreamPath(path, managedDir, cacheDir string) bool {
	path = filepath.Clean(path)
	if cacheDir != "" {
		if _, ok := under(cacheDir, path); ok {
			return true
		}
	}
	if managedDir == "" {
		return false
	}
	rel, ok := under(managedDir, path)
	if !ok {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// <alias>/{home,tmp,work,repo,.old-tmp}/...
	return len(parts) >= 2 && handedName(parts[1]) && aliasDirRE.MatchString(parts[0])
}

// under reports whether path is strictly inside dir.
func under(dir, path string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(dir), path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

func handedName(name string) bool {
	switch name {
	case "home", "tmp", "work", "repo", ".old-tmp":
		return true
	default:
		return false
	}
}

// handOver creates dir and gives it and everything below it to alias's runner, so its children can
// write there. The directory gets mode 0750 with skgate's own group: skgate can still enter it, and
// no other runner can. Without a runner identity it only creates the directory.
//
// The top of the directory matching the runner is not enough. A previous start can leave files
// inside owned by skgate, and once a mode-0700 subdirectory belongs to the runner a process that
// is not root cannot enter it to fix them. The walk finishes, the top is re-owned last, and only
// then is the directory recorded. An interrupted walk has no record and is repeated. Run it as
// root when the tree may already belong to the runner.
func (m *Manager) handOver(dir, alias string) error {
	_, err := m.handBack(dir, alias)
	return err
}

// handBack is handOver plus whether a walk (or a first-time hand-over) was done.
func (m *Manager) handBack(dir, alias string) (bool, error) {
	_, statErr := os.Lstat(dir)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	created := errors.Is(statErr, fs.ErrNotExist)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	as := m.runner(alias)
	if as == nil {
		return false, nil
	}
	gid := m.skgateGID()
	if !created && m.alreadyHanded(dir, as.UID) {
		if fi, err := os.Lstat(dir); err == nil {
			if u, g, ok := idsOf(fi); ok && u == as.UID && g == gid && fi.Mode().Perm() == 0o750 {
				return false, nil
			}
		}
	}
	if !created {
		if err := chownBelow(dir, as.UID, as.GID); err != nil {
			return false, err
		}
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		return false, err
	}
	if err := chownIfNeeded(dir, as.UID, gid); err != nil {
		return false, err
	}
	if err := m.markHanded(dir, as.UID); err != nil {
		return true, err
	}
	return true, nil
}

func (m *Manager) skgateGID() int {
	if m.o.Group != 0 {
		return m.o.Group
	}
	return os.Getegid()
}

func (m *Manager) skgateUID() int {
	if m.o.Owner != 0 {
		return m.o.Owner
	}
	return os.Geteuid()
}

// chownBelow gives every entry under dir, but not dir itself, to uid:gid.
// A directory is entered before it is re-owned, so a mode-0700 directory the caller can
// still list is not closed against them by the chown. Symlinks are not followed.
func chownBelow(dir string, uid, gid int) error {
	type frame struct {
		path string
		dirs []string
		n    int
		open bool
	}
	stack := []frame{{path: dir}}
	for len(stack) > 0 {
		i := len(stack) - 1
		if !stack[i].open {
			entries, err := os.ReadDir(stack[i].path)
			if err != nil {
				return err
			}
			var dirs []string
			for _, e := range entries {
				p := filepath.Join(stack[i].path, e.Name())
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					dirs = append(dirs, p)
					continue
				}
				if err := chownIfNeeded(p, uid, gid); err != nil {
					return err
				}
			}
			stack[i].dirs = dirs
			stack[i].open = true
		}
		if stack[i].n < len(stack[i].dirs) {
			next := stack[i].dirs[stack[i].n]
			stack[i].n++
			stack = append(stack, frame{path: next})
			continue
		}
		path := stack[i].path
		stack = stack[:len(stack)-1]
		if path == dir {
			continue
		}
		if err := chownIfNeeded(path, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func chownIfNeeded(path string, uid, gid int) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if u, g, ok := idsOf(fi); ok && u == uid && g == gid {
		return nil
	}
	return chownPath(path, uid, gid)
}

// RestoreOwned gives each existing upstream directory back to the uid stored in
// .runner-ids.json. Call it as root, before privileges are dropped, so a mode-0700
// directory the upstream already owns can be entered and repaired. uid and gid are
// skgate's own ids, used for the record of the walk so skgate can still read it
// after it drops root. Directories already recorded as done are not walked.
// walked is how many needed a walk; present is how many existed.
func RestoreOwned(managedDir, cacheDir string, uid, gid int) (walked, present int, err error) {
	if managedDir == "" {
		return 0, 0, nil
	}
	b, rerr := os.ReadFile(filepath.Join(managedDir, runnerIDsFile))
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, rerr
	}
	var ids map[string]int
	if json.Unmarshal(b, &ids) != nil || len(ids) == 0 {
		return 0, 0, nil
	}
	m := &Manager{o: Options{Dir: managedDir, CacheDir: cacheDir, RunAs: &RunAs{UID: 1, GID: 1}, Group: gid, Owner: uid}}
	m.ids = map[string]int{}
	var aliases []string
	for alias, id := range ids {
		if !aliasDirRE.MatchString(alias) || id < RunnerIDBase || id >= RunnerIDBase+RunnerIDCount {
			continue
		}
		m.ids[alias] = id
		aliases = append(aliases, alias)
	}
	var errs []error
	for _, alias := range aliases {
		for _, p := range upstreamDirs(managedDir, cacheDir, alias) {
			if _, e := os.Lstat(p); e != nil {
				continue
			}
			present++
			did, e := m.handBack(p, alias)
			if e != nil {
				errs = append(errs, e)
				continue
			}
			if did {
				walked++
			}
		}
	}
	return walked, present, errors.Join(errs...)
}

func upstreamDirs(managedDir, cacheDir, alias string) []string {
	base := filepath.Join(managedDir, alias)
	out := []string{
		filepath.Join(base, "home"),
		filepath.Join(base, "tmp"),
		filepath.Join(base, "work"),
		filepath.Join(base, "repo"),
		filepath.Join(base, ".old-tmp"),
	}
	if cacheDir != "" {
		out = append(out, filepath.Join(cacheDir, alias), filepath.Join(cacheDir, ".old-"+alias))
	}
	return out
}

func (m *Manager) alreadyHanded(dir string, uid int) bool {
	m.handMu.Lock()
	defer m.handMu.Unlock()
	got, ok := m.readHanded()[filepath.Clean(dir)]
	return ok && got == uid
}

func (m *Manager) markHanded(dir string, uid int) error {
	if m.o.Dir == "" {
		return nil
	}
	m.handMu.Lock()
	defer m.handMu.Unlock()
	marks := m.readHanded()
	if marks == nil {
		marks = map[string]int{}
	}
	marks[filepath.Clean(dir)] = uid
	b, err := json.Marshal(marks)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.o.Dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(m.o.Dir, handedFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	// The walk runs as root. The record has to belong to skgate, or the next hand-over,
	// after the privilege drop, cannot read it and tries to walk private directories.
	if err := os.Lchown(tmp, m.skgateUID(), m.skgateGID()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(m.o.Dir, handedFile))
}

func (m *Manager) readHanded() map[string]int {
	out := map[string]int{}
	if m.o.Dir == "" {
		return out
	}
	b, err := os.ReadFile(filepath.Join(m.o.Dir, handedFile))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}
