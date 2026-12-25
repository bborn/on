// Command on runs work on a remote host and hands you the terminal.
//
//	on builder claude            start or reattach an agent session there
//	on ls                          fleet health
//	on ps                          live sessions across the fleet
//
// Work runs on the remote host's CPU and RAM, in its checkouts, with its
// credentials. Nothing here moves secrets: a host's credentials are provisioned
// out of band and stay there.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/bborn/on/internal/fleet"
	"github.com/bborn/on/internal/inventory"
	"github.com/bborn/on/internal/mirror"
	"github.com/bborn/on/internal/remote"
	"github.com/bborn/on/internal/session"
)

const usage = `on — run work on another machine, interactively.

usage:
  on [flags] <host> <command>...   run <command> on <host> in a tmux session, and attach
  on exec [--repo <p>] <command>   sync this directory to a host and run there
  on exec <pool> <command>         the same, on a server from an elastic pool
  on exec --include <command>      also sync the project's include files (e.g. for a dev server)
  on budget run [-w N] -- <cmd>    take test-worker tokens from the machine-wide pool, then run
  on budget status                 free tokens, mode (log|enforce), recent runs
  on forward <host|pool> <port>    reach a remote port (e.g. a dev server) on localhost
  on ls                            list hosts with load and free memory
  on ps                            list live sessions across the fleet
  on attach <host> [name]          reattach to a session
  on kill <host> <name>            end a session
  on init                          write a starter inventory

elastic pools (on-demand servers booted from a snapshot, deleted when idle):
  on pools [--json]                servers, prices and today's spend per pool
  on up <pool>                     start a server now
  on down <server>... | --pool <p> delete servers now
  on reap [--dry-run]              delete idle/over-age/over-budget servers (cron)
  on place [--repo p] [--json]     free CPU/memory per host, and where on exec would run now
  on cleanup [--dry-run]           nightly: stale test databases, finished worktrees, pg log (ivo)
  on offers <pool>                 what the pool would boot, cheapest first
  on image build <pool> <provider> build the pool's image on that provider (its build: script)

flags (before or just after <host>):
  -C <dir>      remote working directory
  -r, --repo    project name; resolves to its checkout on the host
  -n <name>     session name (default: derived from the command)
  -d            create the session but do not attach
  --new         always start a new session instead of reattaching

examples:
  on builder claude
  on --repo myapp claude              pick a host serving myapp, cd into it
  on builder --repo myapp claude      that project, on that host
  on -d testbox bin/rails test

Re-running the same command reattaches to the existing session rather than
starting a second one. Sessions survive disconnection; reattach from anywhere.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "on: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return nil
	}

	switch args[0] {
	case "init":
		return cmdInit()
	case "ls", "hosts":
		return cmdLs()
	case "ps":
		return cmdPs()
	case "attach":
		return cmdAttach(args[1:])
	case "kill":
		return cmdKill(args[1:])
	case "exec":
		return cmdExec(args[1:])
	case "pools":
		return cmdPools(args[1:])
	case "up":
		return cmdUp(args[1:])
	case "down":
		return cmdDown(args[1:])
	case "offers":
		return cmdOffers(args[1:])
	case "image":
		return cmdImage(args[1:])
	case "reap":
		return cmdReap(args[1:])
	case "cleanup":
		return cmdCleanup(args[1:])
	case "place":
		return cmdPlace(args[1:])
	case "budget":
		return cmdBudget(args[1:])
	case "forward":
		return cmdForward(args[1:])
	case "completion":
		return cmdCompletion(args[1:])

	// Hidden helpers for shell completion. These read the inventory locally and
	// never probe the network, because a completion that pauses to open ssh
	// connections is worse than no completion at all.
	case "_hosts":
		return cmdListHostNames()
	case "_sessions":
		return cmdListSessionNames(args[1:])
	}
	return cmdRun(args)
}

// opts are the flags accepted before the host name. Flags must precede the host
// so that everything after it passes through to the remote command untouched —
// `on devbox claude --resume` must send --resume to claude, not to on.
type opts struct {
	dir     string
	repo    string
	name    string
	detach  bool
	fresh   bool
	include bool
}

// parseFlags consumes leading flags and returns the remainder.
//
// It is called twice: once before the host, and once again just after it, so
// both `on -r myapp builder claude` and `on builder -r myapp claude` work. The
// second call stops at the first non-flag, which is where the remote command
// begins — everything from there passes through untouched, so
// `on builder claude --resume` sends --resume to claude.
//
// A literal "--" ends flag parsing, for the rare remote command that itself
// starts with something flag-shaped.
func parseFlags(args []string) (opts, []string, error) {
	var o opts
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if args[i] == "--" {
			i++
			break
		}
		switch args[i] {
		case "-C":
			if i+1 >= len(args) {
				return o, nil, fmt.Errorf("-C needs a directory")
			}
			o.dir = args[i+1]
			i += 2
		case "-n":
			if i+1 >= len(args) {
				return o, nil, fmt.Errorf("-n needs a name")
			}
			o.name = args[i+1]
			i += 2
		case "--repo", "-r":
			if i+1 >= len(args) {
				return o, nil, fmt.Errorf("--repo needs a project name")
			}
			o.repo = args[i+1]
			i += 2
		case "-d":
			o.detach = true
			i++
		case "--new":
			o.fresh = true
			i++
		case "--include", "-i":
			o.include = true
			i++
		default:
			return o, nil, fmt.Errorf("unknown flag %q (flags go before or just after the host)", args[i])
		}
	}
	return o, args[i:], nil
}

func cmdRun(args []string) error {
	o, rest, err := parseFlags(args)
	if err != nil {
		return err
	}
	inv, err := load()
	if err != nil {
		return err
	}

	// With --repo the host becomes optional, so the first argument counts as a
	// host only when it actually names one. Otherwise it belongs to the command:
	// `on --repo myapp claude` must not read "claude" as a host.
	var host inventory.Host
	cmd := rest
	if len(rest) > 0 {
		if h, ok := inv.Hosts[rest[0]]; ok {
			host, cmd = h, rest[1:]

			// Flags may also follow the host, so `on builder --repo myapp claude`
			// works as documented. Merge them over what came before.
			after, remainder, ferr := parseFlags(cmd)
			if ferr != nil {
				return ferr
			}
			o, cmd = merge(o, after), remainder
		}
	}
	if host.Name == "" {
		if o.repo == "" {
			if len(rest) == 0 {
				return fmt.Errorf("no host given\n\n%s", usage)
			}
			_, err := inv.Lookup(rest[0])
			return err
		}
		if host, err = pickHostFor(inv, o.repo); err != nil {
			return err
		}
	}
	if len(cmd) == 0 {
		return fmt.Errorf("no command given — try `on %s claude`", host.Name)
	}

	dir, cloneURL, err := resolveDir(inv, host, o)
	if err != nil {
		return err
	}

	name := o.name
	if name == "" {
		// The project is part of the name, or `on --repo a claude` and
		// `on --repo b claude` would share one session and silently reattach to
		// each other's work.
		name = session.NameFor(o.repo, cmd)
	}
	if o.fresh {
		name = uniqueName(host, name)
	}

	prep := session.EnsureRepoScript(dir, cloneURL)

	if o.detach {
		script := joinScripts(prep, session.CreateScript(name, dir, cmd), session.StatusScript(name, host.Name))
		if out, err := runCapture(host, script); err != nil {
			return fmt.Errorf("%s: %s", host.Name, err)
		} else if s := strings.TrimSpace(out); s != "" {
			fmt.Println(s)
		}
		fmt.Printf("%s started on %s (%s) — attach with `on attach %s %s`\n",
			name, host.Name, dir, host.Name, name)
		return nil
	}

	// Say where this is going before handing over the terminal. tmux clears the
	// screen on attach, so this scrolls away — the status bar is what persists —
	// but it is what the user sees if the session fails to start at all.
	fmt.Fprintf(os.Stderr, "→ %s  %s\n", host.Name, dir)

	return attachTo(host, joinScripts(prep,
		session.CreateScript(name, dir, cmd),
		session.StatusScript(name, host.Name),
		session.AttachScript(name)))
}

func joinScripts(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}

// resolveDir decides where the session runs, and whether a clone is needed
// first. An explicit -C always wins over --repo.
func resolveDir(inv *inventory.Inventory, host inventory.Host, o opts) (dir, cloneURL string, err error) {
	if o.dir != "" {
		return o.dir, "", nil
	}
	if o.repo == "" {
		return host.Workdir, "", nil
	}
	if p := host.RepoPath(o.repo); p != "" {
		return p, "", nil
	}

	// The host has no checkout. Cloning on demand is what keeps placement
	// transparent — a host that has never seen the project behaves like one that
	// has — but it needs a URL to clone from.
	url := inv.CloneURL(o.repo)
	if url == "" {
		return "", "", fmt.Errorf(
			"%s has no checkout of %q, and no clone URL is configured for it\n"+
				"add it under the host's `repos:` or as a top-level `repos:` entry",
			host.Name, o.repo)
	}
	return strings.TrimRight(host.Workdir, "/") + "/" + o.repo, url, nil
}

// pickHostFor chooses among the hosts that serve a project, preferring the one
// with the most memory available — the whole point being to land work where
// there is room for it.
func pickHostFor(inv *inventory.Inventory, repo string) (inventory.Host, error) {
	candidates := inv.HostsFor(repo)
	if len(candidates) == 0 {
		if inv.CloneURL(repo) != "" {
			return inventory.Host{}, fmt.Errorf(
				"no host has %q yet — name one to clone it there, e.g. `on <host> --repo %s claude`",
				repo, repo)
		}
		return inventory.Host{}, fmt.Errorf("unknown project %q — inventory knows: %s",
			repo, strings.Join(inv.ProjectNames(), ", "))
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}

	sts := fleet.Probe(candidates, false)
	if h, _, ok := chooseHost(sts, 0, lockBusy(inv.ExecFor(repo))); ok {
		return h, nil
	}
	// Every reachable host is busy: queue on the first in priority order, where
	// the project's lock serialises the run behind the one already going.
	if h, _, ok := chooseHost(sts, 0, nil); ok {
		return h, nil
	}
	return inventory.Host{}, fmt.Errorf("no reachable host serves %q", repo)
}

func cmdAttach(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: on attach <host> [session]")
	}
	host, err := lookup(args[0])
	if err != nil {
		return err
	}

	name := ""
	if len(args) > 1 {
		name = args[1]
	} else {
		// With no name, attach when the choice is unambiguous rather than making
		// the user run `on ps` first.
		sessions := onSessions(host)
		switch len(sessions) {
		case 0:
			return fmt.Errorf("no sessions on %s", host.Name)
		case 1:
			name = sessions[0].Name
		default:
			var names []string
			for _, s := range sessions {
				names = append(names, s.Name)
			}
			return fmt.Errorf("%s has several sessions — name one: %s",
				host.Name, strings.Join(names, ", "))
		}
	}
	return attachTo(host, session.AttachScript(name))
}

func cmdKill(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: on kill <host> <session>")
	}
	host, err := lookup(args[0])
	if err != nil {
		return err
	}
	if _, err := runCapture(host, session.KillScript(args[1])); err != nil {
		return fmt.Errorf("%s: %s", host.Name, err)
	}
	fmt.Printf("killed %s on %s\n", args[1], host.Name)
	return nil
}

func cmdLs() error {
	inv, err := load()
	if err != nil {
		return err
	}
	statuses := fleet.Probe(allHosts(inv), false)

	fmt.Printf("%-14s %-18s %6s %8s %8s %7s\n", "HOST", "SSH", "CORES", "AVAIL", "TOTAL", "LOAD")
	for _, s := range statuses {
		if !s.Reachable {
			fmt.Printf("%-14s %-18s %6s %8s %8s %7s  %s\n",
				s.Host.Name, s.Host.SSH, "-", "-", "-", "-", s.Err)
			continue
		}
		fmt.Printf("%-14s %-18s %6d %7dM %7dM %7.2f  %d%% free\n",
			s.Host.Name, s.Host.SSH, s.Cores, s.AvailMB, s.TotalMB, s.Load, s.AvailPct())
	}
	return nil
}

func cmdPs() error {
	inv, err := load()
	if err != nil {
		return err
	}
	statuses := fleet.Probe(allHosts(inv), true)

	any := false
	for _, s := range statuses {
		if !s.Reachable {
			fmt.Printf("%-14s unreachable: %s\n", s.Host.Name, s.Err)
			continue
		}
		for _, sess := range s.Sessions {
			state := "detached"
			if sess.Attached {
				state = "attached"
			}
			fmt.Printf("%-14s %-24s %s  %s windows\n", s.Host.Name, sess.Name, state, sess.Windows)
			any = true
		}
	}
	if !any {
		fmt.Println("no sessions")
	}
	return nil
}

func cmdInit() error {
	path := inventory.DefaultPath()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(inventory.Template), 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s — add your hosts, then run `on ls`\n", path)
	return nil
}

// attachTo replaces this process with ssh so the terminal is handed straight to
// tmux. Proxying the streams instead would mean forwarding resize events and
// signals by hand, and getting that subtly wrong in ways that only show up in
// full-screen programs.
func attachTo(h inventory.Host, script string) error {
	argv := remote.Command(h.SSH, remote.Options{TTY: true}, []string{"sh", "-c", script})
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, os.Environ())
}

func runCapture(h inventory.Host, script string) (string, error) {
	argv := remote.Command(h.SSH, remote.Options{BatchMode: true}, []string{"sh", "-c", script})
	cmd := exec.Command(argv[0], argv[1:]...)
	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		// Never let a connection failure look like the command having failed:
		// the two need opposite responses from the user.
		if remote.IsConnectionFailure(code, stderr.String()) {
			return "", fmt.Errorf("cannot reach host (%s)", strings.TrimSpace(stderr.String()))
		}
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return "", fmt.Errorf("%s", s)
		}
		return "", err
	}
	return string(out), nil
}

// uniqueName finds a free name by suffixing, so --new never collides.
func uniqueName(h inventory.Host, base string) string {
	taken := map[string]bool{}
	for _, s := range onSessions(h) {
		taken[s.Name] = true
	}
	if !taken[base] {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !taken[candidate] {
			return candidate
		}
	}
}

func onSessions(h inventory.Host) []session.Info {
	out, err := runCapture(h, session.ListScript())
	if err != nil {
		return nil
	}
	var on []session.Info
	for _, s := range session.ParseList(out) {
		if s.IsOn() {
			on = append(on, s)
		}
	}
	return on
}

func load() (*inventory.Inventory, error) {
	return inventory.Load(inventory.DefaultPath())
}

func lookup(name string) (inventory.Host, error) {
	inv, err := load()
	if err != nil {
		return inventory.Host{}, err
	}
	return inv.Lookup(name)
}

func allHosts(inv *inventory.Inventory) []inventory.Host {
	var hosts []inventory.Host
	for _, n := range inv.Names() {
		hosts = append(hosts, inv.Hosts[n])
	}
	return hosts
}

func cmdListHostNames() error {
	inv, err := load()
	if err != nil {
		return err
	}
	for _, n := range inv.Names() {
		fmt.Println(n)
	}
	return nil
}

func cmdListSessionNames(args []string) error {
	if len(args) == 0 {
		return nil
	}
	host, err := lookup(args[0])
	if err != nil {
		return err
	}
	for _, s := range onSessions(host) {
		fmt.Println(s.Name)
	}
	return nil
}

func cmdCompletion(args []string) error {
	shell := ""
	if len(args) > 0 {
		shell = args[0]
	}
	switch shell {
	case "zsh":
		fmt.Print(zshCompletion)
	case "bash":
		fmt.Print(bashCompletion)
	default:
		return fmt.Errorf("usage: on completion <zsh|bash>\n\nzsh:  on completion zsh  > \"${fpath[1]}/_on\"\nbash: on completion bash > /usr/local/etc/bash_completion.d/on")
	}
	return nil
}

// Host names are completed from the local inventory only. Session names require
// a round trip, so they are offered solely for `attach` and `kill`, where the
// user has already committed to a specific host and a brief pause is expected.
const zshCompletion = `#compdef on

_on() {
  local -a subcmds
  subcmds=(
    'ls:list hosts with load and free memory'
    'ps:list live sessions across the fleet'
    'attach:reattach to a session'
    'kill:end a session'
    'exec:sync this directory to a host and run a command there'
    'init:write a starter inventory'
    'completion:output a shell completion script'
  )

  local -a hosts
  hosts=(${(f)"$(_call_program on-hosts on _hosts 2>/dev/null)"})

  # Flags must precede the host, so offer them only before one is chosen.
  local -a flags
  flags=(
    '-C[remote working directory]:directory:_files -/'
    '-n[session name]:name:'
    '-d[create but do not attach]'
    '--new[always start a new session]'
  )

  case $words[2] in
    attach|kill)
      if (( CURRENT == 3 )); then
        _describe 'host' hosts
      elif (( CURRENT == 4 )); then
        local -a sessions
        sessions=(${(f)"$(_call_program on-sessions on _sessions $words[3] 2>/dev/null)"})
        _describe 'session' sessions
      fi
      return
      ;;
    completion)
      (( CURRENT == 3 )) && _values 'shell' zsh bash
      return
      ;;
    exec)
      return
      ;;
    ls|ps|init)
      return
      ;;
  esac

  # Find the host argument, skipping any flags and their values.
  local -i i=2 hostpos=0
  while (( i < CURRENT )); do
    case $words[i] in
      -C|-n) (( i += 2 )) ;;
      -d|--new) (( i += 1 )) ;;
      -*) (( i += 1 )) ;;
      *) hostpos=$i; break ;;
    esac
  done

  if (( hostpos == 0 )); then
    _arguments -S $flags '*:host:->host' && return
    _describe 'host' hosts
    _describe 'command' subcmds
    return
  fi

  # Past the host, everything belongs to the remote command. Local command names
  # are an imperfect but useful proxy: the fleet largely runs the same tools.
  if (( CURRENT == hostpos + 1 )); then
    _command_names -e
  else
    _default
  fi
}

_on "$@"
`

const bashCompletion = `# bash completion for on
_on_complete() {
  local cur prev
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"

  if [ "$COMP_CWORD" -eq 1 ]; then
    COMPREPLY=($(compgen -W "ls ps attach kill init completion $(on _hosts 2>/dev/null)" -- "$cur"))
    return
  fi

  case "${COMP_WORDS[1]}" in
    attach|kill)
      if [ "$COMP_CWORD" -eq 2 ]; then
        COMPREPLY=($(compgen -W "$(on _hosts 2>/dev/null)" -- "$cur"))
      elif [ "$COMP_CWORD" -eq 3 ]; then
        COMPREPLY=($(compgen -W "$(on _sessions "${COMP_WORDS[2]}" 2>/dev/null)" -- "$cur"))
      fi
      return
      ;;
    completion)
      COMPREPLY=($(compgen -W "zsh bash" -- "$cur"))
      return
      ;;
  esac

  case "$prev" in
    -C) COMPREPLY=($(compgen -d -- "$cur")); return ;;
    -n) return ;;
  esac

  COMPREPLY=($(compgen -c -- "$cur"))
}
complete -F _on_complete on
`

// merge overlays flags parsed after the host onto those parsed before it. A flag
// given in either position wins over the zero value; giving it twice is harmless
// and the later one applies.
func merge(before, after opts) opts {
	if after.dir != "" {
		before.dir = after.dir
	}
	if after.repo != "" {
		before.repo = after.repo
	}
	if after.name != "" {
		before.name = after.name
	}
	if after.detach {
		before.detach = true
	}
	if after.fresh {
		before.fresh = true
	}
	if after.include {
		before.include = true
	}
	return before
}

// cmdExec syncs the current tree to a host and runs a command against it.
//
// This is the case where the work is uncommitted: an agent has just edited files
// and wants the tests run somewhere with spare CPU. Committing first is not an
// option, so the tree is mirrored at the moment of invocation.
func cmdExec(args []string) error {
	o, rest, err := parseFlags(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("usage: on exec [--repo <project>] <command>...")
	}

	inv, err := load()
	if err != nil {
		return err
	}

	local, err := os.Getwd()
	if err != nil {
		return err
	}

	// An explicit host wins; otherwise infer the project from the checkout we are
	// standing in, so `on exec bin/rails test` needs no arguments at all.
	var host inventory.Host
	done := func() {}
	var reservation string
	cmd := rest
	explicit := false
	if h, ok := inv.Hosts[rest[0]]; ok {
		explicit = true
		host, cmd = h, rest[1:]
		after, remainder, ferr := parseFlags(cmd)
		if ferr != nil {
			return ferr
		}
		o, cmd = merge(o, after), remainder
	} else if pool, ok := inv.Elastic[rest[0]]; ok {
		p, err := acquire(pool, false)
		if err != nil {
			return err
		}
		host, done, cmd = p.host, p.done, rest[1:]
		after, remainder, ferr := parseFlags(cmd)
		if ferr != nil {
			return ferr
		}
		o, cmd = merge(o, after), remainder
	}
	if len(cmd) == 0 {
		return fmt.Errorf("no command given — try `on exec bin/rails test`")
	}

	repo := o.repo
	if repo == "" {
		repo = detectProject(inv, local)
	}
	if host.Name == "" {
		if repo == "" {
			return fmt.Errorf("could not tell which project %s belongs to — pass --repo or a host", local)
		}
		p, err := placeForExec(inv, repo)
		if err != nil {
			return err
		}
		host, done, reservation = p.host, p.done, p.reservation
	}

	if explicit {
		reservation = waitForExplicitHost(host, execWorkers(inv, repo)(host))
	}

	remotePath := mirror.Path(host.Workdir, local)
	cfg := inv.ExecFor(repo)

	fmt.Fprintf(os.Stderr, "→ %s  syncing %s\n", host.Name, filepath.Base(local))

	if host.Local {
		// Held until this process exits: `on cleanup` will not remove the
		// mirror while it is.
		if _, err := mirror.Hold(host.Workdir, local); err != nil {
			fmt.Fprintf(os.Stderr, "on: cannot lock the mirror (%v); continuing\n", err)
		}
		if err := os.MkdirAll(mirror.ExpandHome(remotePath), 0o755); err != nil {
			return err
		}
	}
	sync := mirror.RsyncArgs(host.SSH, local, remotePath,
		mirror.Options{Delete: true, Progress: true, Extra: cfg.Exclude})
	rs := exec.Command(sync[0], sync[1:]...)
	rs.Stdout, rs.Stderr = os.Stderr, os.Stderr
	if err := rs.Run(); err != nil {
		return fmt.Errorf("sync to %s failed: %w", host.Name, err)
	}
	// Include files are for runs that need the app's local config, such as a dev
	// server. Other runs remove them first, so a test run in the same mirror
	// never inherits keys CI would not have.
	var remove []string
	if o.include {
		if err := syncIncludes(host, local, remotePath, cfg.Include); err != nil {
			return err
		}
	} else {
		remove = cfg.Include
	}

	if host.Local {
		// One machine-wide pool of test workers (see `on budget`). Inside the
		// lock, so a run queued on its project's lock holds no tokens.
		if exe, err := os.Executable(); err == nil {
			cmd = append([]string{exe, "budget", "run", "-w", strconv.Itoa(execWorkers(inv, repo)(host)), "--"}, cmd...)
		}
	}

	run := mirror.Run{
		Release:       reservation,
		Path:          remotePath,
		Used:          mirror.UsedPath(host.Workdir, local),
		Src:           mirror.SrcPath(host.Workdir, local),
		Source:        sourceFor(host, local),
		Env:           host.ExecEnv(repo, cfg.Env),
		Setup:         cfg.Setup,
		Prepare:       cfg.Prepare,
		PrepareInputs: cfg.PrepareInputs,
		Remove:        remove,
		Cmd:           cmd,
	}
	if cfg.Prepare != "" {
		run.Stamp = mirror.StampPath(host.Workdir, local)
	}
	if cfg.Lock != "" {
		run.Lock = mirror.LockPath(host.Workdir, cfg.Lock)
		run.Slots, run.SlotEnv = cfg.Slots, cfg.SlotEnv
	}

	script := mirror.RunScript(run)
	argv := remote.Command(host.SSH, remote.Options{TTY: isTerminal()}, []string{"sh", "-c", script})

	ssh := exec.Command(argv[0], argv[1:]...)
	ssh.Stdin, ssh.Stdout, ssh.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = ssh.Run()
	done()
	if err != nil {
		// Propagate the remote exit code, so a failing test suite fails the
		// caller exactly as a local run would.
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		return err
	}
	return nil
}

// detectProject matches the checkout's git remote against the inventory, so the
// project need not be named when standing inside it.
func detectProject(inv *inventory.Inventory, dir string) string {
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	origin := normalizeGitURL(strings.TrimSpace(string(out)))
	if origin == "" {
		return ""
	}
	for name, url := range inv.Repos {
		if normalizeGitURL(url) == origin {
			return name
		}
	}
	return ""
}

// normalizeGitURL reduces the forms of a git remote to "host/owner/repo", so
// that ssh and https remotes for the same repository compare equal.
func normalizeGitURL(u string) string {
	u = strings.TrimSuffix(strings.TrimSpace(u), ".git")
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	u = strings.TrimPrefix(u, "ssh://")
	if i := strings.Index(u, "@"); i >= 0 {
		u = u[i+1:]
	}
	u = strings.Replace(u, ":", "/", 1)
	return strings.ToLower(strings.Trim(u, "/"))
}

func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// syncIncludes puts the project's include files (gitignored config the app needs)
// into the mirror, after the main sync has skipped them.
func syncIncludes(host inventory.Host, local, remotePath string, includes []string) error {
	if len(includes) == 0 {
		return nil
	}
	dir, staged, missing, err := mirror.StageIncludes(local, mirror.MainCheckout(local), includes)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "  include not found here or in the main checkout: %s\n", strings.Join(missing, ", "))
	}
	if len(staged) == 0 {
		return nil
	}
	args := mirror.IncludeRsyncArgs(host.SSH, dir, remotePath)
	rs := exec.Command(args[0], args[1:]...)
	rs.Stdout, rs.Stderr = os.Stderr, os.Stderr
	if err := rs.Run(); err != nil {
		return fmt.Errorf("syncing include files to %s failed: %w", host.Name, err)
	}
	return nil
}

// sourceFor is the source path to record beside a mirror, only when this
// machine is where the source lives: `on cleanup` stats it, and a laptop path
// recorded on a server would always look gone.
func sourceFor(host inventory.Host, local string) string {
	if host.Local {
		return local
	}
	return ""
}
