package main

import (
	"github.com/helv-io/skgate/internal/managed"

	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/helv-io/skgate/internal/config"
)

// Default unprivileged identity the server runs as (override with PUID / PGID).
const (
	defaultPUID = 1000
	defaultPGID = 1000
)

// nobodyID is the uid and gid of nobody and nogroup, the identity managed servers run as.
const nobodyID = 65534

const nobodyWhy = "that is nobody/nogroup, the identity managed servers run as; skgate needs access to SECRETS_KEY and the database, which they must not have"

// refuseNobody is the startup check: skgate must not itself run as nobody or nogroup.
func refuseNobody(uid, gid int) error {
	if uid == nobodyID || gid == nobodyID {
		return fmt.Errorf("running as uid=%d gid=%d: %s", uid, gid, nobodyWhy)
	}
	if runnerID(uid) || runnerID(gid) {
		return fmt.Errorf("running as uid=%d gid=%d: %s", uid, gid, runnerWhy)
	}
	return nil
}

// runnerID reports whether n is in the range of ids managed servers run as (one per upstream).
func runnerID(n int) bool {
	return n >= managed.RunnerIDBase && n < managed.RunnerIDBase+managed.RunnerIDCount
}

var runnerWhy = fmt.Sprintf("ids %d-%d are the ones managed servers run as; skgate needs access to SECRETS_KEY and the database, which they must not have",
	managed.RunnerIDBase, managed.RunnerIDBase+managed.RunnerIDCount-1)

// targetIDs computes the uid:gid the server must run as from PUID / PGID.
// Empty values fall back to 1000. Root (0) is rejected: skgate never serves as root.
func targetIDs(getenv func(string) string) (uid, gid int, err error) {
	uid, err = parseID("PUID", getenv("PUID"), defaultPUID)
	if err != nil {
		return 0, 0, err
	}
	gid, err = parseID("PGID", getenv("PGID"), defaultPGID)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func parseID(name, val string, def int) (int, error) {
	val = strings.TrimSpace(val)
	if val == "" {
		return def, nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 || n > 1<<31-2 {
		return 0, fmt.Errorf("%s=%q is not a valid id", name, val)
	}
	if n == 0 {
		return 0, fmt.Errorf("%s=0 refused: skgate never runs as root", name)
	}
	if n == nobodyID {
		return 0, fmt.Errorf("%s=%d refused: %s", name, n, nobodyWhy)
	}
	if runnerID(n) {
		return 0, fmt.Errorf("%s=%d refused: %s", name, n, runnerWhy)
	}
	return n, nil
}

// dataDir is the directory that must be writable by the server (parent of DB_PATH).
func dataDir(dbPath string) string { return filepath.Dir(dbPath) }

// needsDrop reports whether startup must chown and drop privileges (only when running as root).
func needsDrop(euid int) bool { return euid == 0 }

// needsChown reports whether an entry owned by curUID:curGID must be re-owned to uid:gid.
func needsChown(curUID, curGID, uid, gid int) bool { return curUID != uid || curGID != gid }

// ownerStamp records that the data directory (aside from managed upstream trees) belongs to uid:gid.
// The next start reads it and the top of the directory instead of walking the tree.
const ownerStamp = ".skgate-owner"

// chownSeen, when set, is called for every path the data-dir walk visits. Tests use it.
var chownSeen func(string)

// chownTree recursively chowns root to uid:gid, touching only entries whose ownership differs.
// Symlinks are not followed (lchown). skip, when set, keeps a path (and, for a directory,
// everything under it) out of the walk. It is best effort: errors are logged and counted, never fatal.
func chownTree(root string, uid, gid int, skip func(string, fs.DirEntry) bool) (changed, failed int) {
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if chownSeen != nil {
			chownSeen(p)
		}
		if err != nil {
			log.Printf("privdrop: chown skip %s: %v", p, err)
			failed++
			return nil
		}
		if p != root && skip != nil && skip(p, d) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			log.Printf("privdrop: stat %s: %v", p, err)
			failed++
			return nil
		}
		cu, cg, ok := fileOwner(fi)
		if ok && !needsChown(cu, cg, uid, gid) {
			return nil
		}
		if err := os.Lchown(p, uid, gid); err != nil {
			log.Printf("privdrop: chown %s to %d:%d failed: %v", p, uid, gid, err)
			failed++
			return nil
		}
		changed++
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		log.Printf("privdrop: walk %s: %v", root, walkErr)
		failed++
	}
	return changed, failed
}

// skipUpstream reports paths the data-dir chown must not touch: a managed upstream's own
// directories, and anything already owned by a runner uid.
func skipUpstream(managedDir, cacheDir string) func(string, fs.DirEntry) bool {
	return func(p string, d fs.DirEntry) bool {
		if fi, err := d.Info(); err == nil {
			if u, _, ok := fileOwner(fi); ok && runnerID(u) {
				return true
			}
		}
		return managed.UpstreamPath(p, managedDir, cacheDir)
	}
}

// ownershipCurrent reports whether dir can be left alone: the stamp names uid:gid and the
// directory itself, plus each immediate child that is not an upstream tree, already matches.
func ownershipCurrent(dir string, uid, gid int, managedDir, cacheDir string) bool {
	su, sg, ok := readOwnerStamp(dir)
	if !ok || su != uid || sg != gid {
		return false
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	if cu, cg, ok := fileOwner(fi); !ok || needsChown(cu, cg, uid, gid) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			return false
		}
		p := filepath.Join(dir, e.Name())
		if u, _, ok := fileOwner(fi); ok && runnerID(u) {
			continue
		}
		if managed.UpstreamPath(p, managedDir, cacheDir) {
			continue
		}
		if cu, cg, ok := fileOwner(fi); !ok || needsChown(cu, cg, uid, gid) {
			return false
		}
	}
	return true
}

func readOwnerStamp(dir string) (uid, gid int, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, ownerStamp))
	if err != nil {
		return 0, 0, false
	}
	u, g, found := strings.Cut(strings.TrimSpace(string(b)), ":")
	if !found {
		return 0, 0, false
	}
	uid, e1 := strconv.Atoi(u)
	gid, e2 := strconv.Atoi(g)
	if e1 != nil || e2 != nil || uid < 0 || gid < 0 {
		return 0, 0, false
	}
	return uid, gid, true
}

func writeOwnerStamp(dir string, uid, gid int) error {
	p := filepath.Join(dir, ownerStamp)
	if err := os.WriteFile(p, []byte(fmt.Sprintf("%d:%d\n", uid, gid)), 0o600); err != nil {
		return err
	}
	return os.Lchown(p, uid, gid)
}

// ownData chowns dir to uid:gid, except managed upstream trees, which keep their own owners.
// When the stamp and the top of dir already match, it does not walk. A walk that fails to
// re-own something does not write the stamp, so the next start tries again.
func ownData(dir, managedDir, cacheDir string, uid, gid int) (changed, failed int) {
	if ownershipCurrent(dir, uid, gid, managedDir, cacheDir) {
		return 0, 0
	}
	changed, failed = chownTree(dir, uid, gid, skipUpstream(managedDir, cacheDir))
	if failed == 0 {
		if err := writeOwnerStamp(dir, uid, gid); err != nil {
			log.Printf("privdrop: owner stamp %s: %v", dir, err)
		}
	}
	return changed, failed
}

// prepareAndDrop is called at startup. If the process is not root (for example compose sets
// `user:`), it does nothing. If root, it creates and chowns the data dir to PUID:PGID, gives
// managed upstream directories back to their runners (as root, so a private subdirectory can
// be entered), and then permanently drops to that identity. It returns an error if the drop
// cannot be completed and verified; the caller must then refuse to serve.
func prepareAndDrop(dbPath, managedDir, cacheDir string) error {
	if !needsDrop(os.Geteuid()) {
		log.Printf("privdrop: running as uid=%d gid=%d, no chown/drop needed", os.Geteuid(), os.Getegid())
		return nil
	}
	uid, gid, err := targetIDs(os.Getenv)
	if err != nil {
		return err
	}
	dir := dataDir(dbPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		log.Printf("privdrop: mkdir %s: %v (continuing)", dir, err)
	}
	if ownershipCurrent(dir, uid, gid, managedDir, cacheDir) {
		log.Printf("privdrop: data dir %s already owned by %d:%d", dir, uid, gid)
	} else {
		changed, failed := ownData(dir, managedDir, cacheDir, uid, gid)
		switch {
		case failed > 0:
			log.Printf("privdrop: WARNING data dir %s: %d entries re-owned to %d:%d, %d failed (server may not be able to write)", dir, changed, uid, gid, failed)
		case changed > 0:
			log.Printf("privdrop: data dir %s: re-owned %d entries to %d:%d", dir, changed, uid, gid)
		default:
			log.Printf("privdrop: data dir %s already owned by %d:%d", dir, uid, gid)
		}
	}
	if config.ManagedAvailable() {
		walked, present, rerr := managed.RestoreOwned(managedDir, cacheDir, uid, gid)
		if rerr != nil {
			log.Printf("privdrop: WARNING giving managed directories back: %v", rerr)
		}
		switch {
		case walked > 0:
			log.Printf("privdrop: gave %d managed directories back to their upstreams", walked)
		case present > 0:
			log.Printf("privdrop: managed directories already with their upstreams")
		}
	}
	if err := dropPrivileges(uid, gid, config.ManagedAvailable()); err != nil {
		return err
	}
	log.Printf("privdrop: dropped root, now running as uid=%d gid=%d", os.Getuid(), os.Getgid())
	return nil
}

// privateDB takes group and other access off the database files, which older versions created as
// 0644. The key file next to them is 0600 already.
func privateDB(dbPath string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Chmod(dbPath+suffix, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("privdrop: chmod %s: %v", dbPath+suffix, err)
		}
	}
}
