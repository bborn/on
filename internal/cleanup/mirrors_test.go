package cleanup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mkmirror(t *testing.T, root, name string, idle time.Duration, src string) string {
	t.Helper()
	d := filepath.Join(root, name)
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "f"), []byte("data"), 0o644)
	old := now.Add(-idle)
	os.Chtimes(d, old, old)
	if src != "" {
		os.MkdirAll(filepath.Join(root, stampDir), 0o755)
		os.WriteFile(filepath.Join(root, stampDir, name+".src"), []byte(src+"\n"), 0o644)
	}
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
	os.MkdirAll(filepath.Join(root, stampDir), 0o755)
	u := filepath.Join(root, stampDir, "used-1.used")
	os.WriteFile(u, nil, 0o644)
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
	why, remove := o.mirrorVerdict(root, "busy-1", d, []string{d + "/app"})
	if remove || !strings.Contains(why, "in use") {
		t.Errorf("verdict %q %v", why, remove)
	}
}
