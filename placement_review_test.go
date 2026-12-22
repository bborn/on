package main

import (
	"strings"
	"testing"

	"github.com/bborn/on/internal/fleet"
	"github.com/bborn/on/internal/inventory"
)

// Tests never ssh to write reservations.
func init() { reserve = func(inventory.Host, int) string { return "" } }

func TestSmallHostWithBigWorkerCountIsNotCrowdedWhenIdle(t *testing.T) {
	mona := loaded("mona", 4, 0.1, 8000)
	if why := crowded(mona, 8); why != "" {
		t.Fatalf("an idle 4-core host must take an 8-worker run (it uses the whole host), got %q", why)
	}
	busy := loaded("mona", 4, 2.5, 8000)
	if why := crowded(busy, 8); why == "" {
		t.Fatal("a half-busy small host should still make a whole-host run wait")
	}
	// A normal-sized run is unchanged.
	if why := crowded(loaded("ivo", 32, 25, 90000), 8); why == "" {
		t.Fatal("25+8 > 30 must still be crowded")
	}
}

func TestReservedWorkersCountAsLoad(t *testing.T) {
	h := loaded("ivo", 32, 5, 90000)
	if why := crowded(h, 10); why != "" {
		t.Fatalf("5+10 fits: %q", why)
	}
	h.Reserved = 20 // two runs placed in the last minute, not started yet
	if why := crowded(h, 10); why == "" || !strings.Contains(why, "load 25/32") {
		t.Fatalf("reserved workers must count, got %q", why)
	}
}

func TestPlacementReservesOnThePickedHost(t *testing.T) {
	var got []string
	old := reserve
	reserve = func(h inventory.Host, n int) string { got = append(got, h.Name); return "~/.cache/on/reserve/x" }
	defer func() { reserve = old }()
	defer stubProbe(t, func(hs []inventory.Host) []fleet.Status {
		return []fleet.Status{{Host: hs[0], Reachable: true, Cores: 32, Load: 1, TotalMB: 1e5, AvailMB: 9e4, OS: "Linux"}, {Host: hs[1]}}
	})()
	p, err := placeByCPU(twoHostInventory(), "ik")
	if err != nil || p.host.Name != "ivo" || p.reservation == "" || len(got) != 1 || got[0] != "ivo" {
		t.Fatalf("%v %+v %v", err, p, got)
	}
}

func TestDecideAndPlaceAgreeOnLockAndPoolFloor(t *testing.T) {
	inv := twoHostInventory()
	inv.Exec = map[string]inventory.ExecConfig{"ik": {Lock: "ik"}}
	old := lockHeld
	lockHeld = func(h inventory.Host, _ string) bool { return h.Name == "ivo" }
	defer func() { lockHeld = old }()
	sts := []fleet.Status{
		{Host: inv.Hosts["ivo"], Reachable: true, Cores: 32, Load: 1, TotalMB: 1e5, AvailMB: 9e4, OS: "Linux"},
		{Host: inv.Hosts["small"], Reachable: true, Cores: 4, Load: 0, TotalMB: 1e5, AvailMB: 9e4, OS: "Linux"},
	}
	d := decide(inv, "ik", sts)
	pick, _ := pickOf(d)
	if pick != "small" || !strings.Contains(d.Skipped["ivo"], "already running") {
		t.Fatalf("pick %q skipped %v", pick, d.Skipped)
	}
}

func TestPickOfReportsPoolOrWait(t *testing.T) {
	old := poolRoom
	defer func() { poolRoom = old }()
	d := decision{HasPool: true, Pool: inventory.Pool{Name: "cloud"}, Notes: []string{"ivo: load 40/32"}}
	poolRoom = func(inventory.Pool) string { return "" }
	if p, _ := pickOf(d); p != "pool:cloud" {
		t.Fatalf("got %q", p)
	}
	poolRoom = func(inventory.Pool) string { return "at max_servers (2)" }
	if p, note := pickOf(d); p != "wait" || !strings.Contains(note, "max_servers") {
		t.Fatalf("got %q %q", p, note)
	}
	if p, _ := pickOf(decision{Picked: true, Pick: fleet.Status{Host: inventory.Host{Name: "ivo"}}}); p != "ivo" {
		t.Fatalf("got %q", p)
	}
}
