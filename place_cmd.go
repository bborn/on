package main

import (
	"encoding/json"
	"fmt"
	"os"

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
}

// on place [--repo <project>] [--json] — what `on exec` sees, and what it would
// pick this instant. Nothing is started or locked.
func cmdPlace(args []string) error {
	o, rest, err := parseFlags(args)
	if err != nil {
		return err
	}
	asJSON := false
	for _, a := range rest {
		if a == "--json" {
			asJSON = true
		} else {
			return fmt.Errorf("usage: on place [--repo <project>] [--json]")
		}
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
	var hosts []inventory.Host
	if repo != "" {
		hosts = inv.HostsFor(repo)
	}
	if len(hosts) == 0 {
		hosts = allHosts(inv)
	}
	rep := placeReport{Project: repo, Workers: 1}
	if repo != "" {
		if len(hosts) > 0 {
			rep.Workers = execWorkers(inv, repo)(hosts[0])
		}
	}
	workers := func(h inventory.Host) int {
		if repo == "" {
			return 1
		}
		return execWorkers(inv, repo)(h)
	}
	sts := probeHosts(hosts, false)
	kept, _ := shed(sts, workers)
	fits := map[string]bool{}
	for _, k := range kept {
		fits[k.Host.Name] = true
	}
	for _, st := range sts {
		m := machineReport{Name: st.Host.Name, Reachable: st.Reachable, Error: st.Err, OS: st.OS, Cores: st.Cores,
			Load: st.Load, FreeCores: st.FreeCores(), TotalMB: st.TotalMB, AvailMB: st.AvailMB, Pressure: st.Pressure}
		if st.Reachable {
			m.Skipped = crowded(st, workers(st.Host))
		} else {
			m.Skipped = "unreachable"
		}
		rep.Machines = append(rep.Machines, m)
	}
	rep.Pick = "wait"
	if best, ok := chooseFreest(kept, 0, nil); ok {
		rep.Pick = best.Host.Name
	} else if repo != "" {
		if pool, ok := inv.PoolFor(repo); ok {
			rep.Pick = "pool:" + pool.Name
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
	fmt.Printf("on exec would use: %s\n", rep.Pick)
	return nil
}
