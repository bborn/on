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
# bb finds its server through BB_SERVER_URL, which systemd does not inherit
# from the login shell: carry it into the unit, or bb is unreachable and the
# cleanup keeps every worktree.
if [ -n "${BB_SERVER_URL:-}" ]; then
  sed -i "/^\[Service\]/a Environment=BB_SERVER_URL=$BB_SERVER_URL" "$unit/on-cleanup.service"
fi
cp "$here/on-cleanup.timer" "$unit/on-cleanup.timer"
if [ "${1:-}" = --dry-run-first ]; then "$on" cleanup --bb "$bb" --dry-run; fi
systemctl --user daemon-reload
systemctl --user enable --now on-cleanup.timer
systemctl --user list-timers on-cleanup.timer --no-pager
