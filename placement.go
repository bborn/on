package main

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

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

// crowded reports why a probed host should not take another run, or "" when it
// has room: its 1-minute load plus the run's workers would pass the host's load
// limit (cores less headroom, or max_load), or its free memory is below min_free_mb.
// Unknown figures (a probe that read zero cores or no memory) never block.
func crowded(st fleet.Status, workers int) string {
	h := st.Host
	if h.LoadChecked() && st.Cores > 0 {
		limit := h.LoadLimit(st.Cores)
		if st.Load+float64(workers) > limit {
			return fmt.Sprintf("load %.0f/%d, %d workers more would pass %.0f", st.Load, st.Cores, workers, limit)
		}
	}
	if h.LoadChecked() && st.TotalMB > 0 && h.MinFree() > 0 && st.AvailMB < h.MinFree() {
		return fmt.Sprintf("%dM memory free, needs %dM", st.AvailMB, h.MinFree())
	}
	return ""
}

// shed drops hosts that are too loaded for the run, returning the rest and a
// note for each one dropped. Unreachable hosts are kept for chooseHost to skip.
func shed(sts []fleet.Status, workers func(inventory.Host) int) (kept []fleet.Status, notes []string) {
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

// How often, and for how long, a run waits for a loaded host. Variables so tests
// need not.
var (
	loadPoll    = 15 * time.Second
	loadWaitMax = 60 * time.Minute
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
