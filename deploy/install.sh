#!/usr/bin/env bash
# Installs or upgrades flop-pearl-scheduler on a FLOP miner host: the binary, the config file
# and the systemd unit (or the run script where there is no systemd). Run it as root:
#
#   curl -fsSL https://github.com/Firstset/flop-pearl-scheduler/releases/latest/download/install.sh -o install.sh
#   sudo bash install.sh --pearl-address prl1...
#
# What it does, in this order:
#
#   1. Pre-checks. The host (root, Linux, Docker, nvidia-smi), then the config file against
#      the host: the GPU, the backend container, the secret files, the listen addresses, the
#      Pearl image, and that FLOP has no request in flight when a restart is due.
#   2. Backup. Before anything is changed or restarted, the config file, the binary, the
#      unit and the run script that are there are copied to
#      /var/backups/flop-pearl-scheduler/<time>/.
#   3. Install. An existing config file is never changed. A new one is written from the
#      example, with the values the script can read from the host.
#   4. Start, or restart when the binary or the unit changed (or with --restart, after an
#      edit of the config file).
#   5. Post-checks. The service is up, /readyz reports a healthy state, and the proxy reaches
#      the backend. When they fail after an upgrade, the backup is put back.
#
# It never changes `mode`, never touches the FLOP worker or backend, and never pulls the Pearl
# image. A new config file is in dry_run. The steps after the install are in
# docs/deployment.md, "Order of the rollout".
#
# Options: install.sh --help
# shellcheck disable=SC2015  # "a && b || die" is meant as: die when either fails
set -u -o pipefail

REPO="${FPS_REPO:-Firstset/flop-pearl-scheduler}"
PREFIX="${PREFIX:-/usr/local}"
CONFDIR="${CONFDIR:-/etc/flop-pearl-scheduler}"
UNITDIR="${UNITDIR:-/etc/systemd/system}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/flop-pearl-scheduler}"
RUN_LOG="${RUN_LOG:-/var/log/flop-pearl-scheduler.log}"

NAME=flop-pearl-scheduler
BIN="$PREFIX/bin/$NAME"
RUN_SCRIPT="$PREFIX/bin/$NAME-run"
CONFIG="$CONFDIR/config.yaml"
UNIT="$UNITDIR/$NAME.service"

ZERO_UUID=GPU-00000000-0000-0000-0000-000000000000

usage() {
  cat <<EOF
Usage: install.sh [options]

  --version TAG          the release to install, such as v0.2.0 (default: the latest)
  --binary FILE          install this binary instead of downloading a release. A SHA256SUMS
                         file next to it is checked
  --check                run the pre-checks and change nothing
  --no-start             install the files, do not start or restart the scheduler
  --restart              restart the scheduler also when no file changed: after an edit of
                         the config file, with the checks before and after
  --force                go on when a pre-check fails
  --no-rollback          keep the new files when the post-checks fail after an upgrade
  --wait-idle SECONDS    how long to wait for FLOP to have no request in flight before a
                         restart (default 120)

For a new config file only; an existing one is never changed:

  --pearl-address ADDR   pearl.address
  --pearl-worker NAME    pearl.worker (default: the host name)
  --gpu-uuid UUID        gpu_uuid (default: the GPU, when the host has one)
  --backend-container N  flop.backend_container (default: the running container with
                         "backend" in its name, when there is one)
  --listen HOST:PORT     listen (default: the gateway of the backend's Docker network, port 8001)

Paths, from the environment: PREFIX ($PREFIX), CONFDIR ($CONFDIR),
UNITDIR ($UNITDIR), BACKUP_ROOT ($BACKUP_ROOT).
EOF
}

# --- output ---------------------------------------------------------------------------------

if [ -t 1 ]; then
  C_OK=$'\033[32m' C_WARN=$'\033[33m' C_FAIL=$'\033[31m' C_BOLD=$'\033[1m' C_OFF=$'\033[0m'
else
  C_OK="" C_WARN="" C_FAIL="" C_BOLD="" C_OFF=""
fi
FAILS=0
WARNS=0
section() { printf '\n%s== %s%s\n' "$C_BOLD" "$1" "$C_OFF"; }
ok() { printf '  %s[ ok ]%s %s\n' "$C_OK" "$C_OFF" "$1"; }
info() { printf '  [info] %s\n' "$1"; }
warn() {
  WARNS=$((WARNS + 1))
  printf '  %s[warn]%s %s\n' "$C_WARN" "$C_OFF" "$1"
}
fail() {
  FAILS=$((FAILS + 1))
  printf '  %s[FAIL]%s %s\n' "$C_FAIL" "$C_OFF" "$1"
}
die() {
  printf '\n%serror:%s %s\n' "$C_FAIL" "$C_OFF" "$1" >&2
  exit 1
}

# --- small tools ----------------------------------------------------------------------------

have() { command -v "$1" > /dev/null 2>&1; }

fetch() { # url file
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --connect-timeout 15 -o "$2" "$1"
}

sha_of() { sha256sum "$1" | awk '{print $1}'; }

same_file() { [ -f "$1" ] && [ -f "$2" ] && cmp -s "$1" "$2"; }

# cfg FILE KEY, or cfg FILE SECTION KEY: a scalar from the config file. It reads the layout
# of config.example.yaml (keys at the left margin, one level of sections), which is all the
# scheduler's config has.
cfg() {
  local file="$1" section="" key
  if [ $# -eq 3 ]; then
    section="$2" key="$3"
  else
    key="$2"
  fi
  awk -v section="$section" -v key="$key" '
    function value(line) {
      sub(/^[^:]*:[ \t]*/, "", line)
      if (line ~ /^"/) { sub(/^"/, "", line); sub(/".*$/, "", line); return line }
      if (line ~ /^\047/) { sub(/^\047/, "", line); sub(/\047.*$/, "", line); return line }
      sub(/[ \t]+#.*$/, "", line); sub(/[ \t\r]+$/, "", line)
      return line
    }
    /^[ \t]*(#|$)/ { next }
    /^[^ \t]/ {
      here = $0; sub(/:.*$/, "", here)
      if (section == "" && here == key) { print value($0); exit }
      next
    }
    section != "" && here == section {
      k = $0; sub(/^[ \t]+/, "", k); sub(/:.*$/, "", k)
      if (k == key) { print value($0); exit }
    }
  ' "$file"
}

# json_get JSON KEY: a number, a boolean or a string of the /readyz reply.
json_get() {
  printf '%s' "$1" | sed -n 's/.*"'"$2"'":\("\([^"]*\)"\|\([^,}]*\)\).*/\2\3/p' | head -n 1
}

host_of() { printf '%s' "${1%:*}"; }
port_of() { printf '%s' "${1##*:}"; }

# Whether something accepts connections on host:port.
listening() {
  local host="$1" port="$2"
  case "$host" in "" | 0.0.0.0 | "[::]") host=127.0.0.1 ;; esac
  (exec 3<> "/dev/tcp/$host/$port") 2> /dev/null
}

# The PIDs of the run script's loops, where there is no systemd. Only those in this PID
# namespace: the run script is also what a scheduler in a container runs, and that one is
# Docker's to stop.
run_script_pids() {
  local p cmd ns
  ns="$(readlink /proc/self/ns/pid 2> /dev/null)"
  for p in /proc/[0-9]*; do
    [ -r "$p/cmdline" ] || continue
    [ "$(readlink "$p/ns/pid" 2> /dev/null)" = "$ns" ] || continue
    cmd="$({ tr '\0' ' ' < "$p/cmdline"; } 2> /dev/null)"
    case "$cmd" in
      *"$RUN_SCRIPT"*) [ "${p#/proc/}" != "$$" ] && printf '%s\n' "${p#/proc/}" ;;
    esac
  done
}

http_code() { # url [bearer]
  if [ $# -ge 2 ]; then
    curl -s -o /dev/null -m 5 -w '%{http_code}' -H "Authorization: Bearer $2" "$1" 2> /dev/null
  else
    curl -s -o /dev/null -m 5 -w '%{http_code}' "$1" 2> /dev/null
  fi
}

# --- the supervisor: systemd, or the run script ---------------------------------------------

SUPERVISOR=""
detect_supervisor() {
  if [ -d /run/systemd/system ] && have systemctl; then
    SUPERVISOR=systemd
  else
    SUPERVISOR=script
  fi
}

service_running() {
  if [ "$SUPERVISOR" = systemd ]; then
    systemctl is-active --quiet "$NAME"
  else
    [ -n "$(run_script_pids)" ]
  fi
}

service_stop() {
  if [ "$SUPERVISOR" = systemd ]; then
    systemctl stop "$NAME"
    return
  fi
  local pids i
  pids="$(run_script_pids)"
  [ -n "$pids" ] || return 0
  # shellcheck disable=SC2086
  kill -TERM $pids 2> /dev/null
  # The scheduler lets in-flight FLOP requests finish, for up to 60 s.
  for i in $(seq 1 80); do
    [ -z "$(run_script_pids)" ] && return 0
    sleep 1
  done
  return 1
}

service_start() {
  if [ "$SUPERVISOR" = systemd ]; then
    systemctl daemon-reload && systemctl enable "$NAME" > /dev/null 2>&1 && systemctl restart "$NAME"
    return
  fi
  service_stop || return 1
  FLOP_PEARL_SCHEDULER_BIN="$BIN" FLOP_PEARL_SCHEDULER_CONFIG="$CONFIG" \
    nohup setsid "$RUN_SCRIPT" >> "$RUN_LOG" 2>&1 < /dev/null &
}

log_hint() {
  if [ "$SUPERVISOR" = systemd ]; then
    printf 'journalctl -u %s -n 50' "$NAME"
  else
    printf 'tail -n 50 %s' "$RUN_LOG"
  fi
}

# --- steps ----------------------------------------------------------------------------------

TMP=""
cleanup() { [ -n "$TMP" ] && rm -rf "$TMP"; }

OPT_VERSION="" OPT_BINARY="" OPT_CHECK=0 OPT_NO_START=0 OPT_RESTART=0 OPT_FORCE=0 OPT_NO_ROLLBACK=0 OPT_WAIT_IDLE=120
OPT_PEARL_ADDRESS="" OPT_PEARL_WORKER="" OPT_GPU_UUID="" OPT_BACKEND="" OPT_LISTEN=""

parse_args() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) OPT_VERSION="${2:?--version needs a tag}" && shift ;;
      --binary) OPT_BINARY="${2:?--binary needs a file}" && shift ;;
      --check) OPT_CHECK=1 ;;
      --no-start) OPT_NO_START=1 ;;
      --restart) OPT_RESTART=1 ;;
      --force) OPT_FORCE=1 ;;
      --no-rollback) OPT_NO_ROLLBACK=1 ;;
      --wait-idle) OPT_WAIT_IDLE="${2:?--wait-idle needs seconds}" && shift ;;
      --pearl-address) OPT_PEARL_ADDRESS="${2:?--pearl-address needs a value}" && shift ;;
      --pearl-worker) OPT_PEARL_WORKER="${2:?--pearl-worker needs a value}" && shift ;;
      --gpu-uuid) OPT_GPU_UUID="${2:?--gpu-uuid needs a value}" && shift ;;
      --backend-container) OPT_BACKEND="${2:?--backend-container needs a value}" && shift ;;
      --listen) OPT_LISTEN="${2:?--listen needs HOST:PORT}" && shift ;;
      -h | --help) usage && exit 0 ;;
      *) usage >&2 && die "unknown option: $1" ;;
    esac
    shift
  done
  case "$OPT_WAIT_IDLE" in "" | *[!0-9]*) die "--wait-idle needs a number of seconds" ;; esac
  # These go into the config file through sed: keep them to what such values are made of.
  local v
  for v in "$OPT_PEARL_ADDRESS" "$OPT_PEARL_WORKER" "$OPT_GPU_UUID" "$OPT_BACKEND" "$OPT_LISTEN"; do
    case "$v" in *[!A-Za-z0-9._:-]*) die "not a value this script writes into a config file: $v" ;; esac
  done
}

ARCH=""
check_host() {
  section "Pre-checks: the host"
  local missing="" c n
  if [ "$(id -u)" -eq 0 ]; then ok "running as root"; else fail "not running as root: the scheduler uses the Docker socket and nvidia-smi"; fi
  if [ "$(uname -s)" = Linux ]; then ok "Linux"; else fail "this is $(uname -s): the scheduler runs on Linux"; fi
  case "$(uname -m)" in
    x86_64 | amd64) ARCH=amd64 ;;
    aarch64 | arm64) ARCH=arm64 ;;
    *) fail "no release binary for $(uname -m)" ;;
  esac
  [ -n "$ARCH" ] && ok "architecture $ARCH"
  for c in curl sha256sum install awk sed cmp setsid; do have "$c" || missing="$missing $c"; done
  if [ -z "$missing" ]; then ok "the tools this script needs"; else fail "missing commands:$missing"; fi

  if ! have docker; then
    fail "docker not found"
  elif ! docker info > /dev/null 2>&1; then
    fail "the Docker daemon does not answer (docker info)"
  else
    ok "Docker $(docker info --format '{{.ServerVersion}}' 2> /dev/null)"
  fi
  if ! have nvidia-smi; then
    fail "nvidia-smi not found: the NVIDIA driver is needed"
  else
    n="$(nvidia-smi --query-gpu=uuid --format=csv,noheader 2> /dev/null | grep -c .)"
    if [ "$n" -ge 1 ]; then ok "nvidia-smi sees $n GPU(s)"; else fail "nvidia-smi sees no GPU"; fi
  fi

  detect_supervisor
  if [ "$SUPERVISOR" = systemd ]; then
    ok "supervisor: systemd"
  else
    info "no systemd here: the scheduler will run under $RUN_SCRIPT, which you have to start again after a reboot"
  fi
  # The host checks are not for --force: nothing after them works without these.
  [ "$FAILS" -eq 0 ] || die "the host is not ready; nothing was changed"
}

NEW_BIN="" NEW_UNIT="" NEW_RUN="" NEW_EXAMPLE="" NEW_VERSION=""
fetch_files() {
  section "The release"
  local src="" tag base script_dir
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2> /dev/null && pwd)"
  NEW_BIN="$TMP/$NAME" NEW_UNIT="$TMP/$NAME.service" NEW_RUN="$TMP/run.sh" NEW_EXAMPLE="$TMP/config.example.yaml"

  if [ -n "$OPT_BINARY" ]; then
    [ -f "$OPT_BINARY" ] || die "no such file: $OPT_BINARY"
    cp "$OPT_BINARY" "$NEW_BIN"
    if [ -f "$(dirname "$OPT_BINARY")/SHA256SUMS" ]; then
      (cd "$(dirname "$OPT_BINARY")" && sha256sum -c SHA256SUMS --ignore-missing --status) || die "$OPT_BINARY does not match its SHA256SUMS"
      ok "checksum of $OPT_BINARY"
    else
      warn "no SHA256SUMS next to $OPT_BINARY: not checked"
    fi
    # The unit, the run script and the example config: from the checkout this script is in.
    if [ -n "$script_dir" ] && [ -f "$script_dir/systemd/$NAME.service" ] && [ -f "$script_dir/../config.example.yaml" ]; then
      src="$script_dir/.."
    fi
  else
    tag="$OPT_VERSION"
    if [ -z "$tag" ]; then
      tag="$(curl -fsSI --proto '=https' --tlsv1.2 -o /dev/null -w '%{redirect_url}' "https://github.com/$REPO/releases/latest")"
      tag="${tag##*/}"
      [ -n "$tag" ] || die "could not find the latest release of $REPO; name one with --version"
    fi
    base="https://github.com/$REPO/releases/download/$tag"
    fetch "$base/$NAME-linux-$ARCH" "$TMP/$NAME-linux-$ARCH" || die "could not download $NAME-linux-$ARCH of $tag"
    fetch "$base/SHA256SUMS" "$TMP/SHA256SUMS" || die "could not download SHA256SUMS of $tag"
    grep -q "$NAME-linux-$ARCH\$" "$TMP/SHA256SUMS" || die "SHA256SUMS of $tag does not list $NAME-linux-$ARCH"
    (cd "$TMP" && sha256sum -c SHA256SUMS --ignore-missing --status) || die "the downloaded binary does not match SHA256SUMS"
    mv "$TMP/$NAME-linux-$ARCH" "$NEW_BIN"
    ok "downloaded $tag for $ARCH, checksum matches"
  fi

  chmod 0755 "$NEW_BIN"
  NEW_VERSION="$("$NEW_BIN" -version 2> /dev/null)" || die "the binary does not run on this host"
  if [ -n "$OPT_BINARY" ]; then
    ok "binary $OPT_BINARY, version $NEW_VERSION"
  elif [ "$NEW_VERSION" != "$tag" ]; then
    die "the binary of $tag reports version $NEW_VERSION"
  fi

  if [ -n "$src" ]; then
    cp "$src/deploy/systemd/$NAME.service" "$NEW_UNIT" && cp "$src/deploy/script/run.sh" "$NEW_RUN" \
      && cp "$src/config.example.yaml" "$NEW_EXAMPLE" || die "could not read the checkout in $src"
    ok "unit, run script and example config from $(cd "$src" && pwd)"
  else
    # The files of the same tag as the binary: a config example of a later version may have
    # settings this binary refuses.
    case "$NEW_VERSION" in v[0-9]*.[0-9]*.[0-9]*) tag="$NEW_VERSION" ;; *) tag=main ;; esac
    case "$tag" in *-g[0-9a-f]* | *-dirty) tag=main ;; esac
    base="https://raw.githubusercontent.com/$REPO/$tag"
    fetch "$base/deploy/systemd/$NAME.service" "$NEW_UNIT" && fetch "$base/deploy/script/run.sh" "$NEW_RUN" \
      && fetch "$base/config.example.yaml" "$NEW_EXAMPLE" || die "could not download the unit, the run script and the example config of $tag"
    ok "unit, run script and example config of $tag"
  fi
}

# Writes the config file of a new installation from the example and what the host shows.
FRESH=0
write_new_config() { # file
  local out="$1" gpus backends gw
  cp "$NEW_EXAMPLE" "$out"

  if [ -z "$OPT_GPU_UUID" ]; then
    gpus="$(nvidia-smi --query-gpu=uuid --format=csv,noheader 2> /dev/null | grep .)"
    if [ "$(printf '%s\n' "$gpus" | grep -c .)" -eq 1 ]; then
      OPT_GPU_UUID="$gpus"
    else
      info "more than one GPU: choose with --gpu-uuid, from: $(printf '%s' "$gpus" | tr '\n' ' ')"
    fi
  fi
  if [ -z "$OPT_BACKEND" ]; then
    backends="$(docker ps --format '{{.Names}}' 2> /dev/null | grep -i backend)"
    if [ "$(printf '%s\n' "$backends" | grep -c .)" -eq 1 ]; then
      OPT_BACKEND="$backends"
    else
      info "could not tell which container is the FLOP backend: name it with --backend-container"
    fi
  fi
  if [ -z "$OPT_LISTEN" ] && [ -n "$OPT_BACKEND" ]; then
    gw="$(docker inspect "$OPT_BACKEND" --format '{{range .NetworkSettings.Networks}}{{println .Gateway}}{{end}}' 2> /dev/null | grep -m 1 .)"
    [ -n "$gw" ] && OPT_LISTEN="$gw:8001"
  fi
  [ -n "$OPT_PEARL_WORKER" ] || OPT_PEARL_WORKER="$(hostname -s 2> /dev/null | tr -c 'A-Za-z0-9._\n-' '-')"

  [ -z "$OPT_GPU_UUID" ] || sed -i "s|^gpu_uuid: [^ ]*|gpu_uuid: $OPT_GPU_UUID|" "$out"
  [ -z "$OPT_LISTEN" ] || sed -i "s|^listen: [^ ]*|listen: $OPT_LISTEN|" "$out"
  [ -z "$OPT_BACKEND" ] || sed -i "s|^  backend_container: [^ ]*|  backend_container: $OPT_BACKEND|" "$out"
  [ -z "$OPT_PEARL_ADDRESS" ] || sed -i "s|^  address: [^ ]*|  address: $OPT_PEARL_ADDRESS|" "$out"
  [ -z "$OPT_PEARL_WORKER" ] || sed -i "s|^  worker: [^ ]*|  worker: $OPT_PEARL_WORKER|" "$out"
}

# The config file against the host. Sets CONFIGURED=0 when the file still has the example's
# placeholders, and counts every other problem as a failed check.
CAND="" CONFIGURED=1
MODE="" LISTEN="" ADMIN="" KEY_FILE="" PEARL_IMAGE="" PEARL_NAME=""
check_config() {
  section "Pre-checks: the config file"
  local out gpu backend token_file diag sock addr state code

  if [ -f "$CONFIG" ]; then
    CAND="$CONFIG"
    ok "existing config file $CONFIG, kept as it is"
  else
    FRESH=1
    CAND="$TMP/config.yaml"
    write_new_config "$CAND"
    info "no config file yet: a new one is written from the example"
  fi

  if out="$("$NEW_BIN" -check-config -config "$CAND" 2>&1)"; then
    ok "version $NEW_VERSION accepts the config file"
  else
    fail "version $NEW_VERSION refuses the config file: $out"
    return
  fi

  MODE="$(cfg "$CAND" mode)" && MODE="${MODE:-dry_run}"
  LISTEN="$(cfg "$CAND" listen)"
  ADMIN="$(cfg "$CAND" admin_listen)" && ADMIN="${ADMIN:-127.0.0.1:9469}"
  gpu="$(cfg "$CAND" gpu_uuid)"
  sock="$(cfg "$CAND" docker_socket)" && sock="${sock:-/var/run/docker.sock}"
  backend="$(cfg "$CAND" flop backend_container)"
  KEY_FILE="$(cfg "$CAND" flop inference_key_file)"
  token_file="$(cfg "$CAND" flop worker_token_file)"
  diag="$(cfg "$CAND" flop worker_diagnostics_url)"
  PEARL_IMAGE="$(cfg "$CAND" pearl image)"
  PEARL_NAME="$(cfg "$CAND" pearl container_name)"
  addr="$(cfg "$CAND" pearl address)"
  info "mode: $MODE"

  if [ "$gpu" = "$ZERO_UUID" ]; then
    CONFIGURED=0
    info "gpu_uuid is still the example's"
  elif grep -qxF "$gpu" <<< "$(nvidia-smi --query-gpu=uuid --format=csv,noheader 2> /dev/null)"; then
    ok "gpu_uuid $gpu is a GPU of this host"
  else
    fail "gpu_uuid $gpu is not a GPU of this host (nvidia-smi --query-gpu=uuid --format=csv,noheader)"
  fi
  case "$addr" in
    *REPLACE_WITH*)
      CONFIGURED=0
      info "pearl.address is still the example's"
      ;;
  esac

  if [ -S "$sock" ]; then ok "Docker socket $sock"; else fail "docker_socket $sock is not a socket"; fi
  if [ "$(docker inspect "$backend" --format '{{.State.Running}}' 2> /dev/null)" = true ]; then
    ok "backend container $backend is running"
  else
    fail "flop.backend_container: no running container named $backend (docker ps)"
  fi
  if [ -s "$KEY_FILE" ]; then ok "inference key file $KEY_FILE"; else fail "flop.inference_key_file $KEY_FILE is missing or empty"; fi
  if [ -s "$token_file" ]; then ok "worker token file $token_file"; else fail "flop.worker_token_file $token_file is missing or empty"; fi
  if [ -s "$token_file" ]; then
    code="$(http_code "$diag" "$(cat "$token_file")")"
    if [ "$code" = 200 ]; then
      ok "the worker answers on $diag"
    else
      warn "the worker does not answer on $diag (HTTP ${code:-000}): the scheduler will stay in UNKNOWN_SAFE_MODE until it does"
    fi
  fi

  if have ip && [ "$(host_of "$LISTEN")" != 0.0.0.0 ] && [ -n "$(host_of "$LISTEN")" ]; then
    if grep -qF " $(host_of "$LISTEN")/" <<< "$(ip -o addr show 2> /dev/null)"; then
      ok "listen address $(host_of "$LISTEN") is on this host"
    else
      fail "listen: this host has no address $(host_of "$LISTEN") (it should be the gateway of the worker's Docker network)"
    fi
  fi
  if service_running; then
    code="$(http_code "http://$ADMIN/healthz")"
    if [ "$code" = 200 ]; then
      ok "the running scheduler answers on $ADMIN"
    else
      warn "the scheduler runs but does not answer on $ADMIN (HTTP ${code:-000})"
    fi
  else
    if listening "$(host_of "$LISTEN")" "$(port_of "$LISTEN")"; then
      fail "listen: something else already listens on $LISTEN (a scheduler in a container?)"
    else
      ok "listen $LISTEN is free"
    fi
    if listening "$(host_of "$ADMIN")" "$(port_of "$ADMIN")"; then
      fail "admin_listen: something else already listens on $ADMIN (a scheduler in a container?)"
    else
      ok "admin_listen $ADMIN is free"
    fi
  fi

  if docker image inspect "$PEARL_IMAGE" > /dev/null 2>&1; then
    ok "Pearl image $PEARL_IMAGE is here"
  elif [ "$MODE" = enabled ]; then
    fail "Pearl image $PEARL_IMAGE is not here, and the scheduler never pulls: docker pull $PEARL_IMAGE"
  else
    warn "Pearl image $PEARL_IMAGE is not here; pull it before you set mode: enabled (docker pull $PEARL_IMAGE)"
  fi
  if ! service_running; then
    state="$(docker inspect "$PEARL_NAME" --format '{{.State.Status}}' 2> /dev/null)"
    [ -z "$state" ] || warn "a container named $PEARL_NAME exists ($state) while no scheduler runs; the scheduler will take it over"
  fi
}

# Before a restart: FLOP should have no request in flight. The scheduler lets requests finish
# at a stop, but for about a second after it the proxy refuses connections.
wait_for_idle() {
  local body active waited=0
  service_running || return 0
  section "Pre-checks: FLOP is idle"
  while :; do
    body="$(curl -s -m 5 "http://$ADMIN/readyz" 2> /dev/null)"
    active="$(json_get "$body" active_requests)"
    if [ -z "$active" ]; then
      warn "could not ask the running scheduler for its requests in flight ($ADMIN/readyz)"
      return 0
    fi
    if [ "$active" = 0 ]; then
      ok "no FLOP request in flight"
      return 0
    fi
    if [ "$waited" -ge "$OPT_WAIT_IDLE" ]; then
      fail "FLOP still has $active request(s) in flight after ${OPT_WAIT_IDLE}s: try again between sessions, or raise --wait-idle"
      return 1
    fi
    [ "$waited" -eq 0 ] && info "$active FLOP request(s) in flight: waiting for up to ${OPT_WAIT_IDLE}s"
    sleep 2
    waited=$((waited + 2))
  done
}

BACKUP=""
backup() {
  section "Backup"
  local f any=0
  for f in "$CONFIG" "$BIN" "$UNIT" "$RUN_SCRIPT"; do [ -f "$f" ] && any=1; done
  if [ "$any" = 0 ]; then
    info "nothing installed yet: nothing to back up"
    return 0
  fi
  if [ "$1" = 0 ]; then
    info "no file will change and nothing will be restarted: no backup needed"
    return 0
  fi
  BACKUP="$BACKUP_ROOT/$(date -u +%Y%m%dT%H%M%SZ)"
  # The config file names the secret files and the Pearl address: root only.
  install -d -m 0700 "$BACKUP_ROOT" "$BACKUP" || die "could not create $BACKUP"
  for f in "$CONFIG" "$BIN" "$UNIT" "$RUN_SCRIPT"; do
    [ -f "$f" ] || continue
    cp -p "$f" "$BACKUP/" || die "could not copy $f to $BACKUP; nothing was changed"
    ok "$f"
  done
  info "kept in $BACKUP"
}

CHANGED=0 OLD_VERSION=""
install_files() {
  section "Install"
  if [ -x "$BIN" ]; then OLD_VERSION="$("$BIN" -version 2> /dev/null)"; fi
  if same_file "$NEW_BIN" "$BIN"; then
    ok "$BIN is already version $NEW_VERSION"
  else
    # Under a new name and then renamed: the running scheduler keeps its old file.
    install -D -m 0755 "$NEW_BIN" "$BIN.new" && mv -f "$BIN.new" "$BIN" || die "could not install $BIN"
    CHANGED=1
    ok "$BIN: ${OLD_VERSION:+$OLD_VERSION -> }$NEW_VERSION"
  fi
  if same_file "$NEW_RUN" "$RUN_SCRIPT"; then
    ok "$RUN_SCRIPT is up to date"
  else
    install -D -m 0755 "$NEW_RUN" "$RUN_SCRIPT" || die "could not install $RUN_SCRIPT"
    [ "$SUPERVISOR" = script ] && CHANGED=1
    ok "$RUN_SCRIPT"
  fi
  if [ "$FRESH" = 1 ]; then
    install -d -m 0755 "$CONFDIR" && install -m 0600 "$CAND" "$CONFIG" || die "could not install $CONFIG"
    ok "$CONFIG (new, mode $MODE)"
  else
    ok "$CONFIG kept as it is"
  fi
  if [ "$SUPERVISOR" = systemd ]; then
    if same_file "$NEW_UNIT" "$UNIT"; then
      ok "$UNIT is up to date"
    else
      [ -f "$UNIT" ] && warn "$UNIT differed from the release's and is replaced; yours is in the backup"
      install -D -m 0644 "$NEW_UNIT" "$UNIT" || die "could not install $UNIT"
      CHANGED=1
      ok "$UNIT"
    fi
  fi
}

# Sets POST_FAILED. The checks of step 2 in docs/deployment.md.
POST_FAILED=0
post_checks() {
  section "Post-checks"
  local i code body state key before
  before="$FAILS"

  # The scheduler listens within a second of its start. After an upgrade FLOP waits on this.
  for i in $(seq 1 15); do
    code="$(http_code "http://$ADMIN/healthz")"
    [ "$code" = 200 ] && break
    sleep 1
  done
  if service_running; then ok "the scheduler runs under $SUPERVISOR"; else fail "the scheduler is not running: $(log_hint)"; fi
  if [ "$code" = 200 ]; then
    ok "$ADMIN/healthz answers"
  else
    fail "$ADMIN/healthz does not answer after 15 s: $(log_hint)"
    POST_FAILED=1
    return
  fi

  # The first reading of FLOP's health can take some seconds; until then the state is
  # UNKNOWN_SAFE_MODE and /readyz is a 503.
  for i in $(seq 1 45); do
    code="$(http_code "http://$ADMIN/readyz")"
    [ "$code" = 200 ] && break
    sleep 1
  done
  body="$(curl -s -m 5 "http://$ADMIN/readyz" 2> /dev/null)"
  state="$(json_get "$body" state)"
  if [ "$code" = 200 ]; then
    ok "state $state (dry_run: $(json_get "$body" dry_run), pearl_enabled: $(json_get "$body" pearl_enabled))"
  else
    fail "state ${state:-unknown} after 45 s; fault: $(json_get "$body" fault), detail: $(json_get "$body" Detail)"
  fi
  for i in DockerOK GPUOK BackendOK WorkerAlive; do
    if [ "$(json_get "$body" "$i")" = true ]; then ok "$i"; else fail "$i is not true: see Troubleshooting in docs/operations.md"; fi
  done

  if [ -s "$KEY_FILE" ]; then
    key="$(cat "$KEY_FILE")"
    code="$(http_code "http://$LISTEN/health" "$key")"
    if [ "$code" = 200 ]; then
      ok "the proxy on $LISTEN reaches the backend"
    else
      fail "the backend's /health through the proxy on $LISTEN: HTTP ${code:-000}"
    fi
  fi

  # A scheduler that came up and then went away again: a crash loop.
  sleep 3
  if service_running && [ "$(http_code "http://$ADMIN/healthz")" = 200 ]; then
    ok "still up after the checks"
  else
    fail "the scheduler went away again: $(log_hint)"
  fi
  [ "$FAILS" -eq "$before" ] || POST_FAILED=1
}

rollback() {
  section "Rollback"
  local f i code
  for f in "$BIN" "$UNIT" "$RUN_SCRIPT"; do
    if [ -f "$BACKUP/$(basename "$f")" ]; then
      cp -p "$BACKUP/$(basename "$f")" "$f.rollback" && mv -f "$f.rollback" "$f" && ok "$f put back" || fail "could not put back $f"
    fi
  done
  service_start || fail "could not start the scheduler"
  for i in $(seq 1 30); do
    code="$(http_code "http://$ADMIN/healthz")"
    [ "$code" = 200 ] && break
    sleep 1
  done
  if [ "$code" = 200 ]; then
    ok "version ${OLD_VERSION:-before} is running again"
  else
    fail "the scheduler does not answer after the rollback: $(log_hint)"
  fi
}

next_steps() {
  section "Next"
  if [ "$MODE" = dry_run ]; then
    cat <<EOF
  The scheduler runs in dry_run: it logs what it would do and does not touch Pearl.
  The rest of the rollout is in docs/deployment.md, "Order of the rollout":

    1. Point the FLOP worker at the proxy: set its OPENAI_BASE_URL to http://$LISTEN/v1
       and recreate the worker, at a moment without a session. Note the old value first.
    2. See a "flop request" line in the log for a FLOP turn: $(log_hint)
    3. docker pull $PEARL_IMAGE
    4. Set "mode: enabled" in $CONFIG and run this script with --restart.
    5. Check that Pearl hashes: docker logs --tail 20 $PEARL_NAME
EOF
  else
    cat <<EOF
  The scheduler runs in mode enabled. Pearl starts after FLOP has been idle for idle_cooldown.
  Check that it hashes: docker logs --tail 20 $PEARL_NAME
EOF
  fi
}

main() {
  parse_args "$@"
  check_host
  TMP="$(mktemp -d)" || die "mktemp failed"
  trap cleanup EXIT
  fetch_files
  check_config

  local restart=0 was_running=0 will_change=0
  service_running && was_running=1
  if [ "$FRESH" = 1 ] || ! same_file "$NEW_BIN" "$BIN" || ! same_file "$NEW_RUN" "$RUN_SCRIPT" \
    || { [ "$SUPERVISOR" = systemd ] && ! same_file "$NEW_UNIT" "$UNIT"; }; then
    will_change=1
  fi
  if [ "$CONFIGURED" = 1 ] && [ "$OPT_NO_START" = 0 ] && [ "$OPT_CHECK" = 0 ] && [ "$was_running" = 1 ]; then
    if [ "$OPT_RESTART" = 1 ] || ! same_file "$NEW_BIN" "$BIN" || { [ "$SUPERVISOR" = systemd ] && ! same_file "$NEW_UNIT" "$UNIT"; } \
      || { [ "$SUPERVISOR" = script ] && ! same_file "$NEW_RUN" "$RUN_SCRIPT"; }; then
      restart=1
      wait_for_idle
    fi
  fi

  if [ "$OPT_CHECK" = 1 ]; then
    section "Result"
    [ "$CONFIGURED" = 1 ] || info "the config file still has the example's values for gpu_uuid or pearl.address"
    if [ "$FAILS" -gt 0 ]; then die "$FAILS pre-check(s) failed, $WARNS warning(s); nothing was changed"; fi
    info "pre-checks passed with $WARNS warning(s); nothing was changed"
    exit 0
  fi

  # A new installation gets its files in any case, so that there is a config file to edit; it
  # is started only when the checks pass. An installation that is there is left alone.
  local start=1
  [ "$OPT_NO_START" = 1 ] && start=0
  [ "$CONFIGURED" = 1 ] || start=0
  if [ "$FAILS" -gt 0 ] && [ "$OPT_FORCE" = 0 ]; then
    if [ -f "$BIN" ]; then
      die "$FAILS pre-check(s) failed; nothing was changed. Fix them, or go on with --force"
    fi
    start=0
  fi
  local pre_fails="$FAILS"

  if [ "$will_change" = 1 ] || [ "$restart" = 1 ]; then backup 1; else backup 0; fi
  install_files

  if [ "$start" = 0 ]; then
    section "Result"
    if [ "$OPT_NO_START" = 1 ]; then
      info "installed, and not started or restarted, as asked"
    elif [ "$CONFIGURED" = 0 ]; then
      info "installed, not started: set gpu_uuid and pearl.address in $CONFIG, check the rest of it"
      info "(docs/configuration.md), and run this script again"
    else
      info "installed, not started: $pre_fails pre-check(s) failed. Fix them in $CONFIG or on the"
      info "host, and run this script again"
    fi
    [ "$pre_fails" -eq 0 ] || exit 1
    exit 0
  fi

  section "Start"
  if [ "$was_running" = 1 ] && [ "$CHANGED" = 0 ] && [ "$OPT_RESTART" = 0 ]; then
    ok "nothing changed: the running scheduler is left alone"
    info "after an edit of $CONFIG, run this script with --restart"
  else
    if service_start; then
      if [ "$was_running" = 1 ]; then ok "restarted"; else ok "started"; fi
    else
      fail "could not start the scheduler: $(log_hint)"
    fi
  fi

  post_checks
  if [ "$POST_FAILED" = 1 ] && [ "$restart" = 1 ] && [ "$CHANGED" = 1 ] && [ -n "$BACKUP" ] && [ "$OPT_NO_ROLLBACK" = 0 ]; then
    rollback
    die "the post-checks failed and the files of before were put back; the new ones were version $NEW_VERSION"
  fi
  if [ "$POST_FAILED" = 1 ]; then
    die "the post-checks failed. The scheduler was left as it is: it does not start Pearl while a health gate fails"
  fi

  next_steps
  section "Result"
  ok "flop-pearl-scheduler $NEW_VERSION is installed and healthy${BACKUP:+; backup in $BACKUP}"
  [ "$WARNS" -eq 0 ] || info "$WARNS warning(s) above"
}

main "$@"
