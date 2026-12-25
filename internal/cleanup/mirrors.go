package cleanup

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	busy := cwdsInUse()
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
			why, remove := o.mirrorVerdict(root, name, dir, busy)
			if !remove {
				kept++
				continue
			}
			size := dirSize(dir)
			if o.DryRun {
				o.logf("mirrors: would remove %s (%s, %.1f GB)", name, why, float64(size)/1e9)
				removed++
				freed += size
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				o.logf("mirrors: removing %s: %v", name, err)
				kept++
				continue
			}
			for _, sfx := range []string{"", ".used", ".src"} {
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

// mirrorVerdict says whether a mirror should go, and why.
func (o *Options) mirrorVerdict(root, name, dir string, busy []string) (string, bool) {
	for _, c := range busy {
		if c == dir || strings.HasPrefix(c, dir+"/") {
			return "in use", false
		}
	}
	last := mtime(dir)
	for _, p := range []string{
		filepath.Join(root, stampDir, name),
		filepath.Join(root, stampDir, name+".used"),
	} {
		if t := mtime(p); t.After(last) {
			last = t
		}
	}
	idle := o.Now().Sub(last)

	if src, err := os.ReadFile(filepath.Join(root, stampDir, name+".src")); err == nil {
		if p := strings.TrimSpace(string(src)); p != "" {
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
