package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bborn/on/internal/elastic"
	"github.com/bborn/on/internal/fleet"
	"github.com/bborn/on/internal/inventory"
)

func st(name string, prio, avail int) fleet.Status {
	return fleet.Status{Host: inventory.Host{Name: name, Priority: prio}, Reachable: true, AvailMB: avail}
}

func TestChooseHostPrefersLowerPriorityOverMoreMemory(t *testing.T) {
	h, _, ok := chooseHost([]fleet.Status{st("small", 1, 30000), st("big", 0, 9000)}, 8000, nil)
	if !ok || h.Name != "big" {
		t.Fatalf("got %q ok=%v, want big", h.Name, ok)
	}
}

func TestChooseHostEqualPriorityFallsBackToMostMemory(t *testing.T) {
	h, _, _ := chooseHost([]fleet.Status{st("a", 0, 9000), st("b", 0, 20000)}, 0, nil)
	if h.Name != "b" {
		t.Fatalf("got %q, want b", h.Name)
	}
}

func TestChooseHostSkipsBusyAndShortHosts(t *testing.T) {
	sts := []fleet.Status{st("busy", 0, 90000), st("short", 1, 1000), st("next", 2, 9000)}
	busy := func(h inventory.Host) bool { return h.Name == "busy" }
	h, _, ok := chooseHost(sts, 8000, busy)
	if !ok || h.Name != "next" {
		t.Fatalf("got %q ok=%v, want next", h.Name, ok)
	}
}

func TestChooseHostReportsNoneWhenAllPassedOver(t *testing.T) {
	sts := []fleet.Status{st("busy", 0, 90000), {Host: inventory.Host{Name: "down"}, Reachable: false, AvailMB: 99999}}
	if _, _, ok := chooseHost(sts, 0, func(inventory.Host) bool { return true }); ok {
		t.Fatal("want no host when every candidate is busy or unreachable")
	}
}

func TestLockBusyIsNilWithoutALock(t *testing.T) {
	if lockBusy(inventory.ExecConfig{}) != nil {
		t.Fatal("a project without a lock must never make a host busy")
	}
}

func TestLockBusyAsksTheHostAtItsLockPath(t *testing.T) {
	old := lockHeld
	defer func() { lockHeld = old }()
	var asked string
	lockHeld = func(h inventory.Host, p string) bool { asked = p; return true }
	busy := lockBusy(inventory.ExecConfig{Lock: "myapp"})
	if !busy(inventory.Host{Name: "x", Workdir: "~/projects"}) || asked == "" {
		t.Fatalf("busy not reported or lock path not passed (asked %q)", asked)
	}
}

func loaded(name string, cores int, load float64, availMB int) fleet.Status {
	return fleet.Status{Host: inventory.Host{Name: name}, Reachable: true,
		Cores: cores, Load: load, TotalMB: 128000, AvailMB: availMB}
}

func stubProbe(t *testing.T, f func([]inventory.Host) []fleet.Status) func() {
	t.Helper()
	old := probeHosts
	probeHosts = func(hs []inventory.Host, _ bool) []fleet.Status { return f(hs) }
	return func() { probeHosts = old }
}

// twoHostInventory serves project ik from ivo (priority 0) and small (priority 1).
func twoHostInventory() *inventory.Inventory {
	return &inventory.Inventory{Hosts: map[string]inventory.Host{
		"ivo":   {Name: "ivo", Priority: 0, Repos: map[string]string{"ik": "~/ik"}},
		"small": {Name: "small", Priority: 1, Repos: map[string]string{"ik": "~/ik"}},
	}}
}

func workers(n int) func(inventory.Host) int { return func(inventory.Host) int { return n } }

func TestCrowdedWhenLoadPlusWorkersPassesCoresLessHeadroom(t *testing.T) {
	// 32 cores, default headroom 2: limit 30.
	if why := crowded(loaded("ivo", 32, 20, 90000), 10); why != "" {
		t.Errorf("20+10 = 30 fits, got %q", why)
	}
	why := crowded(loaded("ivo", 32, 21, 90000), 10)
	if why == "" || !strings.Contains(why, "load 21/32") {
		t.Errorf("21+10 should be crowded with the load in the note, got %q", why)
	}
}

func TestCrowdedHonoursPerHostSettings(t *testing.T) {
	zero, off := 0, false
	st := loaded("ivo", 32, 25, 90000)
	st.Host.LoadHeadroom = &zero
	if why := crowded(st, 7); why != "" {
		t.Errorf("headroom 0: 25+7 = 32 fits, got %q", why)
	}
	st.Host.MaxLoad = 28
	if why := crowded(st, 7); why == "" {
		t.Error("max_load 28 should override cores-headroom")
	}
	st.Host.LoadCheck = &off
	if why := crowded(st, 99); why != "" {
		t.Errorf("load_check false should never block, got %q", why)
	}
}

func TestCrowdedOnLowMemoryOnlyWhenKnown(t *testing.T) {
	if why := crowded(loaded("ivo", 32, 1, 1000), 1); why == "" {
		t.Error("1000M free is under the 2048M default")
	}
	unknown := loaded("ivo", 0, 99, 0)
	unknown.TotalMB = 0
	if why := crowded(unknown, 50); why != "" {
		t.Errorf("a probe that read nothing must not block, got %q", why)
	}
}

func TestShedKeepsRoomyHostsAndNotesTheRest(t *testing.T) {
	sts := []fleet.Status{loaded("ivo", 32, 51, 90000), loaded("other", 32, 2, 90000)}
	kept, notes := shed(sts, workers(10))
	if len(kept) != 1 || kept[0].Host.Name != "other" {
		t.Fatalf("kept %v", kept)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "ivo: load 51/32") {
		t.Fatalf("notes %v", notes)
	}
}

func TestExecWorkersReadsTestWorkersWithHostOverride(t *testing.T) {
	inv := &inventory.Inventory{Exec: map[string]inventory.ExecConfig{
		"ik": {Env: map[string]string{"TEST_WORKERS": "16"}}}}
	h := inventory.Host{Exec: map[string]inventory.HostExec{"ik": {Env: map[string]string{"TEST_WORKERS": "24"}}}}
	if n := execWorkers(inv, "ik")(inventory.Host{}); n != 16 {
		t.Errorf("project env: got %d, want 16", n)
	}
	if n := execWorkers(inv, "ik")(h); n != 24 {
		t.Errorf("host override: got %d, want 24", n)
	}
	if n := execWorkers(inv, "none")(h); n != 1 {
		t.Errorf("unset: got %d, want 1", n)
	}
}

func mac(load float64, availMB, pressure int) fleet.Status {
	return fleet.Status{Host: inventory.Host{Name: "bruce", Priority: 5}, Reachable: true, OS: "Darwin",
		Cores: 10, Load: load, TotalMB: 24576, AvailMB: availMB, Pressure: pressure}
}

func TestMacNeedsNormalPressureAndHighFreeMemory(t *testing.T) {
	if why := crowded(mac(1, 12000, 1), 2); why != "" {
		t.Errorf("idle Mac with 12G free and normal pressure should fit, got %q", why)
	}
	if why := crowded(mac(1, 12000, 2), 2); !strings.Contains(why, "pressure warning") {
		t.Errorf("warning pressure must skip, got %q", why)
	}
	if why := crowded(mac(1, 6000, 1), 2); !strings.Contains(why, "needs 8192M") {
		t.Errorf("6G free is under the 8G floor, got %q", why)
	}
	if why := crowded(mac(1, 12000, 0), 2); why == "" {
		t.Error("unknown pressure means in doubt: skip")
	}
	lowTotal := mac(1, 12000, 1)
	lowTotal.TotalMB = 0
	if why := crowded(lowTotal, 2); why == "" {
		t.Error("an unreadable memory total on a Mac means in doubt: skip")
	}
	n := 4000
	m := mac(1, 6000, 1)
	m.Host.MinFreeMB = &n
	if why := crowded(m, 2); why != "" {
		t.Errorf("min_free_mb should lower the Mac floor, got %q", why)
	}
}

func TestChooseFreestRanksByIdleCoresNotRatio(t *testing.T) {
	ivo := loaded("ivo", 32, 20, 90000)  // 12 idle
	mona := loaded("mona", 4, 0.2, 9000) // 3.8 idle
	got, ok := chooseFreest([]fleet.Status{mona, ivo}, 0, nil)
	if !ok || got.Host.Name != "ivo" {
		t.Fatalf("got %q", got.Host.Name)
	}
	ivo.Load = 31 // 1 idle: now the small idle host wins
	got, _ = chooseFreest([]fleet.Status{ivo, mona}, 0, nil)
	if got.Host.Name != "mona" {
		t.Fatalf("got %q, want mona", got.Host.Name)
	}
}

func TestChooseFreestTieGoesToPriorityAndSkipsLockedHosts(t *testing.T) {
	a, b := loaded("a", 8, 0, 9000), loaded("b", 8, 0, 9000)
	a.Host.Priority, b.Host.Priority = 1, 0
	got, _ := chooseFreest([]fleet.Status{a, b}, 0, nil)
	if got.Host.Name != "b" {
		t.Fatalf("got %q", got.Host.Name)
	}
	got, _ = chooseFreest([]fleet.Status{a, b}, 0, func(h inventory.Host) bool { return h.Name == "b" })
	if got.Host.Name != "a" {
		t.Fatalf("got %q", got.Host.Name)
	}
}

func noSleep(t *testing.T) *int {
	t.Helper()
	n := 0
	old := sleepFor
	sleepFor = func(time.Duration) { n++ }
	t.Cleanup(func() { sleepFor = old })
	return &n
}

func TestPlaceByCPUPicksFreestAmongIvoMonaBruce(t *testing.T) {
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		return []fleet.Status{
			{Host: hs[0], Reachable: true, Cores: 32, Load: 10, TotalMB: 1e5, AvailMB: 9e4, OS: "Linux"},
			{Host: hs[1], Reachable: true, Cores: 4, Load: 0, TotalMB: 1e5, AvailMB: 9e4, OS: "Linux"},
		}
	})()
	noSleep(t)
	p, err := placeByCPU(twoHostInventory(), "ik")
	if err != nil || p.host.Name != "ivo" {
		t.Fatalf("got %q %v", p.host.Name, err)
	}
}

func TestPlaceByCPUWaitsWhenNoPoolAndLoadDrops(t *testing.T) {
	loads := []float64{60, 45, 4}
	probes := 0
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		l := loads[min(probes, len(loads)-1)]
		probes++
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: l, TotalMB: 1e5, AvailMB: 9e4}}
	})()
	slept := noSleep(t)
	inv := twoHostInventory()
	delete(inv.Hosts, "small")
	inv.Exec = map[string]inventory.ExecConfig{"ik": {Env: map[string]string{"TEST_WORKERS": "10"}}}
	p, err := placeByCPU(inv, "ik")
	if err != nil || p.host.Name != "ivo" || *slept != 2 {
		t.Fatalf("got %q %v after %d sleeps, want ivo after 2", p.host.Name, err, *slept)
	}
}

func TestPlaceByCPUOverflowsToPoolInsteadOfWaiting(t *testing.T) {
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: 70, TotalMB: 1e5, AvailMB: 9e4}}
	})()
	slept := noSleep(t)
	old := acquirePool
	acquirePool = func(inventory.Pool) (placement, error) {
		return placement{host: inventory.Host{Name: "hetzner-1"}, done: func() {}}, nil
	}
	defer func() { acquirePool = old }()
	inv := poolInventory()
	p, err := placeByCPU(inv, "ik")
	if err != nil || p.host.Name != "hetzner-1" || *slept != 0 {
		t.Fatalf("got %q %v, slept %d", p.host.Name, err, *slept)
	}
}

func TestPlaceByCPUWaitsOnlyWhenPoolFullOrOverBudget(t *testing.T) {
	for name, poolErr := range map[string]error{"cap": errPoolFull, "budget": fmt.Errorf("pool: %w", elastic.ErrPaused)} {
		t.Run(name, func(t *testing.T) {
			probes := 0
			defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
				l := 70.0
				if probes++; probes > 2 {
					l = 1
				}
				return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: l, TotalMB: 1e5, AvailMB: 9e4}}
			})()
			slept := noSleep(t)
			old := acquirePool
			acquirePool = func(inventory.Pool) (placement, error) { return placement{}, poolErr }
			defer func() { acquirePool = old }()
			p, err := placeByCPU(poolInventory(), "ik")
			if err != nil || p.host.Name != "ivo" || *slept != 2 {
				t.Fatalf("got %q %v, slept %d; want ivo after 2 waits", p.host.Name, err, *slept)
			}
		})
	}
}

func TestPlaceByCPUPoolErrorsOtherThanFullAreReported(t *testing.T) {
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: 70, TotalMB: 1e5, AvailMB: 9e4}}
	})()
	noSleep(t)
	old := acquirePool
	acquirePool = func(inventory.Pool) (placement, error) { return placement{}, fmt.Errorf("no api token") }
	defer func() { acquirePool = old }()
	if _, err := placeByCPU(poolInventory(), "ik"); err == nil || !strings.Contains(err.Error(), "no api token") {
		t.Fatalf("err %v", err)
	}
}

func poolInventory() *inventory.Inventory {
	inv := twoHostInventory()
	delete(inv.Hosts, "small")
	inv.Elastic = map[string]inventory.Pool{"hz": {Name: "hz", Serves: []string{"ik"}, MaxServers: 2}}
	return inv
}

func TestWaitForExplicitHostWaitsThenHonoursChoice(t *testing.T) {
	probes := 0
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		l := 60.0
		if probes++; probes > 3 {
			l = 2
		}
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: l, TotalMB: 1e5, AvailMB: 9e4}}
	})()
	slept := noSleep(t)
	waitForExplicitHost(inventory.Host{Name: "ivo"}, 10)
	if *slept != 3 {
		t.Fatalf("slept %d, want 3", *slept)
	}

	// A host that never clears is still used once the wait runs out.
	probes = -1000
	oldMax := loadWaitMax
	loadWaitMax = -1
	defer func() { loadWaitMax = oldMax }()
	waitForExplicitHost(inventory.Host{Name: "ivo"}, 10) // returns, does not hang or error
}

func TestLoadCheckOffSkipsEverything(t *testing.T) {
	t.Setenv("ON_LOAD_CHECK", "off")
	kept, notes := shed([]fleet.Status{loaded("ivo", 32, 99, 10)}, workers(10))
	if len(kept) != 1 || len(notes) != 0 {
		t.Fatalf("kept %v notes %v", kept, notes)
	}
	defer stubProbe(t, func([]inventory.Host) []fleet.Status { t.Fatal("probed"); return nil })()
	waitForExplicitHost(inventory.Host{Name: "ivo"}, 10)
}
