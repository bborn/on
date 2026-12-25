package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/bborn/on/internal/budget"
)

// on budget run [-w N] [--min N] -- <command>...   take worker tokens, then run
// on budget status                                 free tokens, mode, recent runs
//
// See internal/budget. The command is exec'd, so it is the process you started
// and the tokens last exactly as long as it does.
func cmdBudget(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: on budget run [-w N] [--min N] -- <command>...  |  on budget status")
	}
	cfg, err := budget.Load(budget.ConfigPath())
	if err != nil {
		if args[0] != "run" {
			return err
		}
		// A typo in budget.yaml must not stop every test run.
		fmt.Fprintf(os.Stderr, "on budget: %v; using defaults (log mode)\n", err)
		cfg, _ = budget.Load("/nonexistent/budget.yaml")
	}
	pool := budget.NewPool(cfg, budget.StateDir())
	switch args[0] {
	case "status":
		free, err := pool.Status()
		if err != nil {
			return err
		}
		mem := "unknown"
		if mb, ok := budget.MemAvailableMB(); ok {
			mem = fmt.Sprintf("%.0f GB", float64(mb)/1024)
		}
		fmt.Printf("mode %s: %d of %d tokens free, max %d per run, memory available %s\n",
			cfg.Mode, free, cfg.Tokens, cfg.MaxPerRun, mem)
		for _, l := range pool.Tail(8) {
			fmt.Println("  " + l)
		}
		return nil
	case "run":
		return budgetRun(pool, args[1:])
	}
	return fmt.Errorf("unknown budget command %q", args[0])
}

func budgetRun(pool *budget.Pool, args []string) error {
	want, min := 0, 0
	i := 0
loop:
	for i < len(args) {
		switch args[i] {
		case "-w", "--workers", "--min":
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a number", args[i])
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 {
				return fmt.Errorf("%s needs a positive number, not %q", args[i], args[i+1])
			}
			if args[i] == "--min" {
				min = n
			} else {
				want = n
			}
			i += 2
		case "--":
			i++
			break loop
		default:
			break loop
		}
	}
	cmd := args[i:]
	if len(cmd) == 0 {
		return fmt.Errorf("no command given — try `on budget run -w 8 -- bin/rails test`")
	}
	path, err := exec.LookPath(cmd[0])
	if err != nil {
		// Same codes a shell gives: 127 not found, 126 found but not runnable.
		fmt.Fprintf(os.Stderr, "on budget: %s: %v\n", cmd[0], err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			os.Exit(127)
		}
		os.Exit(126)
	}
	env := os.Environ()

	// Already under a grant (bin/ci inside `on exec`): do not ask twice.
	if os.Getenv(budget.HeldEnv) != "" {
		return execOrExit(path, cmd, env)
	}
	if want == 0 {
		// Same default a bare run has today.
		want = 8
		if n, err := strconv.Atoi(os.Getenv("TEST_WORKERS")); err == nil && n > 0 {
			want = n
		}
	}
	g, err := pool.Acquire(budget.Request{Want: want, Min: min, Cmd: cmd[0]})
	if err != nil {
		// A broken pool must not stop tests from running.
		fmt.Fprintf(os.Stderr, "on budget: %v; running without a grant\n", err)
		return execOrExit(path, cmd, env)
	}
	if err := budget.KeepOnExec(g.Files); err != nil {
		return err
	}
	env = append(env, budget.HeldEnv+"="+strconv.Itoa(g.Workers))
	if pool.Cfg.Enforcing() {
		env = setEnv(env, "TEST_WORKERS", strconv.Itoa(g.Workers))
		// Rails lets PARALLEL_WORKERS override what the test helper asks for.
		env = unsetEnv(env, "PARALLEL_WORKERS")
		fmt.Fprintf(os.Stderr, "→ %d test workers granted (%d wanted)\n", g.Workers, g.Want)
	}
	return execOrExit(path, cmd, env)
}

func setEnv(env []string, k, v string) []string {
	return append(unsetEnv(env, k), k+"="+v)
}

func unsetEnv(env []string, k string) []string {
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, k+"=") {
			out = append(out, e)
		}
	}
	return out
}

// execOrExit replaces this process; if it cannot, it exits 126 like a shell.
func execOrExit(path string, argv, env []string) error {
	err := syscall.Exec(path, argv, env)
	fmt.Fprintf(os.Stderr, "on budget: %s: %v\n", argv[0], err)
	os.Exit(126)
	return err
}
