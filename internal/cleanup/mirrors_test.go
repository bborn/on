package cleanup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func mkmirror(t *testing.T, root, name string, idle time.Duration, src string) string {
	t.Helper()
	d := filepath.Join(root, name)
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "f"), []byte("data"), 0o644)
	old := now.Add(-idle)
	os.Chtimes(filepath.Join(d, "f"), old, old)
	os.Chtimes(d, old, old)
	os.MkdirAll(filepath.Join(root, stampDir), 0o755)
	if src != "" {
		os.WriteFile(filepath.Join(root, stampDir, name+".src"), []byte(src+"\n"), 0o644)
	}
	// A client that stamps its runs: .used is as old as the last use.
	u := filepath.Join(root, stampDir, name+".used")
	os.WriteFile(u, nil, 0o644)
	os.Chtimes(u, old, old)
	return d
}

func mirrorOpts(t *testing.T, dry bool) (*Options, string) {
	root := filepath.Join(t.TempDir(), ".on-mirrors")
	os.MkdirAll(root, 0o755)
	o, _ := opts(t, nil)
	o.DryRun, o.MirrorRoots = dry, []string{root}
	return o, root
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestMirrorsExpireByIdleAndGoneSource(t *testing.T) {
	o, root := mirrorOpts(t, false)
	live := t.TempDir()
	old := mkmirror(t, root, "old-1", 8*24*time.Hour, live)
	fresh := mkmirror(t, root, "fresh-2", 6*24*time.Hour, live)
	gone := mkmirror(t, root, "gone-3", 2*24*time.Hour, filepath.Join(live, "deleted"))
	goneYoung := mkmirror(t, root, "goneyoung-4", 2*time.Hour, filepath.Join(live, "deleted"))
	nosrc := mkmirror(t, root, "nosrc-5", 3*24*time.Hour, "")
	if err := o.expireMirrors(); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{old: false, fresh: true, gone: false, goneYoung: true, nosrc: true} {
		if exists(p) != want {
			t.Errorf("%s exists=%v, want %v", filepath.Base(p), exists(p), want)
		}
	}
	if exists(filepath.Join(root, stampDir, "old-1.src")) || !exists(filepath.Join(root, stampDir, "fresh-2.src")) {
		t.Error("stamps should go with their mirror only")
	}
}

func TestMirrorUsedStampKeepsOldDirectory(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "used-1", 30*24*time.Hour, "")
	u := filepath.Join(root, stampDir, "used-1.used")
	os.Chtimes(u, now.Add(-time.Hour), now.Add(-time.Hour))
	o.expireMirrors()
	if !exists(d) {
		t.Error("a mirror used an hour ago was removed")
	}
}

func TestMirrorDryRunRemovesNothing(t *testing.T) {
	o, root := mirrorOpts(t, true)
	d := mkmirror(t, root, "old-1", 30*24*time.Hour, "")
	o.expireMirrors()
	if !exists(d) {
		t.Error("dry run removed a mirror")
	}
}

func TestMirrorKeepsDotDirsSymlinksAndForeignRoots(t *testing.T) {
	o, root := mirrorOpts(t, false)
	target := t.TempDir()
	os.WriteFile(filepath.Join(target, "precious"), nil, 0o644)
	os.Chtimes(target, now.Add(-90*24*time.Hour), now.Add(-90*24*time.Hour))
	os.Symlink(target, filepath.Join(root, "link-1"))
	locks := filepath.Join(root, ".locks")
	os.MkdirAll(locks, 0o755)
	os.Chtimes(locks, now.Add(-90*24*time.Hour), now.Add(-90*24*time.Hour))
	other := filepath.Join(t.TempDir(), "projects")
	os.MkdirAll(filepath.Join(other, "x"), 0o755)
	os.Chtimes(filepath.Join(other, "x"), now.Add(-90*24*time.Hour), now.Add(-90*24*time.Hour))
	o.MirrorRoots = append(o.MirrorRoots, other)
	o.expireMirrors()
	if !exists(filepath.Join(target, "precious")) || !exists(locks) || !exists(filepath.Join(other, "x")) {
		t.Error("removed something that is not a mirror")
	}
}

func TestMirrorInUseIsKept(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "busy-1", 30*24*time.Hour, "")
	why, remove := o.mirrorVerdict(root, "busy-1", d, []string{d + "/app"}, false)
	if remove || !strings.Contains(why, "in use") {
		t.Errorf("verdict %q %v", why, remove)
	}
}

func unstamp(root, name string) {
	os.Remove(filepath.Join(root, stampDir, name+".used"))
}

func TestMirrorNobodyStampedGetsGraceFromFirstSight(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "laptop-1", 30*24*time.Hour, "")
	unstamp(root, "laptop-1")
	o.expireMirrors()
	if !exists(d) {
		t.Fatal("removed on first sight, though no stamp says it is idle")
	}
	if !exists(filepath.Join(root, stampDir, "laptop-1.seen")) {
		t.Fatal("first sight not recorded")
	}
	o.Now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	o.expireMirrors()
	if exists(d) {
		t.Fatal("still there 8 days after first sight")
	}
}

func TestMirrorRecentFilesInsideCountAsUse(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "laptop-2", 30*24*time.Hour, "")
	unstamp(root, "laptop-2")
	os.MkdirAll(filepath.Join(d, "log"), 0o755)
	os.WriteFile(filepath.Join(d, "log", "test.log"), nil, 0o644)
	o.expireMirrors()
	os.Chtimes(filepath.Join(root, stampDir, "laptop-2.seen"), now.Add(-30*24*time.Hour), now.Add(-30*24*time.Hour))
	os.Chtimes(filepath.Join(d, "log", "test.log"), now.Add(-time.Hour), now.Add(-time.Hour))
	os.Chtimes(filepath.Join(d, "log"), now.Add(-time.Hour), now.Add(-time.Hour))
	os.Chtimes(d, now.Add(-30*24*time.Hour), now.Add(-30*24*time.Hour))
	o.expireMirrors()
	if !exists(d) {
		t.Fatal("a mirror written to an hour ago was removed")
	}
}

func TestMirrorDryRunWritesNoSeenStamp(t *testing.T) {
	o, root := mirrorOpts(t, true)
	mkmirror(t, root, "x-1", 30*24*time.Hour, "")
	unstamp(root, "x-1")
	o.expireMirrors()
	if exists(filepath.Join(root, stampDir, "x-1.seen")) {
		t.Fatal("dry run wrote a stamp")
	}
}

func TestMirrorHeldByARunIsKept(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "held-1", 30*24*time.Hour, "")
	f, _ := os.OpenFile(filepath.Join(root, stampDir, "held-1.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	defer f.Close()
	syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
	o.expireMirrors()
	if !exists(d) {
		t.Fatal("removed a mirror a run holds")
	}
}

func TestMirrorRecordedFromAnotherMachineIsNotJudgedGone(t *testing.T) {
	o, root := mirrorOpts(t, false)
	d := mkmirror(t, root, "rel-1", 2*24*time.Hour, "not-an-absolute-path")
	o.expireMirrors()
	if !exists(d) {
		t.Fatal("removed on a source path that cannot be checked here")
	}
}
