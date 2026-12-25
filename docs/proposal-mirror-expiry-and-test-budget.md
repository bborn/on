# Proposal (not applied): mirror expiry and one test-worker budget

Evidence: ivo audit 2026-12-25, `audit/incidents.md` (thread thr_bws5hb2fs2). Nothing here has been implemented or run.

## (a) Expiry for `~/projects/.on-mirrors`

Problem: one mirror per source worktree, never removed. 148 folders idle 14+ days (256 GB) were deleted by hand on 12-25; `on cleanup` does not look at mirrors; mirrors reach 8 GB each (`tmp/storage`, node_modules).

Proposal: a `mirrors` step in `on cleanup` (own `--only mirrors`, so the nightly timer picks it up with no unit change).

1. Candidate = a directory in `<workdir>/.on-mirrors` (workdir from each local host in hosts.yaml) that is not a dot-dir.
2. Age = newest of the mirror's mtime and its stamp file `.stamps/<name>`. `rsync -a` keeps source mtimes, so the directory mtime alone says nothing; `on exec` should `touch` a per-mirror `.stamps/<name>.used` file at the start of each run (outside the synced tree, so `--delete` cannot erase it).
3. Remove when **idle > 7 days**, or **idle > 1 day and the source worktree is gone**. The source path is not recoverable from the name (basename + hash), so `on exec` records it in `.stamps/<name>.src`; a mirror with no `.src` falls back to the 7-day rule only.
4. Never remove a mirror whose lock is held (`flock -n` on its slot locks) or that is younger than the run reservation window.
5. Safety: refuse to act if the path is not a direct child of `.on-mirrors`; `--dry-run` prints name, size, idle days and reason; log total bytes freed. Remove the matching `.stamps` files with the mirror.
6. Per run, not per expiry: clear `tmp/storage` and `log` in the mirror after the command (config `exec.<project>.clean: [tmp/storage, log]`), the 4.9 GB case.
7. Optional second limit: a size cap (`mirror_max_gb`, default 150): when over, remove oldest-idle first beyond a 1-day floor.

Expected result: steady state about a week of mirrors (tens of GB) instead of 500 GB. Risk: a mirror removed under a rare long idle costs one full rsync plus `prepare` (asset precompile) on next use; acceptable.

## (b) One machine-wide test-worker budget

Problem: each tool sizes itself as if it owns the box (32 cores). Locks are per project. Agents run suites in worktrees outside any slot. Load peaked 337 (12-11), 12-14 had ~70 workers on 32 cores, about 110 OOM kills 10-08 to 12-14. `~/.zshenv` sets `TEST_WORKERS=8` for every shell, so each agent run asks for 8 regardless of what is running.

Proposal: a token pool on the host, in `/run/user/<uid>/test-budget/` (or `~/.cache/on/budget`), total **28 worker tokens** on ivo (32 cores minus 4 for the OS, bb, Postgres, puma). Memory budget alongside: a run is not granted tokens when `MemAvailable` < 16 GB + 1.5 GB per worker.

Mechanism: N token files, each a `flock` lock (the primitive `on` already uses for slots). A small helper, `on budget run -w <want> [--min <n>] -- cmd...`:
1. Takes up to `want` tokens, blocking (with a queue file for fairness, FIFO) until at least `min` are free; granted `k` tokens.
2. Exports `TEST_WORKERS=k` (and `PARALLEL_WORKERS` unset), then execs the command holding the fds so tokens release when the process tree dies, even on kill -9.
3. Prints the wait and the grant to stderr.

Who calls it:
- `on exec`: replaces the per-project `lock`/`slots` with tokens; `exec.<project>.workers: 12` becomes the *want*. Placement already knows host load; it additionally asks the budget for free tokens instead of guessing from 1-minute load.
- `bin/ci`, `bin/rails test` wrapper in each repo: `exec on budget run -w ${TEST_WORKERS:-4} -- ...` (a three-line change; `test_helper.rb` keeps reading `TEST_WORKERS`).
- CI runner containers: the runner's job-started hook runs `on budget run -w 8` around the test step; the container keeps its CPU/memory caps. The 3 runners then cannot together exceed their share.
- `~/.zshenv`: drop `TEST_WORKERS=8` (or keep as the *want* only, renamed `TEST_WORKERS_WANT`), because the grant, not the shell, should decide.
- Large local-model runs (llama-swap): take memory tokens, 1 token per 2 GB above 8 GB, so a 49 GB model blocks tests rather than swapping them.

Defaults to confirm: IK 12 tokens per run (the 12-14 cap never applied), OfferLab 5 (was 3 runs x 10), CI container 8, agent ad-hoc 4. No single run may hold more than 12.

Second layer (machine, optional): put tests and agents in a systemd slice with `MemoryMax=100G` and `ManagedOOMMemoryPressure`, so an OOM stops a test run, not the bb daemon (12 daemon oom-kill failures).

Rollout order: (1) helper + `on exec` using it, observe a week with the pool in log-only mode; (2) repo wrappers and runner hook; (3) remove `TEST_WORKERS=8` from `.zshenv`; (4) enforce. Rollback is removing the wrapper: commands run as before.

Open questions for Bruno: pool size 28 vs more headroom; whether the CI runner hook is acceptable on the shared runner; whether mirrors may use a 7-day idle limit.

---

## Part 1 note: `on exec` on ivo

Done in this branch: hosts with `local: true` run through a local shell and rsync to a local path, no ssh. Installed at `~/.local/bin/on`; ivo added to `~/.config/on/hosts.yaml` (workdir `~/projects`, repo `offerlab`). Per-project exec config (lock, env, setup) for IK and OfferLab is not set on ivo yet.
