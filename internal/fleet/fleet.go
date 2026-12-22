// Package fleet probes hosts concurrently for `on ls` and `on ps`.
package fleet

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/bborn/on/internal/inventory"
	"github.com/bborn/on/internal/remote"
	"github.com/bborn/on/internal/session"
)

// probeScript reports cores, total MB, available MB, 1-minute load, the OS name
// and, on macOS, the memory pressure level (1 normal, 2 warning, 4 critical; 0
// when unknown), then the workers other runs have reserved on the host in the
// last two minutes (see placement reservations: runs placed but not yet started,
// whose load the 1-minute average does not show).
//
// Every field degrades to a zero rather than failing, so one unreadable value on
// an unusual host does not blank the whole row. macOS counts free, inactive and
// speculative pages as available, the way Activity Monitor's "memory used" does
// not: it is the memory a new process can get without swapping others out.
const probeScript = `os=$(uname -s 2>/dev/null || echo unknown)
p=0
if [ "$os" = Darwin ]; then
c=$(sysctl -n hw.ncpu 2>/dev/null || echo 0)
t=$(sysctl -n hw.memsize 2>/dev/null | awk '{printf "%d", $1/1048576}')
a=$(vm_stat 2>/dev/null | awk '/page size of/{ps=$8} /^Pages (free|inactive|speculative):/{n+=$3} END{printf "%d", n*ps/1048576}')
l=$(sysctl -n vm.loadavg 2>/dev/null | awk '{print $2}')
p=$(sysctl -n kern.memorystatus_vm_pressure_level 2>/dev/null || echo 0)
else
c=$(nproc 2>/dev/null || echo 0)
t=$(awk '/^MemTotal:/{printf "%d", $2/1024}' /proc/meminfo 2>/dev/null || echo 0)
a=$(awk '/^MemAvailable:/{printf "%d", $2/1024}' /proc/meminfo 2>/dev/null || echo 0)
l=$(cut -d" " -f1 /proc/loadavg 2>/dev/null || echo 0)
fi
rv=0
for f in $(find "$HOME/.cache/on/reserve" -type f -mmin -2 2>/dev/null); do
n=$(cat "$f" 2>/dev/null)
case "$n" in ''|*[!0-9]*) n=0;; esac
rv=$((rv + n))
done
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "${c:-0}" "${t:-0}" "${a:-0}" "${l:-0}" "$os" "${p:-0}" "$rv"`

// Status is one host's probe result.
type Status struct {
	Host      inventory.Host
	Reachable bool
	Err       string

	Cores   int
	TotalMB int
	AvailMB int
	Load    float64

	// OS is uname -s ("Linux", "Darwin"). Pressure is macOS's memory pressure
	// level: 1 normal, 2 warning, 4 critical, 0 unknown or not macOS.
	OS       string
	Pressure int

	// Reserved is the workers of runs placed here in the last two minutes that
	// have not started yet; placement adds it to Load.
	Reserved int

	Sessions []session.Info
}

// FreeCores is how many cores are idle by the 1-minute load, never below zero.
// It is what automatic placement ranks by: a 4-core host at load 0 beats a
// 32-core host at load 30, which a load ratio would get the other way round.
func (s Status) FreeCores() float64 {
	if f := float64(s.Cores) - s.Load; f > 0 {
		return f
	}
	return 0
}

// AvailPct is the share of memory still available, the same signal the daemon's
// memory guard uses. Returns -1 when unknown.
func (s Status) AvailPct() int {
	if s.TotalMB <= 0 {
		return -1
	}
	return s.AvailMB * 100 / s.TotalMB
}

// Probe queries every host concurrently. A slow or unreachable host delays only
// its own row, never the listing.
func Probe(hosts []inventory.Host, withSessions bool) []Status {
	out := make([]Status, len(hosts))
	var wg sync.WaitGroup

	for i, h := range hosts {
		wg.Add(1)
		go func(i int, h inventory.Host) {
			defer wg.Done()
			out[i] = probeOne(h, withSessions)
		}(i, h)
	}
	wg.Wait()
	return out
}

func probeOne(h inventory.Host, withSessions bool) Status {
	st := Status{Host: h}

	script := probeScript
	if withSessions {
		script += "\n" + session.ListScript()
	}

	// BatchMode keeps an ssh password prompt from hanging the whole listing.
	argv := remote.Command(h.SSH, remote.Options{
		BatchMode:      true,
		ConnectTimeout: 8,
	}, []string{"sh", "-c", script})

	cmd := exec.Command(argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		st.Err = firstLine(stderr.String())
		if st.Err == "" {
			st.Err = err.Error()
		}
		return st
	}

	st.Reachable = true
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) > 0 {
		parseProbe(&st, lines[0])
	}
	if withSessions && len(lines) > 1 {
		st.Sessions = session.ParseList(strings.Join(lines[1:], "\n"))
	}
	return st
}

func parseProbe(st *Status, line string) {
	f := strings.Split(line, "\t")
	if len(f) < 4 {
		return
	}
	st.Cores, _ = strconv.Atoi(strings.TrimSpace(f[0]))
	st.TotalMB, _ = strconv.Atoi(strings.TrimSpace(f[1]))
	st.AvailMB, _ = strconv.Atoi(strings.TrimSpace(f[2]))
	st.Load, _ = strconv.ParseFloat(strings.TrimSpace(f[3]), 64)
	if len(f) >= 6 {
		st.OS = strings.TrimSpace(f[4])
		st.Pressure, _ = strconv.Atoi(strings.TrimSpace(f[5]))
	}
	if len(f) >= 7 {
		st.Reserved, _ = strconv.Atoi(strings.TrimSpace(f[6]))
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
