#!/bin/sh
# Install the nightly `on cleanup` timer as a systemd user unit. Run on the host
# (ivo) as the user that owns ~/pg-test and the bb worktrees.
#   sh deploy/install-cleanup.sh [--dry-run-first]
set -eu
here=$(cd "$(dirname "$0")" && pwd)
on=$(command -v on) || { echo "install the on binary first" >&2; exit 1; }
bb=$(command -v bb) || { echo "bb not on PATH" >&2; exit 1; }
unit=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user
mkdir -p "$unit"
sed -e "s|@ON@|$on|" -e "s|@BB@|$bb|" "$here/on-cleanup.service" > "$unit/on-cleanup.service"
cp "$here/on-cleanup.timer" "$unit/on-cleanup.timer"
if [ "${1:-}" = --dry-run-first ]; then "$on" cleanup --bb "$bb" --dry-run; fi
systemctl --user daemon-reload
systemctl --user enable --now on-cleanup.timer
systemctl --user list-timers on-cleanup.timer --no-pager
