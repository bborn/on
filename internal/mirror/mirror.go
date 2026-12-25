// Package mirror copies a local working tree to a remote host so a command can
// run against it.
//
// This exists because the interesting case is a tree with uncommitted work: an
// agent has just edited files and wants the tests run somewhere with spare CPU.
// Committing first is not an option, and a network filesystem is far too slow
// for a test suite's access pattern.
//
// Sync happens at invocation rather than continuously. A test run is a discrete
// event, so a watcher daemon buys nothing over one rsync at the moment you ask.
package mirror

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/bborn/on/internal/remote"
)

// DefaultExcludes are paths that must not cross machines even if git tracks
// them, or that git does not know about.
//
// The first group holds native extensions and compiled output built for the
// local architecture. A macOS arm64 gem or node module copied to a Linux x86
// host fails in ways that look like broken code rather than a broken
// environment, so the remote must build its own.
//
// This list is a safety net, not the main defence: GitignoreFilter does the real
// work. A hand-maintained list cannot keep up with what accumulates in a working
// tree — the first run of this synced 623MB of compiled binaries and history
// before the filter was added.
var DefaultExcludes = []string{
	"node_modules/",
	"vendor/bundle/",
	".bundle/",
	"target/",
	".venv/",
	"__pycache__/",

	"tmp/",
	"log/",
	"coverage/",
	".DS_Store",
}

// GitignoreFilter makes rsync honour .gitignore, including nested ones.
//
// The tree already declares what is derived rather than source; reusing that is
// both more accurate and less maintenance than a fixed list. It also keeps
// gitignored secrets — .env, master.key — on the machine that owns them, which
// matches the rule that this tool never moves credentials.
const GitignoreFilter = ":- .gitignore"

// MirrorRoot is where mirrors live under a host's workdir.
const MirrorRoot = ".on-mirrors"

// Path returns the remote mirror directory for a local tree.
//
// The name carries the local basename so it is recognisable when you ssh in, and
// a hash of the absolute path so two worktrees of the same repo — a common case
// when several agents run at once — never collide.
func Path(workdir, localPath string) string {
	sum := sha256.Sum256([]byte(localPath))
	name := filepath.Base(localPath) + "-" + hex.EncodeToString(sum[:])[:8]
	return strings.TrimRight(workdir, "/") + "/" + MirrorRoot + "/" + name
}

// Options control how the tree is synced.
type Options struct {
	// Excludes replaces DefaultExcludes when non-nil.
	Excludes []string

	// Extra adds to the excludes in force.
	Extra []string

	// Delete removes remote files absent locally, so a rename or deletion does
	// not leave a stale file behind that a test might still pick up.
	Delete bool

	// IncludeGit copies .git too. Off by default: it is usually the largest
	// thing in the tree and a test run rarely needs history.
	IncludeGit bool

	// NoGitignore disables .gitignore filtering, for a tree where derived files
	// genuinely need to cross.
	NoGitignore bool

	// Progress shows transfer progress, so a large first sync is not silent.
	// Ignored where the local rsync does not support it — see SupportsProgress2.
	Progress bool
}

// SupportsProgress2 reports whether an rsync --version banner belongs to a build
// with --info=progress2, i.e. GNU rsync 3.1 or newer.
//
// macOS no longer ships GNU rsync: /usr/bin/rsync is openrsync, which accepts
// --filter, --files-from and --progress but rejects --info=progress2 outright,
// failing the whole transfer. Rather than force a Homebrew dependency, detect it
// and go quiet — the caller already prints what it is syncing.
func SupportsProgress2(versionBanner string) bool {
	if strings.Contains(strings.ToLower(versionBanner), "openrsync") {
		return false
	}
	i := strings.Index(versionBanner, "version ")
	if i < 0 {
		return false
	}
	var major, minor int
	if _, err := fmt.Sscanf(versionBanner[i+len("version "):], "%d.%d", &major, &minor); err != nil {
		return false
	}
	return major > 3 || (major == 3 && minor >= 1)
}

// progress2Available caches the probe: rsync is invoked once per process at most.
var progress2Available = sync.OnceValue(func() bool {
	out, err := exec.Command("rsync", "--version").Output()
	if err != nil {
		return false
	}
	return SupportsProgress2(string(out))
})

func (o Options) excludes() []string {
	base := DefaultExcludes
	if o.Excludes != nil {
		base = o.Excludes
	}
	return append(append([]string{}, base...), o.Extra...)
}

// RsyncArgs builds the rsync invocation that pushes localPath to the host.
func RsyncArgs(target, localPath, remotePath string, o Options) []string {
	local := target == remote.LocalTarget
	args := []string{
		"rsync",
		"-a", // preserve modes and times, so rebuilds are not triggered spuriously
		"--partial",
	}
	if !local {
		args = append(args, "-z") // compress: source is text, and the link may be slow
	}
	if o.Delete {
		args = append(args, "--delete")
	}
	if o.Progress && progress2Available() {
		args = append(args, "--info=progress2")
	}
	if !o.NoGitignore {
		args = append(args, "--filter", GitignoreFilter)
	}
	if !o.IncludeGit {
		args = append(args, "--exclude", ".git/")
	}
	for _, e := range o.excludes() {
		args = append(args, "--exclude", e)
	}

	if local {
		// The destination is a path on this machine, which the caller creates
		// (see LocalDir): rsync does not make parents, and there is no far side.
		args = append(args, strings.TrimRight(localPath, "/")+"/", ExpandHome(remotePath)+"/")
		return args
	}

	// The mirror directory may not exist yet. --rsync-path runs on the far side,
	// so creating it here avoids a second round trip.
	//
	// QuotePath, not Quote: rsync expands a leading ~ in the destination path
	// itself, so quoting the tilde here would have mkdir create a directory
	// literally named "~" while rsync wrote to the real home — and the mkdir
	// would appear to succeed.
	args = append(args, "--rsync-path",
		fmt.Sprintf("mkdir -p %s && rsync", remote.QuotePath(remotePath)))

	args = append(args, "-e", "ssh -o ConnectTimeout=10")

	// Trailing slashes matter: "src/" means the contents of src, not src itself.
	args = append(args,
		strings.TrimRight(localPath, "/")+"/",
		target+":"+remotePath+"/")
	return args
}

// ExpandHome replaces a leading ~ with this user's home, for paths that rsync
// or Go must resolve themselves because no remote shell will.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return h + p[1:]
		}
	}
	return p
}

// StampRoot and LockRoot sit beside the mirrors rather than inside them.
//
// Anything written into a mirror is subject to --delete on the next sync, which
// would erase a stamp on every run and make a once-per-mirror step run every
// time. Keeping this bookkeeping outside the synced tree also means it never
// shows up in a `git status` taken over ssh.
const (
	StampRoot = MirrorRoot + "/.stamps"
	LockRoot  = MirrorRoot + "/.locks"
)

// StampPath returns the file whose modification time records when a tree's
// mirror was last prepared.
func StampPath(workdir, localPath string) string {
	return strings.TrimRight(workdir, "/") + "/" + StampRoot + "/" +
		filepath.Base(Path(workdir, localPath))
}

// UsedPath is touched at the start of every run; `on cleanup` reads it to tell
// how long a mirror has been idle. SrcPath holds the local tree the mirror was
// synced from, so cleanup can tell when that worktree is gone.
func UsedPath(workdir, localPath string) string { return StampPath(workdir, localPath) + ".used" }
func SrcPath(workdir, localPath string) string  { return StampPath(workdir, localPath) + ".src" }

// HoldPath is the per-mirror lock `on exec` holds (shared) for the whole run on
// the machine it runs on; `on cleanup` takes it exclusively before removing the
// mirror, and skips the mirror when it cannot.
func HoldPath(workdir, localPath string) string { return StampPath(workdir, localPath) + ".lock" }

// Hold takes the shared per-mirror lock for this process's lifetime. It is only
// meaningful where the mirror is on this machine.
func Hold(workdir, localPath string) (*os.File, error) {
	p := ExpandHome(HoldPath(workdir, localPath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// LockPath returns the lock file for a named lock on a host.
//
// The name is a config value, so it is reduced to one safe path segment: a lock
// called "app/test" must not be able to write outside LockRoot.
func LockPath(workdir, name string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			return r
		}
		return '-'
	}, name)
	return strings.TrimRight(workdir, "/") + "/" + LockRoot + "/" + safe + ".lock"
}

// Run describes what to execute inside a mirror.
type Run struct {
	// Path is the mirror directory on the remote host.
	Path string

	// Used and Src are the stamp files described at UsedPath; Source is what
	// goes into Src. All three empty means no bookkeeping.
	Used, Src, Source string

	// Release is a placement reservation file removed just before the command
	// starts (the command's own load takes over from it). Empty means none.
	Release string

	// Env is exported before everything else, so setup and prepare see it too.
	Env map[string]string

	// Setup runs on every invocation. Cheap and idempotent.
	Setup string

	// Prepare runs only when Stamp is missing or older than PrepareInputs.
	Prepare string

	// Stamp is the absolute remote path recording the last successful Prepare.
	// Required when Prepare is set.
	Stamp string

	// PrepareInputs are paths relative to the mirror. When any is newer than
	// Stamp, Prepare runs again. Empty means Prepare runs once per mirror.
	PrepareInputs []string

	// Lock is the absolute remote path of a lock file held for the duration of
	// prepare and the command. Empty means no lock.
	Lock string

	// Slots, when above 1, turns Lock into that many lock files (NAME.lock, then NAME.2.lock...); the run takes the first free one and exports
	// ON_SLOT. SlotEnv is exported after that, as double-quoted shell text.
	Slots   int
	SlotEnv map[string]string

	// Remove lists paths, relative to the mirror, deleted before anything runs:
	// include files a previous --include run left that this run must not see.
	Remove []string

	// Cmd is the command itself.
	Cmd []string
}

// RunScript is the remote script that runs a command in the mirror.
//
// The whole thing runs through a login shell. ssh without a tty starts a
// non-login shell, so ~/.profile never runs and PATH is only what sshd
// provided — tools managed by a version manager, or installed under
// ~/.local/bin, are simply not found. Setup is the first thing that would fail,
// with "bundle: not found", which reads as a broken host rather than a missing
// environment.
//
// Setup runs before the command rather than being folded into it, so a failing
// `bundle install` reports itself instead of surfacing later as a confusing
// error from the test suite. The same applies to prepare, only more so: its
// failure mode is a test suite that runs but skips whatever needed the
// artefacts, which is worse than not running at all because it looks green.
//
// Order is: environment, setup, lock, prepare, command. The lock is taken after
// setup because setup touches only this mirror, and before prepare because
// prepare and the command are what contend for the things a host shares — a
// test database above all.
//
// The cd and the removal of stale include files happen before the login shell
// starts, not inside it. The profile runs first, in the directory it starts in,
// and a profile can branch on the mirror's contents (load placeholder config
// only when config/application.yml is absent, say). Started from $HOME, it
// would never see the mirror; started before the removal, it would see an
// include file a previous --include run left behind.
func RunScript(r Run) string {
	var outer, inner strings.Builder

	// QuotePath, not Quote: the mirror path carries the host's ~.
	cd := fmt.Sprintf("cd %s || exit 1\n", remote.QuotePath(r.Path))
	outer.WriteString(cd)
	if r.Used != "" {
		// Best effort: bookkeeping must never fail a run.
		src := ""
		if r.Src != "" && r.Source != "" {
			src = fmt.Sprintf(" && printf '%%s\\n' %s > %s", remote.Quote(r.Source), remote.QuotePath(r.Src))
		}
		fmt.Fprintf(&outer, "{ mkdir -p %s && touch %s%s; } 2>/dev/null || true\n",
			remote.QuotePath(path.Dir(r.Used)), remote.QuotePath(r.Used), src)
	}
	if len(r.Remove) > 0 {
		fmt.Fprintf(&outer, "rm -f -- %s\n", remote.QuoteAll(r.Remove))
	}
	// Again inside, in case the profile changes directory.
	inner.WriteString(cd)

	for _, k := range sortedKeys(r.Env) {
		fmt.Fprintf(&inner, "export %s=%s\n", k, remote.Quote(r.Env[k]))
	}
	if r.Setup != "" {
		fmt.Fprintf(&inner, "%s || exit $?\n", r.Setup)
	}
	if r.Lock != "" && r.Slots > 1 {
		writeSlotLock(&inner, r.Lock, r.Slots)
		for _, k := range sortedKeys(r.SlotEnv) {
			fmt.Fprintf(&inner, "export %s=\"%s\"\n", k, r.SlotEnv[k])
		}
	} else if r.Lock != "" {
		writeLock(&inner, r.Lock)
	}
	if r.Prepare != "" && r.Stamp != "" {
		writePrepare(&inner, r)
	}

	if r.Release != "" {
		fmt.Fprintf(&inner, "rm -f -- %s\n", remote.QuotePath(r.Release))
	}
	// exec so the command owns the exit status and signals directly.
	fmt.Fprintf(&inner, "exec %s", remote.QuoteAll(r.Cmd))

	outer.WriteString("ON_INNER=" + remote.Quote(inner.String()) + "\n")
	outer.WriteString(supervise)
	return outer.String() + "exec ${SHELL:-/bin/sh} -lc \"$ON_INNER\""
}

// supervise makes the run die with its ssh session.
//
// Without a tty, sshd does not signal the remote command when the connection
// drops; it just closes the pipes. A test suite that never writes to stdout
// keeps going for as long as it likes (an InfluenceKit run did, for 46 minutes).
// So the command runs in its own session (setsid), under this shell, with a
// watchdog beside it. When the ssh session ends, this shell's parent (sshd's
// session process) is gone and it has been reparented, which the watchdog
// notices within a few seconds; it then TERMs the whole process group, and
// KILLs what is left after a grace period. The flock on fd 9 lives inside that
// group, so it is released with it.
//
// With a tty the kernel already hangs up the session, and setsid would stop ^C
// reaching the command, so that path execs directly as before. A host without
// setsid does the same.
const supervise = `if [ -t 0 ] || ! command -v setsid >/dev/null 2>&1; then
  exec ${SHELL:-/bin/sh} -lc "$ON_INNER"
fi
ON_PARENT=$PPID
ON_ME=$$
exec 8<&0
setsid ${SHELL:-/bin/sh} -lc "$ON_INNER" <&8 8<&- &
exec 8<&-
ON_PID=$!
on_live() { [ -n "$(ps -o stat= --pgid $ON_PID 2>/dev/null | grep -v '^Z')" ]; }
on_reap() {
  kill -s TERM -- -$ON_PID 2>/dev/null
  n=0
  while [ $n -lt 10 ] && on_live; do sleep 1; n=$((n+1)); done
  kill -s KILL -- -$ON_PID 2>/dev/null
}
trap 'on_reap; exit 143' HUP INT TERM
(
  exec >/dev/null 2>&1 </dev/null
  while sleep ${ON_WATCH_INTERVAL:-2}; do
    kill -0 $ON_ME 2>/dev/null || exit 0
    [ "$(ps -o ppid= -p $ON_ME 2>/dev/null | tr -d ' ')" = "$ON_PARENT" ] && continue
    kill -TERM $ON_ME
    exit 0
  done
) &
ON_WATCH=$!
wait $ON_PID
rc=$?
kill $ON_WATCH 2>/dev/null
exit $rc
`

// writeLock emits a blocking flock held on a file descriptor.
//
// The descriptor is inherited across the final exec, so the lock lives exactly
// as long as the command does and is released by the kernel however the command
// dies — no trap to get wrong, nothing left held by a killed ssh.
//
// A host without flock runs unserialised rather than refusing to run, but says
// so: silently dropping the guarantee is how you end up trusting a red suite
// that has no regression behind it.
func writeLock(w *strings.Builder, lockPath string) {
	dir := remote.QuotePath(path.Dir(lockPath))
	file := remote.QuotePath(lockPath)
	name := remote.Quote(strings.TrimSuffix(path.Base(lockPath), ".lock"))

	fmt.Fprintf(w, "mkdir -p %s || exit 1\n", dir)
	fmt.Fprintf(w, "if command -v flock >/dev/null 2>&1; then\n")
	fmt.Fprintf(w, "  exec 9>%s || exit 1\n", file)
	fmt.Fprintf(w, "  flock -n 9 || { printf '→ waiting for %%s\\n' %s >&2; flock 9 || exit 1; }\n", name)
	fmt.Fprintf(w, "else\n")
	fmt.Fprintf(w, "  printf 'on: no flock on this host; %%s runs unserialised\\n' %s >&2\n", name)
	fmt.Fprintf(w, "fi\n")
}

// writeSlotLock is writeLock with n lock files: the run polls for the first
// free slot, holds it on fd 9 the same way, and exports ON_SLOT. Without flock
// it runs unserialised as slot 1, with the same warning.
func writeSlotLock(w *strings.Builder, lockPath string, n int) {
	dir := remote.QuotePath(path.Dir(lockPath))
	base := strings.TrimSuffix(lockPath, ".lock")
	name := remote.Quote(strings.TrimSuffix(path.Base(lockPath), ".lock"))
	// The ~ in a quoted path expands via QuotePath; the slot number is appended outside it.
	fmt.Fprintf(w, "mkdir -p %s || exit 1\n", dir)
	fmt.Fprintf(w, "if command -v flock >/dev/null 2>&1; then\n")
	fmt.Fprintf(w, "  waited=\n")
	fmt.Fprintf(w, "  while :; do\n")
	fmt.Fprintf(w, "    for ON_SLOT in $(seq 1 %d); do\n", n)
	// Slot 1 is the plain NAME.lock, so a run from an older `on` (one exclusive
	// lock) still excludes slot 1 and can never overlap it.
	fmt.Fprintf(w, "      if [ $ON_SLOT = 1 ]; then exec 9>%s || exit 1; else exec 9>%s.$ON_SLOT.lock || exit 1; fi\n", remote.QuotePath(lockPath), remote.QuotePath(base))
	fmt.Fprintf(w, "      flock -n 9 && break 2\n")
	fmt.Fprintf(w, "    done\n")
	fmt.Fprintf(w, "    [ -n \"$waited\" ] || printf '→ waiting for a %%s slot\\n' %s >&2; waited=1\n", name)
	fmt.Fprintf(w, "    sleep 2\n")
	fmt.Fprintf(w, "  done\n")
	fmt.Fprintf(w, "else\n")
	fmt.Fprintf(w, "  ON_SLOT=1\n")
	fmt.Fprintf(w, "  printf 'on: no flock on this host; %%s runs unserialised\\n' %s >&2\n", name)
	fmt.Fprintf(w, "fi\n")
	fmt.Fprintf(w, "export ON_SLOT\n")
}

// writePrepare emits the staleness check around the prepare step.
//
// Staleness is mtime-based because rsync -a preserves modification times, so a
// file edited locally arrives newer than the stamp of the last prepare. `find
// | head -1` rather than `find -quit`, which is not in every find; the pipeline
// stops at the first hit either way.
//
// With no inputs declared the step runs once and never again, which is what a
// one-off bootstrap wants and is a trap for anything derived from source. The
// config comment says so.
func writePrepare(w *strings.Builder, r Run) {
	stamp := remote.QuotePath(r.Stamp)

	cond := fmt.Sprintf("[ ! -e %s ]", stamp)
	if len(r.PrepareInputs) > 0 {
		inputs := make([]string, len(r.PrepareInputs))
		for i, in := range r.PrepareInputs {
			inputs[i] = remote.Quote(in)
		}
		cond += fmt.Sprintf(" || [ -n \"$(find %s -newer %s -print 2>/dev/null | head -n 1)\" ]",
			strings.Join(inputs, " "), stamp)
	}

	fmt.Fprintf(w, "if %s; then\n", cond)
	fmt.Fprintf(w, "  printf '→ preparing mirror\\n' >&2\n")
	fmt.Fprintf(w, "  %s || exit $?\n", r.Prepare)
	fmt.Fprintf(w, "  mkdir -p %s && : > %s\n", remote.QuotePath(path.Dir(r.Stamp)), stamp)
	fmt.Fprintf(w, "fi\n")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
