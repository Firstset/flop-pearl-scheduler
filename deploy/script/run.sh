#!/usr/bin/env bash
# Runs flop-pearl-scheduler where there is no systemd (a container-based GPU rental, for
# example). It does what the systemd unit does:
#
#   - however the scheduler ended, a kill -9 included, the Pearl container is removed, so
#     Pearl never stays on the GPU with nothing guarding FLOP's requests;
#   - the scheduler is started again after RESTART_DELAY seconds.
#
# SIGTERM or SIGINT to this script stops the scheduler, which lets in-flight FLOP requests
# finish (for up to 60 s), and then ends the loop.
#
# Settings, from the environment:
#   FLOP_PEARL_SCHEDULER_BIN     the binary     (default /usr/local/bin/flop-pearl-scheduler)
#   FLOP_PEARL_SCHEDULER_CONFIG  the config     (default /etc/flop-pearl-scheduler/config.yaml)
#   RESTART_DELAY                seconds between an exit and the next start (default 1)
#   RESTART                      0: run once and exit with the scheduler's status, for a
#                                supervisor that restarts by itself (default 1)
#
# Keeps to bash 3.2 syntax.
set -u

BIN="${FLOP_PEARL_SCHEDULER_BIN:-/usr/local/bin/flop-pearl-scheduler}"
CONFIG="${FLOP_PEARL_SCHEDULER_CONFIG:-/etc/flop-pearl-scheduler/config.yaml}"
RESTART_DELAY="${RESTART_DELAY:-1}"
RESTART="${RESTART:-1}"

pid=""
stopping=0
remove_pearl() { "$BIN" -config "$CONFIG" -remove-pearl > /dev/null 2>&1; return 0; }
forward() {
  stopping=1
  [ -n "$pid" ] && kill -TERM "$pid" 2>/dev/null
  return 0
}
trap remove_pearl EXIT
trap forward TERM INT

while :; do
  "$BIN" -config "$CONFIG" &
  pid=$!
  rc=0
  wait "$pid" || rc=$?
  # A trapped signal ends `wait` early: keep waiting until the process is gone.
  while kill -0 "$pid" 2>/dev/null; do
    rc=0
    wait "$pid" || rc=$?
  done
  pid=""
  remove_pearl
  if [ "$stopping" = 1 ] || [ "$RESTART" != 1 ]; then
    exit "$rc"
  fi
  sleep "$RESTART_DELAY" &
  wait $! || true
  [ "$stopping" = 1 ] && exit "$rc"
done
