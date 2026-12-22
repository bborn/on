package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bborn/on/internal/elastic"
	"github.com/bborn/on/internal/fleet"
	"github.com/bborn/on/internal/inventory"
)

type machineReport struct {
	Name      string  `json:"name"`
	Reachable bool    `json:"reachable"`
	Error     string  `json:"error,omitempty"`
	OS        string  `json:"os,omitempty"`
	Cores     int     `json:"cores"`
	Load      float64 `json:"load"`
	FreeCores float64 `json:"free_cores"`
	TotalMB   int     `json:"total_mb"`
	AvailMB   int     `json:"avail_mb"`
	Pressure  int     `json:"memory_pressure,omitempty"`
	// Skipped is why automatic placement would pass over this host right now.
	Skipped string `json:"skipped,omitempty"`
}

type placeReport struct {
	Project  string          `json:"project,omitempty"`
	Workers  int             `json:"workers"`
	Machines []machineReport `json:"machines"`
	// Pick is the host `on exec` would use now, "pool:<name>" when it would
	// overflow, or "wait" when it would wait.
	Pick string `json:"pick"`
	// PickNote says why the pick is "wait" (pool at its cap or budget, say).
	PickNote string `json:"pick_note,omitempty"`
	// Projects is the pick for every project the inventory knows, from the same
	// probes, so a fleet view can show where each kind of work would go.
	Projects []projectPick `json:"projects,omitempty"`
}

type projectPick struct {
	Project string `json:"project"`
	Workers int    `json:"workers"`
	Pick    string `json:"pick"`
	Note    string `json:"note,omitempty"`
}

// poolRoom says why a pool cannot take another run right now, or "" when it can
// (an idle server to reuse, or room under max_servers and budget). It starts and
// changes nothing; it is the check acquire makes, without acting on it.
var poolRoom = func(pool inventory.Pool) string {
	m := elastic.New(pool)
	if day := m.PausedDay(); day == elastic.UTCDay(time.Now()) {
		return "daily budget reached"
	}
	servers, err := m.List()
	if err != nil {
		return "cannot list servers: " + err.Error()
	}
	var running []elastic.Server
	for _, s := range servers {
		if s.Status == "running" {
			running = append(running, s)
		}
	}
	if idle, _ := splitBusy(pool, running); len(idle) > 0 {
		return ""
	}
	if len(servers) >= pool.MaxServers {
		return fmt.Sprintf("at max_servers (%d)", pool.MaxServers)
	}
	return ""
}

// pickOf turns a decision into what `on exec` would do right now.
func pickOf(d decision) (pick, note string) {
	if d.Picked {
		return d.Pick.Host.Name, ""
	}
	if d.HasPool {
		if why := poolRoom(d.Pool); why == "" {
			return "pool:" + d.Pool.Name, ""
		} else {
			return "wait", "pool " + d.Pool.Name + ": " + why
		}
	}
	return "wait", strings.Join(d.Notes, "; ")
}

// on place [--repo <project>] [--json] — what `on exec` sees, and what it would
// pick this instant. It runs the same decision as `on exec` (load, workers,
// reservations, project lock, pool floor and cap) and starts or locks nothing.
// Without a project it also lists the pick for every project.
func cmdPlace(args []string) error {
	// --json is place's own flag; parseFlags knows only the shared ones and
	// rejects anything else, so take it out first.
	asJSON := false
	var shared []string
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			shared = append(shared, a)
		}
	}
	o, rest, err := parseFlags(shared)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("usage: on place [--repo <project>] [--json]")
	}
	inv, err := load()
	if err != nil {
		return err
	}
	repo := o.repo
	if repo == "" {
		if wd, err := os.Getwd(); err == nil {
			repo = detectProject(inv, wd)
		}
	}
	// One round of probes serves every project.
	byName := map[string]fleet.Status{}
	for _, st := range probeHosts(allHosts(inv), false) {
		byName[st.Host.Name] = st
	}
	statusesFor := func(project string) []fleet.Status {
		hosts := inv.HostsFor(project)
		if project == "" || len(hosts) == 0 {
			hosts = allHosts(inv)
		}
		var sts []fleet.Status
		for _, h := range hosts {
			sts = append(sts, byName[h.Name])
		}
		return sts
	}

	d := decide(inv, repo, statusesFor(repo))
	rep := placeReport{Project: repo, Workers: 1}
	if len(d.Statuses) > 0 && repo != "" {
		rep.Workers = d.Workers(d.Statuses[0].Host)
	}
	for _, st := range d.Statuses {
		m := machineReport{Name: st.Host.Name, Reachable: st.Reachable, Error: st.Err, OS: st.OS, Cores: st.Cores,
			Load: st.Load + float64(st.Reserved), FreeCores: st.FreeCores(), TotalMB: st.TotalMB, AvailMB: st.AvailMB,
			Pressure: st.Pressure, Skipped: d.Skipped[st.Host.Name]}
		rep.Machines = append(rep.Machines, m)
	}
	rep.Pick, rep.PickNote = pickOf(d)
	if repo == "" {
		for _, p := range inv.ProjectNames() {
			pd := decide(inv, p, statusesFor(p))
			pick, note := pickOf(pd)
			w := 1
			if len(pd.Statuses) > 0 {
				w = pd.Workers(pd.Statuses[0].Host)
			}
			rep.Projects = append(rep.Projects, projectPick{Project: p, Workers: w, Pick: pick, Note: note})
		}
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(rep)
	}
	for _, m := range rep.Machines {
		line := fmt.Sprintf("%-10s %5.1f free of %d cores  %6dM free", m.Name, m.FreeCores, m.Cores, m.AvailMB)
		if m.Skipped != "" {
			line += "  — skipped: " + m.Skipped
		}
		fmt.Println(line)
	}
	fmt.Printf("on exec would use: %s", rep.Pick)
	if rep.PickNote != "" {
		fmt.Printf(" (%s)", rep.PickNote)
	}
	fmt.Println()
	for _, p := range rep.Projects {
		fmt.Printf("  %-14s %s\n", p.Project, p.Pick)
	}
	return nil
}
