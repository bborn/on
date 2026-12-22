package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bborn/on/internal/elastic"
	"github.com/bborn/on/internal/fleet"
	"github.com/bborn/on/internal/inventory"
	"github.com/bborn/on/internal/mirror"
	"github.com/bborn/on/internal/remote"
)

// chooseHost picks where an exec run goes among probed fixed hosts.
//
// Hosts are tried by priority (lowest first), then by most free memory. One is
// passed over when it is unreachable, has less than minFree MB available, or busy
// reports it already running the project's locked command, so a big preferred
// host that is mid-suite sends the next run on instead of queueing it there. ok is
// false when every candidate was passed over. A nil busy treats every host as idle.
func chooseHost(sts []fleet.Status, minFree int, busy func(inventory.Host) bool) (inventory.Host, int, bool) {
	ranked := make([]fleet.Status, 0, len(sts))
	for _, st := range sts {
		if st.Reachable && st.AvailMB >= minFree {
			ranked = append(ranked, st)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Host.Priority != ranked[j].Host.Priority {
			return ranked[i].Host.Priority < ranked[j].Host.Priority
		}
		return ranked[i].AvailMB > ranked[j].AvailMB
	})
	for _, st := range ranked {
		if busy != nil && busy(st.Host) {
			fmt.Fprintf(os.Stderr, "  %s is already running this project — trying the next host\n", st.Host.Name)
			continue
		}
		return st.Host, st.AvailMB, true
	}
	return inventory.Host{}, -1, false
}

// lockBusy reports whether a host is holding the project's exec lock, i.e. is
// mid-run. Projects without a lock never make a host busy. A host that cannot be
// asked counts as idle: the run's own lock still serialises it there.
func lockBusy(cfg inventory.ExecConfig) func(inventory.Host) bool {
	if cfg.Lock == "" {
		return nil
	}
	return func(h inventory.Host) bool {
		// With slots the host is busy only when every slot is held.
		if cfg.Slots > 1 {
			path := mirror.LockPath(h.Workdir, cfg.Lock)
			base := strings.TrimSuffix(path, ".lock")
			for i := 1; i <= cfg.Slots; i++ {
				slot := path
				if i > 1 {
					slot = fmt.Sprintf("%s.%d.lock", base, i)
				}
				if !lockHeld(h, slot) {
					return false
				}
			}
			return true
		}
		return lockHeld(h, mirror.LockPath(h.Workdir, cfg.Lock))
	}
}

// lockHeld is a variable so tests can stand in for ssh.
var lockHeld = func(h inventory.Host, lockPath string) bool {
	// flock -E sets a distinct exit status for "held by someone else", so a
	// missing directory or a host without flock reads as idle rather than busy.
	script := fmt.Sprintf("[ -e %s ] && command -v flock >/dev/null 2>&1 && flock -n -E 75 %s true",
		remote.QuotePath(lockPath), remote.QuotePath(lockPath))
	argv := remote.Command(h.SSH, remote.Options{BatchMode: true}, []string{"sh", "-c", script})
	err := exec.Command(argv[0], argv[1:]...).Run()
	ee, ok := err.(*exec.ExitError)
	return ok && ee.ExitCode() == 75
}

// execWorkers is how many test workers a run of repo will start on a host: the
// TEST_WORKERS in its exec env (host overrides included), or 1 when unset or not
// a plain number. It is what the run adds to the host's load.
func execWorkers(inv *inventory.Inventory, repo string) func(inventory.Host) int {
	cfg := inv.ExecFor(repo)
	return func(h inventory.Host) int {
		n, err := strconv.Atoi(strings.TrimSpace(h.ExecEnv(repo, cfg.Env)["TEST_WORKERS"]))
		if err != nil || n < 1 {
			return 1
		}
		return n
	}
}

// loadCheckOff is the escape hatch: ON_LOAD_CHECK=off turns every load check
// and wait off, for a run that must start now whatever the host is doing.
func loadCheckOff() bool { return os.Getenv("ON_LOAD_CHECK") == "off" }

// crowded reports why a probed host should not take another run, or "" when it
// has room: its 1-minute load plus the run's workers would pass the host's load
// limit (cores less headroom, or max_load), or its free memory is below
// min_free_mb.
//
// A Mac is held to more: it must also report normal memory pressure, and a probe
// that could not read its memory counts against it. macOS runs out of memory
// long before CPU, so when in doubt it is skipped. On Linux an unreadable figure
// (zero cores, no memory total) never blocks.
func crowded(st fleet.Status, workers int) string {
	h := st.Host
	if !h.LoadChecked() {
		return ""
	}
	if st.Cores > 0 {
		limit := h.LoadLimit(st.Cores)
		load := st.Load + float64(st.Reserved)
		if float64(workers) > limit {
			// The run is bigger than the host's room (a small host, a big
			// TEST_WORKERS): it takes the whole machine however it is counted,
			// so insisting on workers' worth of headroom would make an idle
			// host look full forever. Ask only that the host is mostly idle.
			if idle := math.Max(limit/2, 1); load > idle {
				return fmt.Sprintf("load %.0f/%d; a %d-worker run takes the whole host, so it waits until load is under %.0f", load, st.Cores, workers, idle)
			}
		} else if load+float64(workers) > limit {
			return fmt.Sprintf("load %.0f/%d, %d workers more would pass %.0f", load, st.Cores, workers, limit)
		}
	}
	min := h.MinFree(st.OS)
	if st.OS == "Darwin" {
		if st.Pressure != 1 {
			return fmt.Sprintf("memory pressure %s", pressureName(st.Pressure))
		}
		if st.TotalMB <= 0 || (min > 0 && st.AvailMB < min) {
			return fmt.Sprintf("%dM memory free, needs %dM", st.AvailMB, min)
		}
		return ""
	}
	if st.TotalMB > 0 && min > 0 && st.AvailMB < min {
		return fmt.Sprintf("%dM memory free, needs %dM", st.AvailMB, min)
	}
	return ""
}

func pressureName(p int) string {
	switch p {
	case 1:
		return "normal"
	case 2:
		return "warning"
	case 4:
		return "critical"
	}
	return "unknown"
}

// shed drops hosts that are too loaded for the run, returning the rest and a
// note for each one dropped. Unreachable hosts are kept for the chooser to skip.
func shed(sts []fleet.Status, workers func(inventory.Host) int) (kept []fleet.Status, notes []string) {
	if loadCheckOff() {
		return sts, nil
	}
	for _, st := range sts {
		if st.Reachable {
			if why := crowded(st, workers(st.Host)); why != "" {
				notes = append(notes, fmt.Sprintf("%s: %s", st.Host.Name, why))
				continue
			}
		}
		kept = append(kept, st)
	}
	return kept, notes
}

// rankFreest picks the reachable host with the most idle cores right now, and
// says why each other host was passed over.
//
// Idle cores, not load ratio: a small host with every core free beats a big one
// with a few. Ties go to the lower priority number, then to more free memory.
// A host that holds the project's lock on every slot is passed over, and so is
// one with less than minFree MB (the pool's own floor).
func rankFreest(sts []fleet.Status, minFree int, busy func(inventory.Host) bool) (fleet.Status, bool, map[string]string) {
	why := map[string]string{}
	ranked := make([]fleet.Status, 0, len(sts))
	for _, st := range sts {
		switch {
		case !st.Reachable:
		case st.AvailMB < minFree:
			why[st.Host.Name] = fmt.Sprintf("%dM memory free, the pool's floor is %dM", st.AvailMB, minFree)
		default:
			ranked = append(ranked, st)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.FreeCores() != b.FreeCores() {
			return a.FreeCores() > b.FreeCores()
		}
		if a.Host.Priority != b.Host.Priority {
			return a.Host.Priority < b.Host.Priority
		}
		return a.AvailMB > b.AvailMB
	})
	for _, st := range ranked {
		if busy != nil && busy(st.Host) {
			why[st.Host.Name] = "already running this project (every lock slot held)"
			continue
		}
		return st, true, why
	}
	return fleet.Status{}, false, why
}

// chooseFreest is rankFreest for callers that do not need the reasons; it says
// on stderr when a host was passed over for the project's lock.
func chooseFreest(sts []fleet.Status, minFree int, busy func(inventory.Host) bool) (fleet.Status, bool) {
	st, ok, why := rankFreest(sts, minFree, busy)
	for name, w := range why {
		if strings.HasPrefix(w, "already running") {
			fmt.Fprintf(os.Stderr, "  %s is already running this project — trying the next host\n", name)
		}
	}
	return st, ok
}

// decision is what automatic placement concludes from one round of probes. `on
// exec` acts on it and `on place` reports it, so the two cannot disagree.
type decision struct {
	Workers  func(inventory.Host) int
	Pool     inventory.Pool
	HasPool  bool
	Skipped  map[string]string // host -> why it was passed over
	Notes    []string          // the load reasons, for the wait line
	Pick     fleet.Status
	Picked   bool
	Statuses []fleet.Status
}

func decide(inv *inventory.Inventory, repo string, sts []fleet.Status) decision {
	d := decision{Workers: execWorkers(inv, repo), Skipped: map[string]string{}, Statuses: sts}
	d.Pool, d.HasPool = inv.PoolFor(repo)
	var kept []fleet.Status
	for _, st := range sts {
		if !st.Reachable {
			d.Skipped[st.Host.Name] = "unreachable"
			continue
		}
		if !loadCheckOff() {
			if why := crowded(st, d.Workers(st.Host)); why != "" {
				d.Skipped[st.Host.Name] = why
				d.Notes = append(d.Notes, fmt.Sprintf("%s: %s", st.Host.Name, why))
				continue
			}
		}
		kept = append(kept, st)
	}
	minFree := 0
	if d.HasPool {
		minFree = d.Pool.MinFreeMB
	}
	st, ok, why := rankFreest(kept, minFree, lockBusy(inv.ExecFor(repo)))
	for name, w := range why {
		d.Skipped[name] = w
	}
	d.Pick, d.Picked = st, ok
	return d
}

// A run that has been placed but has not started yet shows nothing in the host's
// 1-minute load, so several `on exec` within a minute would all pick the same
// host. Each placement therefore leaves a file on the host naming its workers;
// the probe adds the live ones (under 2 minutes old) to the load. The run removes
// its own file just before its command starts, when its real load takes over.
const reserveDir = "~/.cache/on/reserve"

// reserve records the run's workers on h and returns the file's path, or "" when
// it could not be written (placement then works as before).
var reserve = func(h inventory.Host, workers int) string {
	path := fmt.Sprintf("%s/%d-%d", reserveDir, os.Getpid(), time.Now().UnixNano())
	script := fmt.Sprintf("mkdir -p %s && echo %d > %s", remote.QuotePath(reserveDir), workers, remote.QuotePath(path))
	argv := remote.Command(h.SSH, remote.Options{BatchMode: true, ConnectTimeout: 8}, []string{"sh", "-c", script})
	if err := exec.Command(argv[0], argv[1:]...).Run(); err != nil {
		return ""
	}
	return path
}

// How often, and for how long, a run waits for a loaded host. Variables so tests
// need not.
var (
	loadPoll    = 15 * time.Second
	loadWaitMax = 60 * time.Minute
	// acquirePool starts or reuses a pool server without ever sharing a busy one.
	acquirePool = func(p inventory.Pool) (placement, error) { return acquireOpt(p, false, false) }
	sleepFor    = time.Sleep
)

// waitNote prints a waiting line when what is being waited on changes, and
// every few polls otherwise so a long wait shows it is alive.
func waitNote(polls int, last *string, notes []string) {
	msg := "waiting for " + strings.Join(notes, "; ")
	if msg != *last || polls%8 == 0 {
		fmt.Fprintf(os.Stderr, "  %s\n", msg)
		*last = msg
	}
}

// probeHosts is a variable so tests can stand in for ssh.
var probeHosts = fleet.Probe

// placeByCPU is automatic placement for `on exec`: the fixed host with the most
// idle cores that has room for the run, else a pool server, else (pool at its
// cap or budget, or no pool) wait and look again.
func placeByCPU(inv *inventory.Inventory, repo string) (placement, error) {
	workers := execWorkers(inv, repo)
	pool, hasPool := inv.PoolFor(repo)
	candidates := inv.HostsFor(repo)
	if len(candidates) == 0 && !hasPool {
		if inv.CloneURL(repo) != "" {
			return placement{}, fmt.Errorf(
				"no host has %q yet — name one to clone it there, e.g. `on <host> --repo %s claude`",
				repo, repo)
		}
		return placement{}, fmt.Errorf("unknown project %q — inventory knows: %s",
			repo, strings.Join(inv.ProjectNames(), ", "))
	}
	start := time.Now()
	var last string
	for polls := 0; ; polls++ {
		var sts []fleet.Status
		if len(candidates) > 0 {
			sts = probeHosts(candidates, false)
		}
		d := decide(inv, repo, sts)
		for name, w := range d.Skipped {
			if strings.HasPrefix(w, "already running") {
				fmt.Fprintf(os.Stderr, "  %s is already running this project — trying the next host\n", name)
			}
		}
		if d.Picked {
			st := d.Pick
			fmt.Fprintf(os.Stderr, "→ %s has the most free CPU (%.0f of %d cores idle)\n", st.Host.Name, st.FreeCores(), st.Cores)
			return placement{host: st.Host, done: func() {}, reservation: reserve(st.Host, workers(st.Host))}, nil
		}
		notes := d.Notes
		if hasPool {
			for _, n := range notes {
				fmt.Fprintf(os.Stderr, "  %s — passing over\n", n)
			}
			if len(sts) > 0 {
				fmt.Fprintf(os.Stderr, "  no fixed host has room for %s — using pool %s\n", repo, pool.Name)
			}
			p, err := acquirePool(pool)
			if err == nil {
				return p, nil
			}
			if !errors.Is(err, errPoolFull) && !errors.Is(err, elastic.ErrPaused) {
				return placement{}, err
			}
			notes = append(append([]string{}, notes...), fmt.Sprintf("pool %s: %v", pool.Name, err))
		}
		if len(d.Notes) == 0 {
			// Nothing was shed for load: every reachable host is just holding the
			// project's lock. Queue on the first by priority, behind its lock.
			if h, _, ok := chooseHost(sts, 0, nil); ok {
				return placement{host: h, done: func() {}}, nil
			}
			return placement{}, fmt.Errorf("no reachable host serves %q", repo)
		}
		if time.Since(start) > loadWaitMax {
			return placement{}, fmt.Errorf("gave up after %s waiting for %s", loadWaitMax, strings.Join(notes, "; "))
		}
		waitNote(polls, &last, notes)
		sleepFor(loadPoll)
	}
}

// waitForExplicitHost is the load check for `on exec <host> ...`. The choice is
// the caller's, so it is never rerouted: the run waits, warning why, until the
// host has room, and after loadWaitMax runs there anyway.
func waitForExplicitHost(h inventory.Host, workers int) string {
	if loadCheckOff() {
		return ""
	}
	start := time.Now()
	var last string
	for polls := 0; ; polls++ {
		sts := probeHosts([]inventory.Host{h}, false)
		if len(sts) == 0 || !sts[0].Reachable {
			return "" // the sync will say what is wrong
		}
		why := crowded(sts[0], workers)
		if why == "" {
			return reserve(h, workers)
		}
		if time.Since(start) > loadWaitMax {
			fmt.Fprintf(os.Stderr, "  %s is still busy (%s) after %s — running there anyway\n", h.Name, why, loadWaitMax)
			return reserve(h, workers)
		}
		waitNote(polls, &last, []string{h.Name + ": " + why})
		sleepFor(loadPoll)
	}
}
