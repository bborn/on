// Package cleanup is the nightly housekeeping for a test host: it drops stale
// test databases, removes finished bb thread worktrees, and trims the test
// Postgres log. Every step is conservative: when it cannot tell, it keeps.
package cleanup

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Runner runs a command and returns its stdout. Tests replace it.
type Runner func(dir, name string, args ...string) (string, error)

// ExecRunner runs commands for real.
func ExecRunner(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// Options configures a run. Zero values are filled by Defaults.
type Options struct {
	DryRun bool
	// Only limits the run to some steps: "db", "worktrees", "log", "mirrors". Empty is all.
	Only map[string]bool

	PGHost string // socket directory
	PGPort string
	PGData string // data directory; holds base/<oid>/PG_VERSION and server.log
	// DBPattern selects the databases that may be dropped.
	DBPattern *regexp.Regexp
	DBAge     time.Duration

	WorktreeGlobs []string // each matches a directory of thr_<id>-<n> directories
	IdleDays      int
	BB            string // the bb binary

	LogMaxBytes int64

	// MirrorRoots are the .on-mirrors directories to expire (see mirrors.go).
	MirrorRoots []string
	MirrorIdle  time.Duration
	MirrorGone  time.Duration

	Now func() time.Time
	Out io.Writer
	Run Runner
}

// DefaultDBPattern is what the nightly run may drop: exactly the shapes the
// projects create, not bare prefixes. Names seen on ivo:
//
//	offerlab_test_task<N>[_<worker>], offerlab_test_<anything>   (OfferLab)
//	influencekit_test_task<N>[_<worker>]                          (InfluenceKit)
//	rails_test_<N>, rails_test-<N>, rails_test_efa<N>_<N>, rails_test_ik<N>-<N>
//
// A bare rails_test, or influencekit_test without a task suffix, is a fixed
// database a project reuses and is never matched.
var DefaultDBPattern = regexp.MustCompile(`^(offerlab_test_[A-Za-z0-9_]+|influencekit_test_task[0-9]+(_[0-9]+)?|rails_test_[0-9]+|rails_test-[0-9]+|rails_test_efa[0-9]+_[0-9]+|rails_test_ik[0-9]+-[0-9]+)$`)

// Defaults fills what o leaves unset.
func (o *Options) Defaults() {
	home, _ := os.UserHomeDir()
	if o.PGHost == "" {
		o.PGHost = "/tmp"
	}
	if o.PGPort == "" {
		o.PGPort = "5433"
	}
	if o.PGData == "" {
		o.PGData = filepath.Join(home, "pg-test")
	}
	if o.DBPattern == nil {
		o.DBPattern = DefaultDBPattern
	}
	if o.DBAge == 0 {
		o.DBAge = 48 * time.Hour
	}
	if len(o.WorktreeGlobs) == 0 {
		o.WorktreeGlobs = []string{filepath.Join(home, ".bb-machines", "*", "plugins", "environment-git-worktree", "host-data", "worktrees")}
	}
	if o.IdleDays == 0 {
		o.IdleDays = 14
	}
	if o.BB == "" {
		o.BB = "bb"
	}
	if o.LogMaxBytes == 0 {
		o.LogMaxBytes = 100 << 20
	}
	if o.MirrorIdle == 0 {
		o.MirrorIdle = DefaultIdle
	}
	if o.MirrorGone == 0 {
		o.MirrorGone = DefaultGone
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Run == nil {
		o.Run = ExecRunner
	}
}

func (o *Options) want(step string) bool { return len(o.Only) == 0 || o.Only[step] }

func (o *Options) logf(format string, a ...any) { fmt.Fprintf(o.Out, format+"\n", a...) }

// All runs every selected step. A failing step is reported and does not stop
// the others; the first error is returned.
func All(o Options) error {
	o.Defaults()
	var first error
	step := func(name string, f func() error) {
		if !o.want(name) {
			return
		}
		if err := f(); err != nil {
			o.logf("%s: %v", name, err)
			if first == nil {
				first = err
			}
		}
	}
	step("db", o.dropTestDatabases)
	step("worktrees", o.removeWorktrees)
	step("log", o.truncateLog)
	step("mirrors", o.expireMirrors)
	o.logf("free space on %s: %s", o.PGData, freeSpace(o.PGData))
	return first
}

func freeSpace(path string) string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return fmt.Sprintf("%.1f GB free of %.1f GB", float64(st.Bavail)*float64(st.Bsize)/1e9, float64(st.Blocks)*float64(st.Bsize)/1e9)
}

func (o *Options) psql(sql string) (string, error) {
	return o.Run("", "psql", "-h", o.PGHost, "-p", o.PGPort, "-d", "postgres", "-X", "-A", "-t", "-F", "|", "-c", sql)
}

// lastActivity is the newest modification time of any file in the database's
// directory. PG_VERSION only says when it was created, and a project that reuses
// a database across runs (a per-task database re-used by every run of that task)
// would otherwise be dropped two days after it was first made. Writes touch the
// relation files, so a database tests keep writing to stays young.
func (o *Options) lastActivity(oid string) (time.Time, error) {
	dir := filepath.Join(o.PGData, "base", oid)
	fi, err := os.Stat(filepath.Join(dir, "PG_VERSION"))
	if err != nil {
		return time.Time{}, err
	}
	newest := fi.ModTime()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, err
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest, nil
}

// dropTestDatabases drops matching databases with no connections and no file
// activity for DBAge (see lastActivity).
func (o *Options) dropTestDatabases() error {
	out, err := o.psql(`select d.oid, d.datname, (select count(*) from pg_stat_activity a where a.datname = d.datname) from pg_database d where d.datname ~ '^(offerlab_test_|rails_test_|rails_test-|influencekit_test_)' and not d.datistemplate`)
	if err != nil {
		return err
	}
	var dropped, kept int
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "|")
		if len(f) != 3 {
			continue
		}
		oid, name, conns := f[0], f[1], f[2]
		if !o.DBPattern.MatchString(name) {
			continue
		}
		last, err := o.lastActivity(oid)
		if err != nil {
			o.logf("db keep %s: cannot read its PG_VERSION", name)
			kept++
			continue
		}
		if age := o.Now().Sub(last); age < o.DBAge {
			kept++
			continue
		}
		if n, _ := strconv.Atoi(conns); n > 0 {
			o.logf("db keep %s: %d connections", name, n)
			kept++
			continue
		}
		if o.DryRun {
			o.logf("db would drop %s", name)
			dropped++
			continue
		}
		// Without FORCE, so a connection that arrived since the check wins.
		if _, err := o.psql(`DROP DATABASE "` + name + `"`); err != nil {
			o.logf("db keep %s: %v", name, err)
			kept++
			continue
		}
		o.logf("db dropped %s", name)
		dropped++
	}
	o.logf("db: %d dropped, %d kept", dropped, kept)
	return nil
}

type bbThread struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	UpdatedAt  int64  `json:"updatedAt"`
	DeletedAt  *int64 `json:"deletedAt"`
	ArchivedAt *int64 `json:"archivedAt"`
}

// lookup asks bb about one thread the list did not contain. The list can be cut
// short (the server clamps the limit), so "not in the list" proves nothing: only
// bb's own "thread not found" counts as gone; any other failure keeps the folder.
func (o *Options) lookup(id string) (t bbThread, gone bool, err error) {
	out, runErr := o.Run("", o.BB, "thread", "get", id, "--json")
	if runErr != nil {
		if strings.Contains(out, "thread_not_found") || strings.Contains(runErr.Error(), "thread_not_found") {
			return t, true, nil
		}
		return t, false, runErr
	}
	var r struct {
		Thread bbThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Thread.ID == "" {
		return t, false, fmt.Errorf("bb thread get %s: unreadable answer", id)
	}
	return r.Thread, false, nil
}

// threads reads every thread bb knows. An error, or a list that may be cut off
// at the limit, means the caller must keep everything.
func (o *Options) threads() (map[string]bbThread, error) {
	const limit = 100000
	out, err := o.Run("", o.BB, "thread", "list", "--include-archived", "--include-hidden",
		"--limit", strconv.Itoa(limit), "--json")
	if err != nil {
		return nil, err
	}
	var list []bbThread
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("bb thread list: %w", err)
	}
	if len(list) == 0 || len(list) >= limit {
		return nil, fmt.Errorf("bb thread list returned %d threads; not trusting it", len(list))
	}
	m := make(map[string]bbThread, len(list))
	for _, t := range list {
		m[t.ID] = t
	}
	return m, nil
}

var threadDir = regexp.MustCompile(`^(thr_[a-z0-9]+)-\d+$`)

// removeWorktrees removes a thread's worktree directory when the thread has been
// idle for IdleDays (or bb no longer has it) and every checkout in it is clean
// with nothing unpushed.
func (o *Options) removeWorktrees() error {
	threads, err := o.threads()
	if err != nil {
		return fmt.Errorf("keeping every worktree: %w", err)
	}
	var removed, kept int
	for _, g := range o.WorktreeGlobs {
		roots, _ := filepath.Glob(g)
		for _, root := range roots {
			entries, err := os.ReadDir(root)
			if err != nil {
				continue
			}
			for _, e := range entries {
				m := threadDir.FindStringSubmatch(e.Name())
				if m == nil || !e.IsDir() {
					continue
				}
				dir := filepath.Join(root, e.Name())
				t, known := threads[m[1]]
				var why string
				if !known {
					var gone bool
					var err error
					if t, gone, err = o.lookup(m[1]); err != nil {
						why = "cannot ask bb about the thread: " + err.Error()
					} else {
						known = !gone
					}
				}
				if why == "" {
					why = o.keepReason(dir, t, known)
				}
				if why != "" {
					o.logf("worktree keep %s: %s", e.Name(), why)
					kept++
					continue
				}
				if o.DryRun {
					o.logf("worktree would remove %s", e.Name())
				} else if err := o.removeThreadDir(dir); err != nil {
					o.logf("worktree keep %s: %v", e.Name(), err)
					kept++
					continue
				} else {
					o.logf("worktree removed %s", e.Name())
				}
				removed++
			}
		}
	}
	o.logf("worktrees: %d removed, %d kept", removed, kept)
	return nil
}

// keepReason is why a thread directory must stay, or "" when it can go.
func (o *Options) keepReason(dir string, t bbThread, known bool) string {
	idleFor := time.Duration(o.IdleDays) * 24 * time.Hour
	if known && t.DeletedAt == nil {
		// bb's statuses are idle, error, active and pending. Only a run that
		// has clearly ended counts; anything else (including a status bb adds
		// later) keeps the folder.
		if t.ArchivedAt == nil && t.Status != "idle" && t.Status != "error" {
			return "thread is " + t.Status
		}
		if t.UpdatedAt <= 0 {
			return "bb has no last-activity time for the thread"
		}
		if idle := o.Now().Sub(time.UnixMilli(t.UpdatedAt)); idle < idleFor {
			return fmt.Sprintf("thread active %d days ago", int(idle.Hours()/24))
		}
	}
	subs, err := os.ReadDir(dir)
	if err != nil {
		return err.Error()
	}
	if newest := o.newestMtime(dir, subs); o.Now().Sub(newest) < idleFor {
		return "files touched " + newest.Format("2006-01-02")
	}
	for _, s := range subs {
		if !s.IsDir() {
			continue // offerlab.completed markers and the like
		}
		if why := o.checkoutKeepReason(filepath.Join(dir, s.Name())); why != "" {
			return s.Name() + ": " + why
		}
	}
	return ""
}

// gitDir is where a checkout keeps HEAD, index and the lock marker: .git itself,
// or for a linked worktree the directory its .git file points to.
func gitDir(checkout string) string {
	p := filepath.Join(checkout, ".git")
	fi, err := os.Stat(p)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return p
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.HasPrefix(string(b), "gitdir:") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
}

// newestMtime: the thread directory, each checkout's top level, and the git
// HEAD and index, which move when anyone commits, switches branch or runs git.
func (o *Options) newestMtime(dir string, subs []os.DirEntry) time.Time {
	var newest time.Time
	see := func(p string) {
		if fi, err := os.Lstat(p); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	see(dir)
	for _, s := range subs {
		p := filepath.Join(dir, s.Name())
		see(p)
		if !s.IsDir() {
			continue
		}
		top, _ := os.ReadDir(p)
		for _, e := range top {
			see(filepath.Join(p, e.Name()))
		}
		if g := gitDir(p); g != "" {
			see(filepath.Join(g, "HEAD"))
			see(filepath.Join(g, "index"))
		}
	}
	return newest
}

// rebuildable ignored paths: caches and build output a checkout can regrow.
// Anything else ignored (.env, config/master.key, .claude/settings.local.json,
// notes) may be the only copy, so it keeps the folder.
var rebuildableRoot = []string{"vendor/bundle", "public/packs", "public/assets"} // prefixes
var rebuildableAny = map[string]bool{"node_modules": true, "tmp": true, "log": true, ".bundle": true,
	"coverage": true, "storage": true, ".cache": true, "dist": true, "build": true}

func rebuildable(path string) bool {
	path = strings.Trim(path, "/")
	for _, r := range rebuildableRoot {
		if path == r || strings.HasPrefix(path, r+"/") || (r != "vendor/bundle" && strings.HasPrefix(path, r)) {
			return true
		}
	}
	for _, part := range strings.Split(path, "/") {
		if rebuildableAny[part] {
			return true
		}
	}
	return false
}

// checkoutKeepReason: clean, no stash, and HEAD reachable from a remote ref.
func (o *Options) checkoutKeepReason(path string) string {
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return "not a git checkout"
	}
	if g := gitDir(path); g == "" {
		return "cannot find the git directory"
	} else if _, err := os.Stat(filepath.Join(g, "locked")); err == nil {
		return "worktree is locked"
	}
	st, err := o.Run(path, "git", "status", "--porcelain", "--ignored")
	if err != nil {
		return "git status failed"
	}
	for _, l := range strings.Split(st, "\n") {
		switch {
		case strings.TrimSpace(l) == "":
		case strings.HasPrefix(l, " D "):
			// Deleted tracked files (such as tmp/.keep) are not work worth keeping.
		case strings.HasPrefix(l, "!! "):
			if p := strings.TrimPrefix(l, "!! "); !rebuildable(p) {
				return "ignored file that may be the only copy: " + strings.Trim(p, `"`)
			}
		default:
			return "uncommitted changes"
		}
	}
	if s, err := o.Run(path, "git", "stash", "list"); err != nil || strings.TrimSpace(s) != "" {
		return "has stashes or git failed"
	}
	// HEAD only: the clone is shared, so --branches would count every other
	// thread's local branches against this one.
	n, err := o.Run(path, "git", "rev-list", "--count", "HEAD", "--not", "--remotes")
	if err != nil {
		return "git rev-list failed"
	}
	if strings.TrimSpace(n) != "0" {
		return "commits not on any remote (" + strings.TrimSpace(n) + ")"
	}
	return ""
}

func (o *Options) removeThreadDir(dir string) error {
	subs, _ := os.ReadDir(dir)
	for _, s := range subs {
		if !s.IsDir() {
			continue
		}
		p := filepath.Join(dir, s.Name())
		// Unregister from the main repository first so it keeps no stale entry.
		if common, err := o.Run(p, "git", "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
			repo := filepath.Dir(strings.TrimSpace(common))
			_, _ = o.Run(repo, "git", "worktree", "remove", "--force", p)
		}
	}
	return os.RemoveAll(dir)
}

func (o *Options) truncateLog() error {
	p := filepath.Join(o.PGData, "server.log")
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	if fi.Size() <= o.LogMaxBytes {
		return nil
	}
	if o.DryRun {
		o.logf("log would truncate %s (%d MB)", p, fi.Size()>>20)
		return nil
	}
	if err := os.Truncate(p, 0); err != nil {
		return err
	}
	o.logf("log truncated %s (was %d MB)", p, fi.Size()>>20)
	return nil
}
