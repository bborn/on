// Package budget is one machine-wide pool of test-worker tokens.
//
// Every tool that starts a test suite (`on exec`, bin/ci, bin/rails test) used
// to size itself as if it owned the machine. Here each run asks for the workers
// it wants and is granted what the pool has: a token is a flock on a file, so
// it is released by the kernel when the last process holding the descriptor
// dies, however it dies. The run's command is exec'd with the descriptors
// inherited, so the tokens live exactly as long as the suite does.
//
// Modes: "log" (the default) takes whatever tokens are free, never waits and
// never changes the command's worker count, and records what enforcement
// would have done; "enforce" waits, caps the grant and sets TEST_WORKERS.
package budget

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

// HeldEnv is set for everything running under a grant, so a nested
// `on budget run` (bin/ci inside `on exec`) passes through instead of taking
// a second grant and deadlocking against its own parent.
const HeldEnv = "ON_BUDGET_HELD"

// Config is ~/.config/on/budget.yaml. Every field is optional.
type Config struct {
	Tokens      int     `yaml:"tokens"`        // pool size; default 28 (32 cores minus 4 for the system)
	Mode        string  `yaml:"mode"`          // "log" (default) or "enforce"
	MaxPerRun   int     `yaml:"max_per_run"`   // no single run holds more; default 12
	BaseGB      float64 `yaml:"base_gb"`       // memory kept free for everything else; default 16
	PerWorkerGB float64 `yaml:"per_worker_gb"` // memory each worker needs; default 1.5
}

func (c *Config) defaults() {
	if c.Tokens <= 0 {
		c.Tokens = 28
	}
	if c.Mode == "" {
		c.Mode = "log"
	}
	if c.MaxPerRun <= 0 {
		c.MaxPerRun = 12
	}
	if c.BaseGB == 0 {
		c.BaseGB = 16
	}
	if c.PerWorkerGB == 0 {
		c.PerWorkerGB = 1.5
	}
}

// Enforcing reports whether the pool limits runs rather than just observing.
func (c Config) Enforcing() bool { return c.Mode == "enforce" }

// ConfigPath sits beside hosts.yaml.
func ConfigPath() string {
	if p := os.Getenv("ON_BUDGET_CONFIG"); p != "" {
		return p
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "on", "budget.yaml")
}

// StateDir holds the token files, the queue lock and the log.
func StateDir() string {
	if p := os.Getenv("ON_BUDGET_DIR"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "on", "budget")
}

// Load reads the config; a missing file is the defaults.
func Load(path string) (Config, error) {
	var c Config
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return c, err
	}
	if err == nil {
		if err := yaml.Unmarshal(raw, &c); err != nil {
			return c, fmt.Errorf("parsing %s: %w", path, err)
		}
	}
	c.defaults()
	if c.Mode != "log" && c.Mode != "enforce" {
		return c, fmt.Errorf("%s: mode must be log or enforce, not %q", path, c.Mode)
	}
	return c, nil
}

// Grant is what a run holds. Keep Files open until the command is running.
type Grant struct {
	Workers int // tokens held
	Want    int // after the per-run cap
	Waited  time.Duration
	Free    int // tokens free when the request arrived
	Files   []*os.File
}

// Request is one run's ask.
type Request struct {
	Want, Min int
	Cmd       string // for the log
}

// Pool is a pool in a directory.
type Pool struct {
	Cfg Config
	Dir string

	// AvailMB reports available memory; ok false means unknown (no limit).
	AvailMB func() (mb int64, ok bool)
	Poll    time.Duration
	Out     io.Writer // waiting notices
	Now     func() time.Time
}

// NewPool is a pool with the real memory probe.
func NewPool(cfg Config, dir string) *Pool {
	return &Pool{Cfg: cfg, Dir: dir, AvailMB: MemAvailableMB, Poll: 2 * time.Second, Out: os.Stderr, Now: time.Now}
}

func (p *Pool) tokenPath(i int) string { return filepath.Join(p.Dir, fmt.Sprintf("token.%02d", i)) }

// takeFree locks every free token (up to limit) without waiting.
func (p *Pool) takeFree(limit int) ([]*os.File, int, error) {
	var held []*os.File
	free := 0
	for i := 1; i <= p.Cfg.Tokens; i++ {
		f, err := os.OpenFile(p.tokenPath(i), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			release(held)
			return nil, 0, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			continue
		}
		free++
		if len(held) < limit {
			held = append(held, f)
		} else {
			f.Close() // closing drops the lock
		}
	}
	return held, free, nil
}

func release(fs []*os.File) {
	for _, f := range fs {
		f.Close()
	}
}

// Release gives the tokens back (the kernel does it anyway at process death).
func (g *Grant) Release() { release(g.Files); g.Files = nil }

// memCap is how many workers the free memory allows; -1 means no limit.
func (p *Pool) memCap() int {
	mb, ok := p.AvailMB()
	if !ok {
		return -1
	}
	n := int((float64(mb)/1024 - p.Cfg.BaseGB) / p.Cfg.PerWorkerGB)
	if n < 0 {
		n = 0
	}
	return n
}

// Acquire gets tokens for r. In log mode it never waits.
func (p *Pool) Acquire(r Request) (*Grant, error) {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return nil, err
	}
	want := r.Want
	if want < 1 {
		want = 1
	}
	if want > p.Cfg.MaxPerRun {
		want = p.Cfg.MaxPerRun
	}
	if want > p.Cfg.Tokens {
		want = p.Cfg.Tokens // more than the pool holds could never be granted
	}
	min := r.Min
	if min < 1 {
		min = (want + 1) / 2
	}
	if min > want {
		min = want
	}
	start := p.Now()

	if !p.Cfg.Enforcing() {
		held, free, err := p.takeFree(want)
		if err != nil {
			return nil, err
		}
		g := &Grant{Workers: len(held), Want: want, Free: free, Files: held}
		p.log(r, g, min)
		return g, nil
	}

	// One waiter at a time collects tokens, so a big request is not starved by
	// a stream of small ones taking each token as it frees up.
	q, err := os.OpenFile(filepath.Join(p.Dir, "queue.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	if err := syscall.Flock(int(q.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}

	told := false
	firstFree := -1
	for {
		limit := want
		if m := p.memCap(); m >= 0 && m < limit {
			limit = m
		}
		held, free, err := p.takeFree(limit)
		if err != nil {
			return nil, err
		}
		if firstFree < 0 {
			firstFree = free
		}
		if len(held) >= min {
			g := &Grant{Workers: len(held), Want: want, Free: firstFree, Waited: p.Now().Sub(start), Files: held}
			p.log(r, g, min)
			return g, nil
		}
		release(held)
		if !told {
			fmt.Fprintf(p.Out, "→ waiting for test workers (%d free, need %d of %d wanted)\n", free, min, want)
			told = true
		}
		time.Sleep(p.Poll)
	}
}

func (p *Pool) log(r Request, g *Grant, min int) {
	f, err := os.OpenFile(filepath.Join(p.Dir, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	would := ""
	if !p.Cfg.Enforcing() && g.Workers < min {
		would = " would_wait=yes"
	}
	fmt.Fprintf(f, "%s mode=%s pid=%d want=%d min=%d granted=%d free=%d waited=%s%s cmd=%s\n",
		p.Now().UTC().Format(time.RFC3339), p.Cfg.Mode, os.Getpid(), g.Want, min, g.Workers, g.Free,
		g.Waited.Round(time.Second), would, filepath.Base(r.Cmd))
}

// Status counts the tokens that are free right now.
func (p *Pool) Status() (free int, err error) {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return 0, err
	}
	held, free, err := p.takeFree(0)
	release(held)
	return free, err
}

// Tail returns the last n log lines.
func (p *Pool) Tail(n int) []string {
	f, err := os.Open(filepath.Join(p.Dir, "log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}

// MemAvailableMB reads MemAvailable from /proc/meminfo (Linux only).
func MemAvailableMB() (int64, bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "MemAvailable:") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					return kb / 1024, true
				}
			}
		}
	}
	return 0, false
}

// KeepOnExec clears close-on-exec so the tokens survive the exec of the command.
func KeepOnExec(fs []*os.File) error {
	for _, f := range fs {
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_SETFD, 0); e != 0 {
			return e
		}
	}
	return nil
}
