#!/bin/bash
# Disposable Debian and Ubuntu SSH hosts for lunar's SSH-target QA, reachable
# only on 127.0.0.1, with credentials made at run time. See README.md.
#
#   lab.sh init                     make the lab directory only (no Docker call)
#   lab.sh up [--name NAME] [--distro debian|ubuntu] [--empty] [--ipv6] [--platform P] [--port PORT]
#   lab.sh env                      shell lines that put the lab's ssh first on PATH
#   lab.sh status
#   lab.sh ssh NAME [COMMAND...]    non-interactive unless COMMAND is empty
#   lab.sh disconnect NAME          kill the lab user's SSH sessions; tmux lives on
#   lab.sh partition NAME on|off    drop, then pass again, inbound SSH packets
#   lab.sh restart NAME             restart the host: processes and /tmp go
#   lab.sh down                     remove this lab's hosts and what it made in its directory
#   lab.sh selftest [--platform P]
#   lab.sh prune                    remove every lab host on this Docker engine
#
# State lives in $LUNAR_SSH_LAB_DIR (default /tmp/lunar-ssh-lab-<uid>). Nothing
# is written to ~/.ssh, no agent is consulted and no personal key is read.
# Written for the bash 3.2 that macOS ships.
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
LAB_DIR=${LUNAR_SSH_LAB_DIR:-/tmp/lunar-ssh-lab-$(id -u)}
READY_SECS=${LUNAR_SSH_LAB_READY_SECS:-60}    # up/restart: sshd running and a first login
BUILD_SECS=${LUNAR_SSH_LAB_BUILD_SECS:-900}   # first image build
CANCEL_SECS=${LUNAR_SSH_LAB_CANCEL_SECS:-20}  # an interrupted docker run may finish this long
SETTLE_SECS=${LUNAR_SSH_LAB_SETTLE_SECS:-5}   # watch for a container created after its client ended
DOCKER_SECS=${LUNAR_SSH_LAB_DOCKER_SECS:-30}  # any other single Docker call, docker run included
LABEL=lunar.ssh-lab
# The marker holds the lab id and is the first file made and the last removed:
# a directory without it is never written to or cleaned up.
MARK=.lunar-ssh-lab
OWNED="ready ssh bin hosts profiles"

die() { echo "lab: $*" >&2; exit 1; }
log() { echo "lab: $*" >&2; }

case "$LAB_DIR" in /*) ;; *) die "LUNAR_SSH_LAB_DIR must be an absolute path: $LAB_DIR" ;; esac
case "$LAB_DIR" in *[!A-Za-z0-9._/-]*) die "LUNAR_SSH_LAB_DIR may hold only [A-Za-z0-9._/-]: $LAB_DIR" ;; esac
LAB_DIR=${LAB_DIR%/}

# What an interrupt has to finish or undo (see on_exit).
INFLIGHT="" WATCHER="" RUNNING_RUN=0 STARTING="" RUN_OK=0
TMPF=""

# Runs the program "$@" (never a shell function) for at most $1 seconds: TERM,
# then KILL 2 s later. It runs in the background so that a trapped signal is
# handled at once; on_exit then deals with it. SIGINT is restored for it, since
# a background job of a script starts with SIGINT ignored.
bounded() {
  local secs=$1 status
  shift
  [ "$secs" -gt 0 ] 2>/dev/null || return 124
  exec 3<&0
  perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV or exit 127' "$@" <&3 3<&- &
  INFLIGHT=$!
  exec 3<&-
  perl -e '$SIG{USR1} = sub { exit 0 }; my ($s, $p) = @ARGV; sleep $s; kill("TERM", $p) or exit; sleep 2; kill "KILL", $p' \
    "$secs" "$INFLIGHT" >/dev/null 2>&1 </dev/null &
  WATCHER=$!
  wait "$INFLIGHT"
  status=$?
  kill -USR1 "$WATCHER" 2>/dev/null
  wait "$WATCHER" 2>/dev/null
  INFLIGHT="" WATCHER=""
  return "$status"
}
dk() { local secs=$1; shift; bounded "$secs" docker "$@"; }
# Like dk, with the output in $OUT. A file rather than $(...), whose subshell
# would hold a signal back until it ends.
dk_out() {
  local status
  [ -n "$TMPF" ] || TMPF=$(mktemp "${TMPDIR:-/tmp}/lunar-ssh-lab-out.XXXXXX") || die "mktemp failed"
  dk "$@" >"$TMPF"
  status=$?
  OUT=$(cat "$TMPF")
  return "$status"
}
alive() { case "$(ps -o stat= -p "$1" 2>/dev/null)" in "" | Z*) return 1 ;; esac; }
wait_gone() { # pid secs
  local n=$(($2 * 5))
  while alive "$1"; do
    [ "$n" -gt 0 ] || return 1
    n=$((n - 1))
    sleep 0.2
  done
}

on_exit() {
  local status=$?
  trap '' INT TERM
  [ -z "$WATCHER" ] || kill -USR1 "$WATCHER" 2>/dev/null
  if [ -n "$INFLIGHT" ]; then
    if [ "$RUNNING_RUN" = 1 ]; then
      # Let docker run finish, so that the container it makes exists and can
      # be removed below, rather than appear after this script is gone.
      wait_gone "$INFLIGHT" "$CANCEL_SECS" || kill -KILL "$INFLIGHT" 2>/dev/null
    else
      kill -TERM "$INFLIGHT" 2>/dev/null
      wait_gone "$INFLIGHT" 2 || kill -KILL "$INFLIGHT" 2>/dev/null
    fi
    wait "$INFLIGHT" 2>/dev/null && [ "$RUNNING_RUN" = 1 ] && RUN_OK=1
    INFLIGHT=""
  fi
  if [ -n "$STARTING" ]; then
    # A docker run that did not end well may still have its container created.
    local settle=$SETTLE_SECS
    [ "$RUN_OK" = 1 ] && settle=0
    if remove_container "$(container_of "$STARTING")" "$settle"; then
      rm -f "$LAB_DIR/hosts/$STARTING" "$LAB_DIR/ssh/config.d/$STARTING.conf"
      log "$STARTING: removed"
    else
      log "$STARTING: could not confirm its container is gone; run lab.sh down"
      status=1
    fi
  fi
  [ -z "$TMPF" ] || rm -f "$TMPF"
  exit "$status"
}
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

is_lab() { [ -f "$LAB_DIR/$MARK" ]; }
lab_id() {
  is_lab || die "no lab in $LAB_DIR (run: lab.sh up)"
  cat "$LAB_DIR/$MARK"
}
need_ready() { [ -f "$LAB_DIR/ready" ] || die "no lab in $LAB_DIR (run: lab.sh up)"; }
alias_of() { echo "lunar-lab-$1"; }
container_of() { echo "lunar-ssh-lab-$(lab_id)-$1"; }
network_of() { echo "lunar-ssh-lab-$(lab_id)-v6"; }
valid_name() { case "$1" in "" | *[!a-z0-9-]*) die "name must be [a-z0-9-]: $1" ;; esac; }
known_host() { [ -f "$LAB_DIR/hosts/$1" ] && [ -f "$LAB_DIR/ssh/config.d/$1.conf" ] || die "$1: not a host of the lab in $LAB_DIR"; }
SSH="/usr/bin/ssh"

# The lab directory: a client key made now, an ssh config that is the only one
# ssh reads (-F), and wrappers so that plain "ssh" on PATH uses it. The
# directory must be new or empty, or already a lab; a half-made lab is redone.
cmd_init() {
  [ -f "$LAB_DIR/ready" ] && return 0
  if ! is_lab; then
    if [ -e "$LAB_DIR" ] || [ -L "$LAB_DIR" ]; then
      [ -d "$LAB_DIR" ] && [ ! -L "$LAB_DIR" ] || die "$LAB_DIR exists and is not a directory"
      [ -z "$(ls -A "$LAB_DIR")" ] || die "$LAB_DIR is not empty and not a lab directory; not using it"
    fi
    (umask 077 && mkdir -p "$LAB_DIR") || die "cannot create $LAB_DIR"
    LC_ALL=C tr -dc 'a-z0-9' </dev/urandom | head -c 8 >"$LAB_DIR/$MARK.tmp" &&
      mv "$LAB_DIR/$MARK.tmp" "$LAB_DIR/$MARK" || die "cannot write $LAB_DIR/$MARK"
  fi
  local e
  for e in $OWNED; do rm -rf "${LAB_DIR:?}/$e"; done
  (umask 077 && mkdir -p "$LAB_DIR/ssh/config.d" "$LAB_DIR/bin" "$LAB_DIR/hosts" \
    "$LAB_DIR/profiles/one" "$LAB_DIR/profiles/two") || die "cannot create $LAB_DIR"
  ssh-keygen -q -t ed25519 -N '' -C lunar-ssh-lab -f "$LAB_DIR/ssh/id_ed25519" </dev/null || die "ssh-keygen failed"
  : >"$LAB_DIR/ssh/known_hosts"
  # Any destination without a host file here, a typo, a removed host or a real
  # name or address, reaches this command instead of the network.
  cat >"$LAB_DIR/ssh/reject" <<'EOF'
#!/bin/sh
echo "lab: that destination is not a host of this SSH lab; refusing to connect" >&2
exit 1
EOF
  chmod 0755 "$LAB_DIR/ssh/reject"
  cat >"$LAB_DIR/ssh/config" <<EOF
# Generated by qa/ssh/lab.sh. ssh -F reads only this file: neither ~/.ssh/config
# nor /etc/ssh/ssh_config applies. Each host's alias comes from an Include and
# sets ProxyCommand none first; every other destination gets the reject
# command, so it is never resolved or dialled. (ssh runs a ProxyCommand in the
# user's shell; it is given no host name, which that shell might expand.)
Include $LAB_DIR/ssh/config.d/*.conf

Host *
  ProxyCommand $LAB_DIR/ssh/reject
  IdentityFile $LAB_DIR/ssh/id_ed25519
  IdentitiesOnly yes
  IdentityAgent none
  BatchMode yes
  PubkeyAuthentication yes
  PasswordAuthentication no
  KbdInteractiveAuthentication no
  GSSAPIAuthentication no
  CanonicalizeHostname no
  ForwardAgent no
  ForwardX11 no
  StrictHostKeyChecking yes
  UserKnownHostsFile $LAB_DIR/ssh/known_hosts
  GlobalKnownHostsFile /dev/null
  UpdateHostKeys no
  CheckHostIP no
  ConnectTimeout 10
  LogLevel ERROR
EOF
  local tool
  for tool in ssh scp sftp; do
    printf '#!/bin/sh\n# The lab'"'"'s %s: lab config only, no agent.\nunset SSH_AUTH_SOCK\nexec /usr/bin/%s -F %s "$@"\n' \
      "$tool" "$tool" "$LAB_DIR/ssh/config" >"$LAB_DIR/bin/$tool"
    chmod 0755 "$LAB_DIR/bin/$tool"
  done
  : >"$LAB_DIR/ready"
}

# The tag carries a hash of the build context, so that a changed Dockerfile or
# entrypoint gets a new image rather than a stale one.
CONTEXT_HASH=$(cd "$HERE" && cat Dockerfile entrypoint.sh sshd_config lab-agent | shasum | cut -c1-10)
image_of() { echo "lunar-ssh-lab:$1${2:+-$(echo "$2" | tr '/' '-')}-$CONTEXT_HASH"; }

build_image() {
  local distro=$1 platform=$2 base
  case "$distro" in
  debian) base=debian:bookworm-slim ;;
  ubuntu) base=ubuntu:24.04 ;;
  *) die "unknown distro $distro (debian or ubuntu)" ;;
  esac
  log "building $(image_of "$distro" "$platform") from $base (at most ${BUILD_SECS}s)"
  dk "$BUILD_SECS" build -q ${platform:+--platform "$platform"} --build-arg BASE="$base" \
    -t "$(image_of "$distro" "$platform")" "$HERE" >/dev/null || die "image build failed"
}

write_host_config() {
  local name=$1 port=$2
  cat >"$LAB_DIR/ssh/config.d/$name.conf.tmp" <<EOF
Host $(alias_of "$name")
  ProxyCommand none
  HostName 127.0.0.1
  Port $port
  User lunar
  HostKeyAlias $(alias_of "$name")
EOF
  mv "$LAB_DIR/ssh/config.d/$name.conf.tmp" "$LAB_DIR/ssh/config.d/$name.conf"
}

# Seconds left before DEADLINE, in LEFT; dies when there are none.
remaining() {
  LEFT=$((DEADLINE - $(date +%s)))
  [ "$LEFT" -gt 0 ] || die "$1: not ready in ${READY_SECS}s"
}
upto() { if [ "$LEFT" -lt "$1" ]; then echo "$LEFT"; else echo "$1"; fi; }

# Waits until sshd runs, pins its host key (or checks it is unchanged), and a
# login works; sets PORT. Every step, Docker calls included, fits in
# READY_SECS (plus at most 2 s to stop a step that overruns).
wait_ready() {
  local name=$1 c key pinned
  c=$(container_of "$name")
  DEADLINE=$(($(date +%s) + READY_SECS))
  while :; do
    remaining "$name"
    dk_out "$LEFT" inspect -f '{{.State.Running}}' "$c" 2>/dev/null
    if [ "$OUT" != true ]; then
      remaining "$name"
      dk "$(upto 10)" logs "$c" 2>&1 | tail -n 20 >&2
      die "$name: container is not running"
    fi
    remaining "$name"
    dk "$LEFT" exec "$c" pgrep -x sshd >/dev/null 2>&1 && break
    sleep 0.5
  done
  remaining "$name"
  dk_out "$LEFT" port "$c" 22/tcp 2>/dev/null
  PORT=$(echo "$OUT" | sed -n 's/^127\.0\.0\.1:\([0-9][0-9]*\)$/\1/p' | head -n 1)
  [ -n "$PORT" ] || die "$name: no loopback port published"
  remaining "$name"
  dk_out "$LEFT" exec "$c" cat /etc/ssh/ssh_host_ed25519_key.pub
  key=$(echo "$OUT" | awk '{print $1, $2}')
  [ -n "$key" ] || die "$name: no host key"
  pinned=$(grep "^$(alias_of "$name") " "$LAB_DIR/ssh/known_hosts" | cut -d' ' -f2-)
  if [ -z "$pinned" ]; then
    echo "$(alias_of "$name") $key" >>"$LAB_DIR/ssh/known_hosts"
  elif [ "$pinned" != "$key" ]; then
    die "$name: host key changed"
  fi
  write_host_config "$name" "$PORT"
  while :; do
    remaining "$name"
    bounded "$(upto 15)" env -u SSH_AUTH_SOCK "$SSH" -F "$LAB_DIR/ssh/config" "$(alias_of "$name")" true \
      </dev/null 2>/dev/null && break
    sleep 0.5
  done
}

# An IPv6 network of this lab's own, so that a host has an IPv6 route out and
# the entrypoint's IPv6 block is what stops it.
ensure_network() {
  local net
  net=$(network_of)
  dk "$DOCKER_SECS" network inspect "$net" >/dev/null 2>&1 && return 0
  dk "$DOCKER_SECS" network create --ipv6 --subnet "fd6c:$(od -An -N2 -tx2 /dev/urandom | tr -d ' '):1ab::/64" \
    --label "$LABEL=$(lab_id)" "$net" >/dev/null || die "cannot create IPv6 network $net"
}

cmd_up() {
  local name=main distro=debian empty=0 platform="" ipv6=0 c net="" port=""
  while [ $# -gt 0 ]; do
    case "$1" in
    --name) name=$2; shift 2 ;;
    --distro) distro=$2; shift 2 ;;
    --empty) empty=1; shift ;;
    --ipv6) ipv6=1; shift ;;
    --platform) platform=$2; shift 2 ;;
    --port)
      port=${2:-}
      [[ "$port" =~ ^[1-9][0-9]{3,4}$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] ||
        die "up: --port needs a loopback port between 1024 and 65535"
      shift 2 ;;
    *) die "up: unknown argument $1" ;;
    esac
  done
  valid_name "$name"
  command -v docker >/dev/null || die "docker is not installed"
  cmd_init
  c=$(container_of "$name")
  [ ! -f "$LAB_DIR/hosts/$name" ] || die "$name: already up (lab.sh down first)"
  dk "$DOCKER_SECS" inspect --type container "$c" >/dev/null 2>&1 && die "$name: already up (lab.sh down first)"
  dk "$DOCKER_SECS" image inspect "$(image_of "$distro" "$platform")" >/dev/null 2>&1 || build_image "$distro" "$platform"
  if [ "$ipv6" = 1 ]; then ensure_network; net="--network $(network_of)"; fi
  # From here an interrupt or failure removes the host (on_exit).
  STARTING=$name
  echo "$c" >"$LAB_DIR/hosts/$name"
  RUNNING_RUN=1
  dk "$DOCKER_SECS" run -d --name "$c" --hostname "$(alias_of "$name")" \
    --label "$LABEL=$(lab_id)" --label "$LABEL.name=$name" --label "$LABEL.dir=$LAB_DIR" \
    --init --cap-add NET_ADMIN \
    --tmpfs /tmp:rw,exec,nosuid,nodev,mode=1777 --tmpfs /run:rw,nosuid,nodev,mode=0755 \
    -p "127.0.0.1:$port:22" $net \
    -e LAB_AUTHORIZED_KEY="$(cat "$LAB_DIR/ssh/id_ed25519.pub")" -e LAB_FIXTURES=$((1 - empty)) \
    ${platform:+--platform "$platform"} "$(image_of "$distro" "$platform")" >/dev/null
  local status=$?
  RUNNING_RUN=0
  [ "$status" = 0 ] || die "$name: docker run failed"
  RUN_OK=1
  wait_ready "$name"
  STARTING=""
  log "$name up: ssh $(alias_of "$name") ($distro, 127.0.0.1:$PORT)"
}

cmd_env() {
  need_ready
  echo "export LUNAR_SSH_LAB_DIR='$LAB_DIR'"
  echo "export LUNAR_SSH_LAB_CONFIG='$LAB_DIR/ssh/config'"
  echo "export PATH='$LAB_DIR/bin':\"\$PATH\""
  echo "unset SSH_AUTH_SOCK"
}

cmd_status() {
  is_lab || { echo "no lab in $LAB_DIR"; return 0; }
  echo "lab $(lab_id) in $LAB_DIR"
  dk "$DOCKER_SECS" ps -a --filter "label=$LABEL=$(lab_id)" \
    --format "{{.Label \"$LABEL.name\"}}\t{{.Status}}\t{{.Ports}}\t{{.Image}}"
}

cmd_ssh() {
  [ $# -ge 1 ] || die "ssh: NAME required"
  need_ready
  known_host "$1"
  local name=$1
  shift
  unset SSH_AUTH_SOCK
  trap - EXIT INT TERM
  exec "$SSH" -F "$LAB_DIR/ssh/config" "$(alias_of "$name")" "$@"
}

cmd_disconnect() {
  [ $# -eq 1 ] || die "disconnect: NAME required"
  known_host "$1"
  # sshd's per-connection processes run as the lab user (sshd, or sshd-session
  # in OpenSSH 9.8 and later); tmux servers are detached and are not touched.
  dk "$DOCKER_SECS" exec "$(container_of "$1")" pkill -KILL -u lunar -x 'sshd|sshd-session'
  [ $? -le 1 ] || die "$1: disconnect failed"
}

cmd_partition() {
  [ $# -eq 2 ] || die "partition: NAME on|off"
  known_host "$1"
  local c rule="INPUT -p tcp --dport 22 -j DROP"
  c=$(container_of "$1")
  case "$2" in
  on) dk "$DOCKER_SECS" exec "$c" sh -c "iptables -C $rule 2>/dev/null || iptables -I $rule" ;;
  off) dk "$DOCKER_SECS" exec "$c" sh -c "while iptables -D $rule 2>/dev/null; do :; done" ;;
  *) die "partition: on or off" ;;
  esac
}

cmd_restart() {
  [ $# -eq 1 ] || die "restart: NAME required"
  known_host "$1"
  dk "$DOCKER_SECS" restart -t 2 "$(container_of "$1")" >/dev/null || die "$1: restart failed"
  wait_ready "$1"
  log "$1 restarted on 127.0.0.1:$PORT"
}

# Removes container $1, then for $2 seconds keeps checking that it has not been
# created after all (a docker run whose client ended before the engine did).
# Fails if Docker cannot be asked.
remove_container() {
  local c=$1 end=$(($(date +%s) + $2)) give_up=$(($(date +%s) + $2 + 60))
  while :; do
    dk_out "$DOCKER_SECS" ps -aq --filter "name=^/$c\$" || { [ "$(date +%s)" -lt "$give_up" ] || return 1; sleep 1; continue; }
    if [ -n "$OUT" ]; then
      dk "$DOCKER_SECS" rm -f "$c" >/dev/null 2>&1
      continue
    fi
    [ "$(date +%s)" -lt "$end" ] || return 0
    sleep 0.5
  done
}

# Removes every container and network carrying label $1. Fails if Docker
# cannot be asked or something is left.
remove_label() {
  local ids
  dk_out "$DOCKER_SECS" ps -a --filter "label=$1" --format '{{.Names}}' || return 1
  REMOVED=$OUT
  dk_out "$DOCKER_SECS" ps -aq --filter "label=$1" || return 1
  ids=$OUT
  [ -z "$ids" ] || dk "$DOCKER_SECS" rm -f $ids >/dev/null || return 1
  dk_out "$DOCKER_SECS" network ls -q --filter "label=$1" || return 1
  ids=$OUT
  [ -z "$ids" ] || dk "$DOCKER_SECS" network rm $ids >/dev/null || return 1
  dk_out "$DOCKER_SECS" ps -aq --filter "label=$1" || return 1
  [ -z "$OUT" ]
}

# Removes the hosts, then what the lab made in its directory, and the directory
# itself only if nothing else is in it. A directory that is not a lab is left
# alone. If Docker cannot be reached, everything is kept for another "down".
cmd_down() {
  [ -e "$LAB_DIR" ] || return 0
  is_lab || die "$LAB_DIR is not a lab directory (no $MARK); nothing removed"
  local id f c
  id=$(lab_id)
  remove_label "$LABEL=$id" || die "cannot remove the hosts; $LAB_DIR kept, run down again"
  # A host whose start was cut short (its container was not there to remove)
  # may get its container late.
  for f in "$LAB_DIR"/hosts/*; do
    [ -f "$f" ] || continue
    c=$(cat "$f")
    case "$c" in "lunar-ssh-lab-$id-"*) ;; *) continue ;; esac
    echo "$REMOVED" | grep -qxF "$c" && continue
    remove_container "$c" "$SETTLE_SECS" || die "cannot remove $c; $LAB_DIR kept, run down again"
  done
  for f in $OWNED; do rm -rf "${LAB_DIR:?}/$f"; done
  rm -f "$LAB_DIR/$MARK.tmp" "$LAB_DIR/$MARK"
  rmdir "$LAB_DIR" 2>/dev/null || log "kept $LAB_DIR: it holds files the lab did not make"
  return 0
}

# Every lab on this engine. A lab directory it can find from a container's
# labels loses that host's alias, so the alias fails at once afterwards.
cmd_prune() {
  local name dir
  dk_out "$DOCKER_SECS" ps -a --filter "label=$LABEL" \
    --format "{{.Label \"$LABEL.name\"}} {{.Label \"$LABEL.dir\"}} {{.Label \"$LABEL\"}}" || die "docker unreachable"
  echo "$OUT" | while read -r name dir id; do
    [ -n "$dir" ] && [ -f "$dir/$MARK" ] && [ "$(cat "$dir/$MARK")" = "$id" ] || continue
    rm -f "$dir/ssh/config.d/$name.conf" "$dir/hosts/$name"
  done
  remove_label "$LABEL"
}

case "${1:-}" in
init | up | env | status | ssh | disconnect | partition | restart | down | prune) cmd=$1; shift; "cmd_$cmd" "$@" ;;
selftest) shift; trap - EXIT; exec "$HERE/selftest.sh" "$@" ;;
*) sed -n '2,17p' "$0" >&2; exit 2 ;;
esac
