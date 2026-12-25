package budget

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"
)

func pool(t *testing.T, mode string, tokens int) *Pool {
	t.Helper()
	p := NewPool(Config{Tokens: tokens, Mode: mode}, t.TempDir())
	p.Cfg.defaults()
	p.AvailMB = func() (int64, bool) { return 0, false }
	p.Poll = 10 * time.Millisecond
	p.Out = &bytes.Buffer{}
	return p
}

func TestEnforceGrantsAtMostWhatIsFree(t *testing.T) {
	p := pool(t, "enforce", 6)
	a, err := p.Acquire(Request{Want: 4, Min: 4})
	if err != nil || a.Workers != 4 {
		t.Fatalf("a = %+v, %v", a, err)
	}
	b, _ := p.Acquire(Request{Want: 4, Min: 2})
	if b.Workers != 2 {
		t.Fatalf("b should get the 2 left, got %d", b.Workers)
	}
	if free, _ := p.Status(); free != 0 {
		t.Fatalf("free = %d", free)
	}
	a.Release()
	if free, _ := p.Status(); free != 4 {
		t.Fatalf("after release free = %d", free)
	}
}

func TestEnforceWaitsForMinimumThenGoes(t *testing.T) {
	p := pool(t, "enforce", 4)
	a, _ := p.Acquire(Request{Want: 4, Min: 4})
	done := make(chan *Grant)
	go func() { g, _ := p.Acquire(Request{Want: 3, Min: 3}); done <- g }()
	select {
	case <-done:
		t.Fatal("should wait while the pool is empty")
	case <-time.After(150 * time.Millisecond):
	}
	a.Release()
	select {
	case g := <-done:
		if g.Workers != 3 || g.Waited <= 0 {
			t.Fatalf("grant %+v", g)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never granted after release")
	}
	if !strings.Contains(p.Out.(*bytes.Buffer).String(), "waiting for test workers") {
		t.Error("no waiting notice")
	}
}

func TestMaxPerRunCapsTheAsk(t *testing.T) {
	p := pool(t, "enforce", 28)
	g, _ := p.Acquire(Request{Want: 32, Min: 1})
	if g.Workers != 12 || g.Want != 12 {
		t.Fatalf("grant %+v", g)
	}
}

func TestMemoryLimitsTheGrant(t *testing.T) {
	p := pool(t, "enforce", 28)
	p.AvailMB = func() (int64, bool) { return int64((16 + 1.5*5) * 1024), true } // room for 5
	g, _ := p.Acquire(Request{Want: 12, Min: 3})
	if g.Workers != 5 {
		t.Fatalf("workers = %d, want 5", g.Workers)
	}
}

func TestLogModeNeverWaits(t *testing.T) {
	p := pool(t, "log", 2)
	a, _ := p.Acquire(Request{Want: 2})
	b, err := p.Acquire(Request{Want: 2, Min: 2, Cmd: "/bin/rails"})
	if err != nil || b.Workers != 0 {
		t.Fatalf("b = %+v, %v", b, err)
	}
	a.Release()
	last := p.Tail(1)[0]
	if !strings.Contains(last, "would_wait=yes") || !strings.Contains(last, "cmd=rails") {
		t.Fatalf("log line: %s", last)
	}
}

func TestLoadRejectsBadMode(t *testing.T) {
	if _, err := Load(writeCfg(t, "mode: sometimes\n")); err == nil {
		t.Fatal("accepted a bad mode")
	}
	c, err := Load("/nonexistent/budget.yaml")
	if err != nil || c.Tokens != 28 || c.Mode != "log" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
}

func writeCfg(t *testing.T, s string) string {
	t.Helper()
	p := t.TempDir() + "/budget.yaml"
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMinAboveThePoolDoesNotWaitForever(t *testing.T) {
	p := pool(t, "enforce", 3)
	p.Cfg.MaxPerRun = 12
	done := make(chan *Grant, 1)
	go func() { g, _ := p.Acquire(Request{Want: 10, Min: 10}); done <- g }()
	select {
	case g := <-done:
		if g.Workers != 3 {
			t.Fatalf("workers = %d", g.Workers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waited for tokens that do not exist")
	}
}
