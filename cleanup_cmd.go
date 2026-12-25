package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"path/filepath"

	"github.com/bborn/on/internal/cleanup"
	"github.com/bborn/on/internal/mirror"
)

// on cleanup — nightly housekeeping on a test host; see internal/cleanup.
func cmdCleanup(args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	var o cleanup.Options
	only := fs.String("only", "", "comma list of steps: db, worktrees, log, mirrors (default all)")
	age := fs.Duration("db-age", 48*time.Hour, "drop test databases older than this")
	logMB := fs.Int64("log-max-mb", 100, "truncate the pg-test server.log above this size")
	fs.BoolVar(&o.DryRun, "dry-run", false, "say what would be removed, remove nothing")
	fs.StringVar(&o.PGHost, "pg-host", "/tmp", "Postgres socket directory")
	fs.StringVar(&o.PGPort, "pg-port", "5433", "Postgres port")
	fs.StringVar(&o.PGData, "pg-data", "", "Postgres data directory (default ~/pg-test)")
	fs.IntVar(&o.IdleDays, "idle-days", 14, "remove worktrees of threads idle this many days")
	fs.StringVar(&o.BB, "bb", "bb", "the bb binary")
	fs.DurationVar(&o.MirrorIdle, "mirror-idle", cleanup.DefaultIdle, "remove `on exec` mirrors idle longer than this")
	fs.DurationVar(&o.MirrorGone, "mirror-gone", cleanup.DefaultGone, "remove mirrors whose source worktree is gone after this idle time")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.MirrorRoots = mirrorRoots()
	o.DBAge, o.LogMaxBytes = *age, *logMB<<20
	if *only != "" {
		o.Only = map[string]bool{}
		for _, s := range strings.Split(*only, ",") {
			s = strings.TrimSpace(s)
			if s != "db" && s != "worktrees" && s != "log" && s != "mirrors" {
				return fmt.Errorf("unknown step %q (db, worktrees, log, mirrors)", s)
			}
			o.Only[s] = true
		}
	}
	return cleanup.All(o)
}

// mirrorRoots are the mirror directories of this machine: the workdir of every
// local host in the inventory. Cleanup only ever touches this machine, so hosts
// reached over ssh are not listed.
func mirrorRoots() []string {
	inv, err := load()
	if err != nil {
		return nil
	}
	var roots []string
	seen := map[string]bool{}
	for _, h := range inv.Hosts {
		if !h.Local {
			continue
		}
		r := filepath.Join(mirror.ExpandHome(h.Workdir), mirror.MirrorRoot)
		if !seen[r] {
			seen[r] = true
			roots = append(roots, r)
		}
	}
	return roots
}
