package cleanup

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

func opts(t *testing.T, run Runner) (*Options, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	o := &Options{PGData: t.TempDir(), Now: func() time.Time { return now }, Out: &out, Run: run}
	o.Defaults()
	return o, &out
}

func mkdb(t *testing.T, o *Options, oid string, age time.Duration) {
	t.Helper()
	d := filepath.Join(o.PGData, "base", oid)
	os.MkdirAll(d, 0o755)
	p := filepath.Join(d, "PG_VERSION")
	os.WriteFile(p, []byte("18\n"), 0o644)
	os.Chtimes(p, now.Add(-age), now.Add(-age))
}

func TestDropsOnlyOldUnconnectedMatchingDatabases(t *testing.T) {
	var drops []string
	run := func(dir, name string, args ...string) (string, error) {
		sql := args[len(args)-1]
		if strings.HasPrefix(sql, "DROP") {
			drops = append(drops, sql)
			return "", nil
		}
		return "1|offerlab_test_old|0\n2|offerlab_test_new|0\n3|rails_test_7|2\n4|influencekit_test_task9_1|0\n5|offerlab_test_nover|0\n6|offerlab_prod|0\n", nil
	}
	o, out := opts(t, run)
	mkdb(t, o, "1", 72*time.Hour)
	mkdb(t, o, "2", 3*time.Hour)
	mkdb(t, o, "3", 100*time.Hour)
	mkdb(t, o, "4", 49*time.Hour)
	mkdb(t, o, "6", 500*time.Hour) // matches the SQL but not the Go pattern
	if err := o.dropTestDatabases(); err != nil {
		t.Fatal(err)
	}
	want := []string{`DROP DATABASE "offerlab_test_old"`, `DROP DATABASE "influencekit_test_task9_1"`}
	if fmt.Sprint(drops) != fmt.Sprint(want) {
		t.Fatalf("drops %v, want %v\n%s", drops, want, out)
	}
	if !strings.Contains(out.String(), "rails_test_7: 2 connections") || !strings.Contains(out.String(), "offerlab_test_nover: cannot read") {
		t.Fatalf("log:\n%s", out)
	}
}

func TestDropDryRunDropsNothing(t *testing.T) {
	run := func(dir, name string, args ...string) (string, error) {
		if strings.HasPrefix(args[len(args)-1], "DROP") {
			t.Fatal("dry run dropped")
		}
		return "1|offerlab_test_old|0\n", nil
	}
	o, out := opts(t, run)
	o.DryRun = true
	mkdb(t, o, "1", 72*time.Hour)
	o.dropTestDatabases()
	if !strings.Contains(out.String(), "would drop offerlab_test_old") {
		t.Fatal(out.String())
	}
}

// git builds a real repository so the clean/pushed checks run real git.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=a@b", "-c", "user.name=t"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

// fixture: a bare "remote", a main clone, and thread worktrees under root.
type fixture struct{ root, main string }

func newFixture(t *testing.T) fixture {
	t.Helper()
	base := t.TempDir()
	remote, main := filepath.Join(base, "remote.git"), filepath.Join(base, "main")
	git(t, base, "init", "--bare", "-b", "main", remote)
	git(t, base, "clone", remote, main)
	os.WriteFile(filepath.Join(main, "a"), []byte("1"), 0o644)
	git(t, main, "add", ".")
	git(t, main, "commit", "-m", "init")
	git(t, main, "push", "origin", "main")
	root := filepath.Join(base, "worktrees")
	os.MkdirAll(root, 0o755)
	return fixture{root, main}
}

func (f fixture) worktree(t *testing.T, thread, branch string) string {
	t.Helper()
	dir := filepath.Join(f.root, thread+"-1")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "proj.completed"), []byte(branch), 0o644)
	p := filepath.Join(dir, "proj")
	git(t, f.main, "worktree", "add", "-b", branch, p)
	return p
}

const notFound = `{"ok":false,"error":{"code":"thread_not_found","message":"HTTP 404: Thread not found"}}`

// bbList answers `bb thread list` with threads and `bb thread get` as a bb that
// knows no other thread.
func bbList(threads string) Runner {
	return bbWith(threads, nil)
}

// bbWith: get answers come from byID (id -> raw output; an "ERR:" prefix makes
// it a failure with that text), anything else is not found.
func bbWith(threads string, byID map[string]string) Runner {
	return func(dir, name string, args ...string) (string, error) {
		if name == "bb" {
			if args[1] == "get" {
				if v, ok := byID[args[2]]; ok {
					if strings.HasPrefix(v, "ERR:") {
						return "", fmt.Errorf("%s", v[4:])
					}
					return v, nil
				}
				return notFound, fmt.Errorf("exit status 1")
			}
			return threads, nil
		}
		return ExecRunner(dir, name, args...)
	}
}

// aged backdates every file under root so "recently touched" does not hide the
// rule being tested.
func aged(t *testing.T, root string) {
	t.Helper()
	old := now.AddDate(0, 0, -60)
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil {
			os.Chtimes(p, old, old)
		}
		return nil
	})
}

func thread(id, status string, daysAgo int) string {
	return fmt.Sprintf(`{"id":%q,"status":%q,"updatedAt":%d,"deletedAt":null}`, id, status, now.AddDate(0, 0, -daysAgo).UnixMilli())
}

func TestWorktreeRemovedOnlyWhenIdleCleanAndPushed(t *testing.T) {
	f := newFixture(t)
	old := f.worktree(t, "thr_old", "b-old")           // idle 20d, clean, merged: remove
	recent := f.worktree(t, "thr_recent", "b-recent")  // idle 3d: keep
	dirty := f.worktree(t, "thr_dirty", "b-dirty")     // uncommitted: keep
	unpushed := f.worktree(t, "thr_unpushed", "b-unp") // local commit: keep
	gone := f.worktree(t, "thr_gone", "b-gone")        // not in bb: remove
	running := f.worktree(t, "thr_run", "b-run")       // active: keep
	os.WriteFile(filepath.Join(dirty, "new.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(unpushed, "n"), []byte("x"), 0o644)
	git(t, unpushed, "add", ".")
	git(t, unpushed, "commit", "-m", "wip")

	// Deleted tracked files do not make a checkout dirty; a marker-only folder goes.
	delTracked := f.worktree(t, "thr_del", "b-del")
	os.Remove(filepath.Join(delTracked, "a"))
	markerOnly := filepath.Join(f.root, "thr_marker-1")
	os.MkdirAll(markerOnly, 0o755)
	os.WriteFile(filepath.Join(markerOnly, "influencekit.completed"), []byte("b"), 0o644)
	// Another thread's local-only branch in the shared clone must not count here.
	git(t, f.main, "branch", "other-thread-unpushed")
	git(t, f.main, "checkout", "-q", "other-thread-unpushed")
	os.WriteFile(filepath.Join(f.main, "o"), []byte("x"), 0o644)
	git(t, f.main, "add", ".")
	git(t, f.main, "commit", "-m", "local only")
	git(t, f.main, "checkout", "-q", "main")

	list := "[" + strings.Join([]string{
		thread("thr_old", "idle", 20), thread("thr_recent", "idle", 3), thread("thr_dirty", "idle", 30),
		thread("thr_unpushed", "idle", 30), thread("thr_run", "active", 40),
		thread("thr_del", "idle", 30), thread("thr_marker", "idle", 30)}, ",") + "]"
	aged(t, f.root)
	aged(t, filepath.Join(f.main, ".git", "worktrees"))
	o, out := opts(t, bbList(list))
	o.WorktreeGlobs = []string{f.root}
	if err := o.removeWorktrees(); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{old: false, gone: false, delTracked: false, markerOnly: false, recent: true, dirty: true, unpushed: true, running: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v want %v\n%s", filepath.Base(filepath.Dir(p)), err == nil, want, out)
		}
	}
	if _, err := os.Stat(filepath.Dir(old)); err == nil {
		t.Error("the thread directory itself should go, markers included")
	}
	if wl := git(t, f.main, "worktree", "list"); strings.Contains(wl, "thr_old") {
		t.Errorf("main repo still lists the removed worktree:\n%s", wl)
	}
}

func TestWorktreesAllKeptWhenBBCannotBeRead(t *testing.T) {
	f := newFixture(t)
	p := f.worktree(t, "thr_x", "b-x")
	for name, list := range map[string]string{"error": "", "empty": "[]", "garbage": "nope"} {
		run := func(dir, n string, a ...string) (string, error) {
			if n == "bb" {
				if name == "error" {
					return "", fmt.Errorf("bb down")
				}
				return list, nil
			}
			return ExecRunner(dir, n, a...)
		}
		o, _ := opts(t, run)
		o.WorktreeGlobs = []string{f.root}
		if err := o.removeWorktrees(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s: worktree was removed although bb could not be read", name)
		}
	}
}

func TestWorktreeDryRunRemovesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.worktree(t, "thr_old", "b-old")
	aged(t, f.root)
	aged(t, filepath.Join(f.main, ".git", "worktrees"))
	o, out := opts(t, bbList("["+thread("thr_other", "idle", 1)+"]"))
	o.DryRun, o.WorktreeGlobs = true, []string{f.root}
	o.removeWorktrees()
	if _, err := os.Stat(p); err != nil || !strings.Contains(out.String(), "would remove thr_old-1") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestLogTruncatedOnlyOverLimit(t *testing.T) {
	o, out := opts(t, nil)
	o.LogMaxBytes = 100
	p := filepath.Join(o.PGData, "server.log")
	os.WriteFile(p, bytes.Repeat([]byte("x"), 90), 0o644)
	o.truncateLog()
	if fi, _ := os.Stat(p); fi.Size() != 90 {
		t.Fatal("under the limit must be left alone")
	}
	os.WriteFile(p, bytes.Repeat([]byte("x"), 200), 0o644)
	o.truncateLog()
	if fi, _ := os.Stat(p); fi.Size() != 0 || !strings.Contains(out.String(), "log truncated") {
		t.Fatalf("size %d\n%s", fi.Size(), out)
	}
}

func TestAllReportsFreeSpaceAndContinuesAfterAFailure(t *testing.T) {
	run := func(dir, name string, args ...string) (string, error) { return "", fmt.Errorf("down") }
	o, out := opts(t, run)
	o.LogMaxBytes = 1
	os.WriteFile(filepath.Join(o.PGData, "server.log"), []byte("xx"), 0o644)
	if err := All(*o); err == nil {
		t.Fatal("want the first error back")
	}
	s := out.String()
	if !strings.Contains(s, "log truncated") || !strings.Contains(s, "free space on") {
		t.Fatalf("a failed step must not stop the rest:\n%s", s)
	}
}

// Each case is one thread directory that must survive and why.
func TestWorktreesKeptWhenNotSafelyDone(t *testing.T) {
	f := newFixture(t)
	other := thread("thr_other", "idle", 1)
	mk := func(id string) string { return f.worktree(t, id, "b-"+id) }

	unreadable := mk("thr_unreadable") // missing from the list, bb get fails: keep
	cut := mk("thr_cut")               // missing from the list but bb get says it is active: keep
	noTime := mk("thr_notime")         // no updatedAt: keep
	odd := mk("thr_odd")               // status bb added later: keep
	envFile := mk("thr_env")           // ignored .env: keep
	cache := mk("thr_cache")           // only ignored node_modules: remove
	locked := mk("thr_locked")         // git worktree lock: keep
	fresh := mk("thr_fresh")           // folder touched today: keep
	archived := mk("thr_arch")         // archived: remove
	os.WriteFile(filepath.Join(f.main, ".gitignore"), []byte(".env\nnode_modules/\n"), 0o644)
	git(t, f.main, "add", ".")
	git(t, f.main, "commit", "-m", "ignore")
	git(t, f.main, "push", "origin", "main")
	for _, p := range []string{envFile, cache} {
		git(t, p, "merge", "-q", "main")
	}
	os.WriteFile(filepath.Join(envFile, ".env"), []byte("SECRET=1"), 0o644)
	os.MkdirAll(filepath.Join(cache, "node_modules", "x"), 0o755)
	os.WriteFile(filepath.Join(cache, "node_modules", "x", "i.js"), []byte("1"), 0o644)
	git(t, f.main, "worktree", "lock", locked)

	idle := func(id string) string { return thread(id, "idle", 40) }
	list := "[" + strings.Join([]string{other, strings.Replace(idle("thr_notime"), fmt.Sprint(now.AddDate(0, 0, -40).UnixMilli()), "0", 1),
		strings.Replace(idle("thr_odd"), `"idle"`, `"suspended"`, 1), idle("thr_env"), idle("thr_cache"), idle("thr_locked"), idle("thr_fresh"),
		strings.Replace(idle("thr_arch"), `"deletedAt"`, `"archivedAt":1,"deletedAt"`, 1)}, ",") + "]"
	aged(t, f.root)
	aged(t, filepath.Join(f.main, ".git", "worktrees"))
	os.WriteFile(filepath.Join(fresh, "today.txt"), nil, 0o644)
	os.Chtimes(filepath.Dir(fresh), time.Now(), time.Now())
	byID := map[string]string{
		"thr_unreadable": "ERR:connection refused",
		"thr_cut":        `{"thread":` + thread("thr_cut", "active", 0) + `}`,
	}
	o, out := opts(t, bbWith(list, byID))
	o.Now = time.Now
	o.WorktreeGlobs = []string{f.root}
	if err := o.removeWorktrees(); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{unreadable: true, cut: true, noTime: true, odd: true, envFile: true, locked: true, fresh: true, cache: false, archived: false} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v want %v\n%s", filepath.Base(filepath.Dir(p)), err == nil, want, out)
		}
	}
}

func TestDatabaseNamesMatchOnlyKnownShapes(t *testing.T) {
	for name, want := range map[string]bool{
		"offerlab_test_task123_4": true, "offerlab_test_deploy_clone_a93daa76_edfe4e06": true,
		"influencekit_test_task461224": true, "influencekit_test_task461224_2": true,
		"rails_test_14": true, "rails_test-10": true, "rails_test_efa65_17": true, "rails_test_ik348679-11": true,
		"rails_test": false, "influencekit_test": false, "influencekit_test_1": false, "rails_test_efa65": false,
		"rails_testing": false, "offerlab_test": false, "offerlab_development_task1": false,
	} {
		if got := DefaultDBPattern.MatchString(name); got != want {
			t.Errorf("%s: matches=%v want %v", name, got, want)
		}
	}
}

func TestDatabaseKeptWhileItsFilesAreStillBeingWritten(t *testing.T) {
	run := func(dir, name string, args ...string) (string, error) {
		if strings.HasPrefix(args[len(args)-1], "DROP") {
			t.Fatalf("dropped %v", args)
		}
		return "1|offerlab_test_task5_1|0\n", nil
	}
	o, _ := opts(t, run)
	mkdb(t, o, "1", 100*time.Hour) // created long ago
	rel := filepath.Join(o.PGData, "base", "1", "16384")
	os.WriteFile(rel, []byte("x"), 0o644)
	os.Chtimes(rel, now.Add(-time.Hour), now.Add(-time.Hour)) // written an hour ago
	if err := o.dropTestDatabases(); err != nil {
		t.Fatal(err)
	}
}
