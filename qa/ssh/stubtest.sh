#!/bin/bash
# Checks of lab.sh and selftest.sh that need no Docker engine: a stub "docker"
# on PATH stands in for it, so that a stalled Docker call or an interrupt
# during startup happens at a known moment. It never opens an SSH connection
# to anything but its own refusal. See README.md.
#
#   stubtest.sh
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
LAB="$HERE/lab.sh"
started=$(date +%s)
work=$(mktemp -d /tmp/lunar-ssh-lab-stubtest.XXXXXX) || exit 1
trap 'rm -rf "$work"' EXIT

ok() { echo "ok - $*"; }
fail() { echo "not ok - $*" >&2; exit 1; }
eq() { [ "$2" = "$3" ] || fail "$1: got [$2], want [$3]"; ok "$1"; }
alive() { case "$(ps -o stat= -p "$1" 2>/dev/null)" in "" | Z*) return 1 ;; esac; }
# Waits up to $1 seconds for file $2.
wait_file() {
  local n=$(($1 * 10))
  until [ -e "$2" ]; do
    [ "$n" -gt 0 ] || return 1
    n=$((n - 1))
    sleep 0.1
  done
}
# Waits up to $1 seconds for pid $2 to end; its status is then in $STATUS.
reap() {
  local n=$(($1 * 10))
  while alive "$2"; do
    [ "$n" -gt 0 ] || { kill -KILL "$2" 2>/dev/null; wait "$2" 2>/dev/null; return 1; }
    n=$((n - 1))
    sleep 0.1
  done
  wait "$2"
  STATUS=$?
}

# The stub. Containers are files in $STUB_STATE. "run" hands creation to an
# "engine" process in a session of its own, which creates the container after
# STUB_RUN_DELAY seconds whatever happens to the client, as a real engine
# finishes a request whose client is gone. STUB_HANG names a subcommand
# (run, exec, ps, ...) that stalls and ignores SIGTERM.
mkdir "$work/bin"
cat >"$work/bin/docker" <<'EOF'
#!/bin/bash
state=${STUB_STATE:?}
echo "$*" >>"$state/calls"
if [ "${STUB_HANG:-}" = "$1" ]; then
  trap '' TERM
  exec sleep 3600
fi
labels_match() { # file filter
  case "$2" in
  label=*=*) grep -qxF "${2#label=}" "$1" ;;
  label=*) grep -q "^${2#label=}=" "$1" ;;
  name=*) n=${2#name=^/}; n=${n%\$}; [ "$(basename "$1")" = "c.$n" ] ;;
  *) return 0 ;;
  esac
}
case "$1" in
version) echo linux/stub ;;
image | build | network) ;;
run)
  shift
  name="" labels=""
  while [ $# -gt 1 ]; do
    case "$1" in
    --name) name=$2; shift 2 ;;
    --label) labels="$labels$2"$'\n'; shift 2 ;;
    -d | --init) shift ;;
    -*) shift 2 ;;
    *) shift ;;
    esac
  done
  : >"$state/run-started"
  perl -e 'use POSIX; POSIX::setsid(); exec @ARGV' sh -c \
    'echo $$ > "$1.engine"; sleep "$2"; printf "%s" "$3" > "$1.tmp" && mv "$1.tmp" "$1"; rm -f "$1.engine"' \
    _ "$state/c.$name" "${STUB_RUN_DELAY:-0}" "$labels" &
  wait $!
  echo "id-$name"
  ;;
ps)
  shift
  filter="" format=""
  while [ $# -gt 0 ]; do
    case "$1" in
    --filter) filter=$2; shift 2 ;;
    --format) format=$2; shift 2 ;;
    *) shift ;;
    esac
  done
  for f in "$state"/c.*; do
    case "$f" in *.tmp | *.engine) continue ;; esac
    [ -f "$f" ] && labels_match "$f" "$filter" && basename "$f" | sed 's/^c\.//'
  done
  exit 0
  ;;
rm)
  shift
  for n in "$@"; do [ "$n" = -f ] || rm -f "$state/c.$n"; done
  ;;
inspect)
  shift
  for n in "$@"; do :; done
  [ -f "$state/c.$n" ] || exit 1
  echo true
  ;;
exec) case "$3" in pgrep) ;; cat) echo "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAstub" ;; esac ;;
port) echo 127.0.0.1:9 ;;
logs) echo "stub logs" ;;
*) echo "stub docker: $*" >&2; exit 1 ;;
esac
EOF
chmod 0755 "$work/bin/docker"
export PATH="$work/bin:$PATH"
new_state() { STUB_STATE=$(mktemp -d "$work/state.XXXXXX"); export STUB_STATE; }
containers() { ls "$STUB_STATE" | grep -c '^c\.[^.]*$'; }
engines() { ls "$STUB_STATE" | grep -c '\.engine$'; }

# 1. down only ever removes what a lab made.
d=$(mktemp -d "$work/caller.XXXXXX")
echo keep >"$d/unrelated"
LUNAR_SSH_LAB_DIR=$d "$LAB" down 2>"$work/err" && fail "down succeeded on a directory that is not a lab"
eq "down refuses a caller's directory that is not a lab" "$(cat "$d/unrelated")" keep
LUNAR_SSH_LAB_DIR=$d "$LAB" init 2>/dev/null && fail "init used a non-empty directory"
eq "init refuses a non-empty directory that is not a lab" "$(ls -A "$d")" unrelated
LUNAR_SSH_LAB_DIR=$work/never-made "$LAB" down || fail "down of a missing directory"
ok "down of a missing directory does nothing"

new_state
d=$(mktemp -d "$work/caller.XXXXXX")
LUNAR_SSH_LAB_DIR=$d "$LAB" init || fail "init in an empty directory"
echo keep >"$d/added-later"
LUNAR_SSH_LAB_DIR=$d "$LAB" down 2>/dev/null || fail "down of a lab"
eq "down removes only what the lab made" "$(ls -A "$d" | tr '\n' ' ')" "added-later "
d=$(mktemp -d "$work/caller.XXXXXX")
LUNAR_SSH_LAB_DIR=$d "$LAB" init || fail "init"
LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down"
[ ! -e "$d" ] || fail "an empty lab directory was kept"
ok "down removes a lab directory that holds only the lab"

# A half-made lab (marker only, as after an interrupted init) is finished by
# the next init and removed by down.
d=$(mktemp -d "$work/caller.XXXXXX")
printf 'halfmade' >"$d/.lunar-ssh-lab"
LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down of a half-made lab"
[ ! -e "$d" ] || fail "half-made lab kept"
ok "down removes a half-made lab"

# 2. A destination that is not a host of the lab fails locally: no DNS, no
# other address, no default identity.
d=$(mktemp -d "$work/caller.XXXXXX")
LUNAR_SSH_LAB_DIR=$d "$LAB" init || fail "init"
for dest in lunar-lab-missing.invalid lunar-lab-main example.com 192.0.2.1 127.0.0.1 ::1; do
  conf=$(/usr/bin/ssh -G -F "$d/ssh/config" "$dest" 2>&1) || fail "ssh -G $dest: $conf"
  eq "$dest: -G gives the refusal as proxy and only the lab key" \
    "$(echo "$conf" | awk '$1 == "proxycommand" || $1 == "identityfile" { print $1 "=" $2 }' | sort | tr '\n' ' ')" \
    "identityfile=$d/ssh/id_ed25519 proxycommand=$d/ssh/reject "
  for how in config wrapper; do
    if [ "$how" = config ]; then
      env -u SSH_AUTH_SOCK /usr/bin/ssh -vvv -F "$d/ssh/config" "$dest" true </dev/null >"$work/out" 2>&1
    else
      SSH_AUTH_SOCK=/nonexistent "$d/bin/ssh" -vvv "$dest" true </dev/null >"$work/out" 2>&1
    fi
    status=$?
    [ "$status" = 255 ] || fail "$dest via $how: exit $status, want 255"
    grep -q "is not a host of this SSH lab" "$work/out" || fail "$dest via $how: no refusal: $(cat "$work/out")"
    grep -q "Executing proxy command" "$work/out" || fail "$dest via $how: no proxy command"
    # ssh's resolve_canonicalize lines only parse an address literal; with
    # CanonicalizeHostname no and a ProxyCommand, ssh itself looks up nothing.
    if grep -Eqi "Connecting to|getaddrinfo|Offering public key|identity file [^ ]*/\.ssh/" "$work/out"; then
      fail "$dest via $how: tried the network or a default key: $(grep -Ei "Connecting to|getaddrinfo|Offering public key|identity file [^ ]*/\.ssh/" "$work/out")"
    fi
  done
  ok "$dest: refused locally through -F and the PATH wrapper"
done
LUNAR_SSH_LAB_DIR=$d "$LAB" ssh missing true 2>"$work/err" && fail "lab.sh ssh of an unknown host"
grep -q "not a host of the lab" "$work/err" || fail "lab.sh ssh: $(cat "$work/err")"
ok "lab.sh ssh refuses an unknown host"
LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down"

# 3. A stalled Docker call does not stretch the readiness bound, and the host
# is removed. docker exec ignores SIGTERM here, so it takes the KILL.
new_state
d=$(mktemp -d "$work/caller.XXXXXX")
t=$(date +%s)
STUB_HANG=exec LUNAR_SSH_LAB_READY_SECS=3 LUNAR_SSH_LAB_DIR=$d "$LAB" up --name main 2>"$work/err" &&
  fail "up succeeded with a stalled docker exec"
took=$(($(date +%s) - t))
[ "$took" -le 9 ] || fail "stalled docker exec: up took ${took}s with READY_SECS=3"
grep -q "not ready in 3s" "$work/err" || fail "stalled up: $(cat "$work/err")"
eq "stalled docker exec: up gives up in ${took}s and removes its host" \
  "$(containers) $(ls "$d/hosts" | wc -l | tr -d ' ') $(ls "$d/ssh/config.d" | wc -l | tr -d ' ')" "0 0 0"
LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down"

# A stalled docker run is stopped and its host removed, and down still works.
new_state
d=$(mktemp -d "$work/caller.XXXXXX")
t=$(date +%s)
STUB_HANG=run LUNAR_SSH_LAB_DOCKER_SECS=4 LUNAR_SSH_LAB_SETTLE_SECS=1 LUNAR_SSH_LAB_DIR=$d "$LAB" up --name main 2>/dev/null && fail "up with a stalled run"
took=$(($(date +%s) - t))
# DOCKER_SECS (4) for the run, 2 s to KILL it, SETTLE_SECS (1) and a margin.
[ "$took" -le 10 ] || fail "stalled docker run: up took ${took}s"
eq "stalled docker run: up gives up in ${took}s, nothing left" "$(containers) $(ls "$d/hosts" | wc -l | tr -d ' ')" "0 0"
LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down"

# An "up" killed outright (no cleanup of its own) during docker run: "down"
# keeps watching for the container its host entry names, and removes it when
# the engine creates it after down began.
new_state
d=$(mktemp -d "$work/caller.XXXXXX")
STUB_RUN_DELAY=3 LUNAR_SSH_LAB_DIR=$d "$LAB" up --name main >/dev/null 2>&1 &
pid=$!
wait_file 30 "$STUB_STATE/run-started" || fail "docker run never started"
kill -KILL "$pid"
wait "$pid" 2>/dev/null
[ "$(containers)" = 0 ] || fail "container created too early for this case"
LUNAR_SSH_LAB_SETTLE_SECS=5 LUNAR_SSH_LAB_DIR=$d "$LAB" down || fail "down after a killed up"
sleep 1
eq "down after a killed up removes a container created during down" "$(containers) $(engines) $([ -e "$d" ] && echo kept || echo gone)" "0 0 gone"

# 4. Interrupts during startup, while docker run is in flight and the engine
# has not created the container yet (STUB_RUN_DELAY=5).
interrupt_case() { # how want: how is term-lab, term-selftest or int-group; want the exit status
  local how=$1 want=$2 pid t d child_dir
  new_state
  rm -f "$STUB_STATE/run-started"
  d=$(mktemp -d "$work/caller.XXXXXX")
  set -m
  case "$how" in
  term-lab)
    STUB_RUN_DELAY=5 LUNAR_SSH_LAB_DIR=$d perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV' \
      "$LAB" up --name main >/dev/null 2>"$work/err" &
    ;;
  *)
    : >"$work/ready"
    STUB_RUN_DELAY=5 LAB_SELFTEST_MODE=hang LAB_SELFTEST_READY=$work/ready \
      perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV' "$HERE/selftest.sh" >/dev/null 2>"$work/err" &
    ;;
  esac
  pid=$!
  set +m
  wait_file 30 "$STUB_STATE/run-started" || fail "$how: docker run never started: $(cat "$work/err")"
  sleep 1
  t=$(date +%s)
  case "$how" in
  term-lab | term-selftest) kill -TERM "$pid" ;;
  int-group) kill -INT -- "-$pid" ;;
  esac
  reap 90 "$pid" || fail "$how: did not exit within 90s"
  [ "$STATUS" = "$want" ] || fail "$how: exit $STATUS, want $want: $(cat "$work/err")"
  # When it exits nothing of the lab may run or appear later.
  [ "$(containers)" = 0 ] || fail "$how: container left at exit"
  sleep 6
  [ "$(containers) $(engines)" = "0 0" ] || fail "$how: container appeared after exit"
  # The lab directory the run was for, from the labels docker run was given.
  child_dir=$(grep -o 'lunar.ssh-lab.dir=[^ ]*' "$STUB_STATE/calls" | head -n 1 | cut -d= -f2)
  [ -n "$child_dir" ] || fail "$how: no lab directory in the run"
  case "$how" in
  term-lab) [ -z "$(ls "$child_dir/hosts")" ] || fail "$how: host entry kept" ;;
  *) [ ! -e "$child_dir" ] || fail "$how: $child_dir left behind" ;;
  esac
  ok "$how during docker run: exit $want after $(($(date +%s) - t - 6))s, no container then or later"
}
interrupt_case term-lab 143
interrupt_case term-selftest 143
interrupt_case int-group 130

echo "stubtest: all checks passed in $(($(date +%s) - started))s"
