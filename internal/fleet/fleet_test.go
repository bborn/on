package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseProbeLinuxAndMac(t *testing.T) {
	var st Status
	parseProbe(&st, "32\t128000\t90000\t4.5\tLinux\t0")
	if st.Cores != 32 || st.Load != 4.5 || st.OS != "Linux" || st.Pressure != 0 || st.FreeCores() != 27.5 {
		t.Fatalf("%+v", st)
	}
	st = Status{}
	parseProbe(&st, "10\t24576\t9000\t3.1\tDarwin\t2")
	if st.OS != "Darwin" || st.Pressure != 2 || st.AvailMB != 9000 {
		t.Fatalf("%+v", st)
	}
	st = Status{}
	parseProbe(&st, "8\t100\t50\t0.5") // an older four-field probe still parses
	if st.Cores != 8 || st.OS != "" {
		t.Fatalf("%+v", st)
	}
}

func TestFreeCoresPrefersSmallIdleOverBigBusy(t *testing.T) {
	big, small := Status{Cores: 32, Load: 30}, Status{Cores: 4, Load: 0}
	if big.FreeCores() >= small.FreeCores() {
		t.Fatalf("big %v small %v", big.FreeCores(), small.FreeCores())
	}
	if (Status{Cores: 4, Load: 9}).FreeCores() != 0 {
		t.Fatal("free cores must not go negative")
	}
}

func TestProbeScriptRunsHere(t *testing.T) {
	out, err := exec.Command("sh", "-c", probeScript).Output()
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	parseProbe(&st, strings.TrimSpace(string(out)))
	if st.Cores < 1 || st.TotalMB < 1 || st.OS == "" {
		t.Fatalf("probe read %q -> %+v", out, st)
	}
}

// The macOS branch cannot run here; check its awk against real vm_stat output.
func TestMacVMStatAwk(t *testing.T) {
	const vm = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               10000.
Pages active:                            200000.
Pages inactive:                           30000.
Pages speculative:                         5000.
`
	awk := `/page size of/{ps=$8} /^Pages (free|inactive|speculative):/{n+=$3} END{printf "%d", n*ps/1048576}`
	cmd := exec.Command("awk", awk)
	cmd.Stdin = strings.NewReader(vm)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "703" { // 45000 pages * 16 KiB
		t.Fatalf("got %q err %v", out, err)
	}
}

func TestProbeCountsOnlyFreshReservations(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".cache", "on", "reserve")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "a"), []byte("8\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "b"), []byte("4\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "junk"), []byte("x; rm -rf\n"), 0o644)
	stale := filepath.Join(dir, "old")
	os.WriteFile(stale, []byte("30\n"), 0o644)
	past := time.Now().Add(-5 * time.Minute)
	os.Chtimes(stale, past, past)
	cmd := exec.Command("sh", "-c", probeScript)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	parseProbe(&st, strings.TrimSpace(string(out)))
	if st.Reserved != 12 {
		t.Fatalf("reserved %d, want 12 (8+4; the junk and the 5-minute-old file do not count)", st.Reserved)
	}
}
