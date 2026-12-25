# Test-worker budget and mirror expiry

Decided 2026-12-25 (see `proposal-mirror-expiry-and-test-budget.md`).

## Mirror expiry: `on cleanup` step `mirrors`

- Roots: `<workdir>/.on-mirrors` of every `local: true` host in hosts.yaml.
- `on exec` touches `.stamps/<mirror>.used` and writes the source path to `.stamps/<mirror>.src` at the start of every run (outside the synced tree, so `--delete` cannot erase them).
- Removed when idle more than 7 days (`--mirror-idle`), or more than 1 day (`--mirror-gone`) when the source worktree no longer exists. Idle = newest of the directory mtime, the prepare stamp and `.used`.
- Never removed: dot directories, symlinks, anything outside a directory named `.on-mirrors`, any mirror a process has as its working directory.
- Mirrors made before this change have no `.used`/`.src`, so only the 7-day rule applies to them, measured from the directory mtime.
- `on cleanup --only mirrors --dry-run` lists what would go. The nightly timer runs every step, so installing this binary turns the step on.
- Not built: the per-run `clean:` option for `tmp/storage`/`log` and a size cap (both were optional in the proposal).

## Test-worker budget: `on budget`

- Pool of 28 tokens (`tokens`), at most 12 per run (`max_per_run`), in `~/.cache/on/budget/`. Config: `~/.config/on/budget.yaml` (all optional).
- `on budget run [-w N] [--min N] -- cmd`: takes tokens, then `exec`s `cmd` holding them. Default want is `$TEST_WORKERS`, else 8; default min is half of want.
- `mode: log` (default): takes whatever is free, never waits, leaves `TEST_WORKERS` alone, and logs `would_wait=yes` when enforcement would have queued the run. `mode: enforce`: waits (one waiter collects at a time, so big requests are not starved) until `min` tokens are free and memory allows (16 GB + 1.5 GB per worker), then sets `TEST_WORKERS` to the grant and unsets `PARALLEL_WORKERS`.
- Nested calls (bin/ci inside `on exec`) pass through via `ON_BUDGET_HELD`.
- `on budget status` shows free tokens, mode and the last runs.
- `on exec` on a `local: true` host wraps the command in `on budget run -w <TEST_WORKERS>`, inside the project lock. Hosts reached over ssh are not wrapped.
- Limit: a daemon that inherits the descriptors (spring, a leftover chromedriver) keeps its tokens after the suite ends. `on budget status` showing fewer free tokens with nothing running means that.

## Needs a change in the OfferLab and InfluenceKit repos (not done here)

`bin/ci` and `bin/rails test` are repo files. Each needs a draft PR with the same few lines at the top, so a run outside `on exec` also takes tokens:

```sh
# bin/ci and bin/rails-test wrapper: take workers from the machine-wide pool when `on` is installed
if [ -z "${ON_BUDGET_HELD:-}" ] && command -v on >/dev/null 2>&1; then
  exec on budget run -w "${TEST_WORKERS:-4}" -- "$0" "$@"
fi
```

`test_helper.rb` already reads `TEST_WORKERS`, so it needs no change. Roll out only after `mode: enforce` has run for a week.

Also yours to decide (machine config, not repo): `~/.zshenv` sets `TEST_WORKERS=8` for every shell; under enforcement the grant overrides it for runs through `on budget`, so it can stay until then.
