package main

import (
	"strings"
	"testing"
	"time"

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

func TestPickHostLoadWaitsThenRunsWhenLoadDrops(t *testing.T) {
	fleetLoad := []float64{60, 45, 4}
	probes := 0
	restore := stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		l := fleetLoad[min(probes, len(fleetLoad)-1)]
		probes++
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: l, TotalMB: 1e5, AvailMB: 9e4}}
	})
	defer restore()
	slept := 0
	oldSleep := sleepFor
	sleepFor = func(time.Duration) { slept++ }
	defer func() { sleepFor = oldSleep }()

	inv := twoHostInventory()
	h, err := pickHostLoad(inv, "ik", workers(10))
	if err != nil || h.Name != "ivo" {
		t.Fatalf("got %v %v", h.Name, err)
	}
	if slept != 2 {
		t.Errorf("slept %d times, want 2 (load 60, then 45, then 4)", slept)
	}
}

func TestPickHostLoadPrefersAnotherHostOverWaiting(t *testing.T) {
	restore := stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		return []fleet.Status{
			{Host: hs[0], Reachable: true, Cores: 32, Load: 70, TotalMB: 1e5, AvailMB: 9e4},
			{Host: hs[1], Reachable: true, Cores: 8, Load: 0, TotalMB: 1e5, AvailMB: 9e4},
		}
	})
	defer restore()
	oldSleep := sleepFor
	sleepFor = func(time.Duration) { t.Fatal("should not wait when another host fits") }
	defer func() { sleepFor = oldSleep }()
	h, err := pickHostLoad(twoHostInventory(), "ik", workers(2))
	if err != nil || h.Name != "small" {
		t.Fatalf("got %q %v, want small", h.Name, err)
	}
}
