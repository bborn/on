package cleanup

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Mirror expiry. `on exec` leaves one mirror per source worktree under
// <workdir>/.on-mirrors and never removes it; they reach several GB each.
//
// A mirror is removed when it has been idle MirrorIdle (7 days), or MirrorGone
// (1 day) when the worktree it was synced from no longer exists. Idle is the
// newest of the directory's own mtime, the prepare stamp, and the `.used` stamp
// that `on exec` touches at the start of every run. The stamps live beside the
// mirrors, not inside them, so rsync --delete cannot erase them.
//
// A mirror with a process running in it is never removed.
const (
	mirrorRoot  = ".on-mirrors"
	stampDir    = ".stamps"
	DefaultIdle = 7 * 24 * time.Hour
	DefaultGone = 24 * time.Hour
)

func (o *Options) expireMirrors() error {
	var removed, kept int
	var freed int64
	for _, root := range o.MirrorRoots {
		root = filepath.Clean(root)
		if filepath.Base(root) != mirrorRoot {
			o.logf("mirrors: ignoring %s (not a %s directory)", root, mirrorRoot)
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			if !os.IsNotExist(err) {
				o.logf("mirrors: %s: %v", root, err)
			}
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			dir := filepath.Join(root, name)
			// Only real directories directly under the root: a symlink could
			// point anywhere, and RemoveAll must never follow one out.
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
				continue
			}
			why, remove := o.mirrorVerdict(root, name, dir, cwdsInUse(), !o.DryRun)
			if !remove {
				kept++
				continue
			}
			size := dirSize(dir) // slow on a big mirror; the checks below are redone after it
			if o.DryRun {
				o.logf("mirrors: would remove %s (%s, %.1f GB)", name, why, float64(size)/1e9)
				removed++
				freed += size
				continue
			}
			// Take the per-mirror lock `on exec` holds for a whole run, then ask
			// again with a fresh look at the processes and stamps: minutes may
			// have passed since the first verdict.
			lock, err := os.OpenFile(filepath.Join(root, stampDir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				os.MkdirAll(filepath.Join(root, stampDir), 0o755)
				lock, err = os.OpenFile(filepath.Join(root, stampDir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
			}
			if err != nil {
				o.logf("mirrors: keeping %s: cannot take its lock: %v", name, err)
				kept++
				continue
			}
			if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
				lock.Close()
				o.logf("mirrors: keeping %s: a run holds it", name)
				kept++
				continue
			}
			if why, remove = o.mirrorVerdict(root, name, dir, cwdsInUse(), false); !remove {
				lock.Close()
				o.logf("mirrors: keeping %s: %s", name, orSaid(why, "used since the first check"))
				kept++
				continue
			}
			err = os.RemoveAll(dir)
			// The lock file stays: a run waiting on it would otherwise lock a
			// file nobody else can see.
			lock.Close()
			if err != nil {
				o.logf("mirrors: removing %s: %v", name, err)
				kept++
				continue
			}
			for _, sfx := range []string{"", ".used", ".src", ".seen"} {
				os.Remove(filepath.Join(root, stampDir, name+sfx))
			}
			o.logf("mirrors: removed %s (%s, %.1f GB)", name, why, float64(size)/1e9)
			removed++
			freed += size
		}
	}
	verb := "removed"
	if o.DryRun {
		verb = "would remove"
	}
	o.logf("mirrors: %s %d, kept %d, %.1f GB", verb, removed, kept, float64(freed)/1e9)
	return nil
}

// mirrorVerdict says whether a mirror should go, and why. When mark is set, a
// mirror that no client has ever stamped is given its grace period (see below).
func (o *Options) mirrorVerdict(root, name, dir string, busy []string, mark bool) (string, bool) {
	for _, c := range busy {
		if c == dir || strings.HasPrefix(c, dir+"/") {
			return "in use", false
		}
	}
	stamps := filepath.Join(root, stampDir, name)
	last := mtime(dir)
	for _, p := range []string{stamps, stamps + ".used"} {
		if t := mtime(p); t.After(last) {
			last = t
		}
	}
	if used := mtime(stamps + ".used"); used.IsZero() {
		// Nobody has stamped this mirror: it predates the stamps, or an older
		// `on` (a laptop's, over ssh) is the one using it. rsync -a gives the
		// directory its source's mtime, so the directory says nothing about
		// use. Two safer signals: files a run writes inside it (logs, tmp,
		// coverage) and the first time cleanup saw it, so nothing is removed
		// before it has been idle for a full period of our own watching.
		if t := shallowNewest(dir); t.After(last) {
			last = t
		}
		seen := mtime(stamps + ".seen")
		if seen.IsZero() {
			if mark {
				os.MkdirAll(filepath.Join(root, stampDir), 0o755)
				if f, err := os.Create(stamps + ".seen"); err == nil {
					f.Close()
					os.Chtimes(stamps+".seen", o.Now(), o.Now())
				}
			}
			seen = o.Now()
		}
		if seen.After(last) {
			last = seen
		}
	}
	idle := o.Now().Sub(last)

	// Only a source recorded on this machine can be called gone.
	if src, err := os.ReadFile(stamps + ".src"); err == nil {
		if p := strings.TrimSpace(string(src)); filepath.IsAbs(p) {
			if _, err := os.Stat(p); os.IsNotExist(err) && idle > o.MirrorGone {
				return "source worktree gone, idle " + days(idle), true
			}
		}
	}
	if idle > o.MirrorIdle {
		return "idle " + days(idle), true
	}
	return "", false
}

func orSaid(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// shallowNewest is the newest mtime of the entries in dir and one level below.
func shallowNewest(dir string) time.Time {
	var newest time.Time
	top, _ := os.ReadDir(dir)
	for _, e := range top {
		if fi, err := e.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		if e.IsDir() {
			sub, _ := os.ReadDir(filepath.Join(dir, e.Name()))
			for _, s := range sub {
				if fi, err := s.Info(); err == nil && fi.ModTime().After(newest) {
					newest = fi.ModTime()
				}
			}
		}
	}
	return newest
}

func mtime(p string) time.Time {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func days(d time.Duration) string {
	return strings.TrimSuffix(time.Duration(d.Hours()/24*float64(time.Hour)).String(), "h0m0s") + "d"
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// cwdsInUse lists the working directories of every process we can see. Best
// effort: without /proc (macOS) it returns nothing.
func cwdsInUse() []string {
	var out []string
	links, _ := filepath.Glob("/proc/[0-9]*/cwd")
	for _, l := range links {
		if t, err := os.Readlink(l); err == nil {
			out = append(out, t)
		}
	}
	return out
}
