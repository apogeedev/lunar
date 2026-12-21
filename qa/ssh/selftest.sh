#!/bin/bash
# Checks the SSH lab end to end on a lab directory of its own, then removes it:
# on success, on failure and on interrupt. See README.md.
#
#   selftest.sh [--platform linux/amd64|linux/arm64] [--skip-cleanup-cases] [--skip-stubtest]
#
# First runs stubtest.sh (no Docker engine needed). Hosts: "main" (Debian,
# fixtures), "ubuntu" (Ubuntu, fixtures, on an IPv6 network), "empty" (Debian,
# fresh account). The cleanup cases rerun this script in a child that fails on
# purpose and one that is interrupted, and check nothing is left.
# LAB_SELFTEST_MODE (fail or hang) is that child's switch; do not set it by hand.
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
LAB="$HERE/lab.sh"
platform="" cleanup_cases=1 stubtest=1
while [ $# -gt 0 ]; do
  case "$1" in
  --platform) platform=$2; shift 2 ;;
  --skip-cleanup-cases) cleanup_cases=0; shift ;;
  --skip-stubtest) stubtest=0; shift ;;
  *) echo "selftest: unknown argument $1" >&2; exit 2 ;;
  esac
done
mode=${LAB_SELFTEST_MODE:-}
started=$(date +%s)

if [ -z "$mode" ] && [ "$stubtest" = 1 ]; then
  "$HERE/stubtest.sh" || { echo "selftest: stubtest failed" >&2; exit 1; }
fi

LUNAR_SSH_LAB_DIR=$(mktemp -d /tmp/lunar-ssh-lab-selftest.XXXXXX) || exit 1
export LUNAR_SSH_LAB_DIR
dir=$LUNAR_SSH_LAB_DIR
# The selftest's own files, kept out of the lab directory.
scratch=$(mktemp -d /tmp/lunar-ssh-lab-scratch.XXXXXX) || exit 1

ok() { echo "ok - $*"; }
fail() { echo "not ok - $*" >&2; exit 1; }
alive() { case "$(ps -o stat= -p "$1" 2>/dev/null)" in "" | Z*) return 1 ;; esac; }
# Runs the program "$@" (never a shell function, which would leave its own
# children behind when stopped) for at most $1 seconds: TERM, then KILL 2 s
# later. It runs in the background so that a trapped signal is handled at once.
bounded() {
  local secs=$1 pid watcher status
  shift
  # A background job would read /dev/null and ignore SIGINT; undo both.
  exec 3<&0
  perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV or exit 127' "$@" <&3 3<&- &
  pid=$!
  exec 3<&-
  perl -e '$SIG{USR1} = sub { exit 0 }; my ($s, $p) = @ARGV; sleep $s; kill("TERM", $p) or exit; sleep 2; kill "KILL", $p' \
    "$secs" "$pid" >/dev/null 2>&1 </dev/null &
  watcher=$!
  wait "$pid"
  status=$?
  kill -USR1 "$watcher" 2>/dev/null
  wait "$watcher" 2>/dev/null
  return "$status"
}
lab() { bounded 60 "$LAB" "$@"; }
rssh() { bounded 30 "$LAB" ssh "$@"; }
# A held session in the background: a direct child, ended by SIGALRM after 30 s.
held_ssh() { perl -e '$SIG{INT} = "DEFAULT"; alarm 30; exec @ARGV' "$LAB" ssh "$@" & }
eq() { [ "$2" = "$3" ] || fail "$1: got [$2], want [$3]"; ok "$1"; }
# key=value pairs of the lines whose first word matches $1, sorted, on one line.
fields() { awk -v re="^($1)\$" '$1 ~ re { print $1 "=" $2 }' | sort | tr '\n' ' '; }
leftovers() {
  # Prints what a lab directory left behind: its containers and the directory.
  local id
  id=$(cat "$1/.lunar-ssh-lab" 2>/dev/null) || id=$(cat "$1.id" 2>/dev/null) || id=""
  [ -z "$id" ] || docker ps -aq --filter "label=lunar.ssh-lab=$id"
  [ ! -e "$1" ] || echo "$1"
}

cleanup() {
  local status=$? jobs_left still p n id
  # Bounded below; a second signal must not cut it short.
  trap '' INT TERM
  trap - EXIT
  # Stop every running step and wait for it to end before the final sweep: a
  # "lab.sh up" that is cut short waits for its docker run and removes the
  # container itself (at most CANCEL_SECS + SETTLE_SECS + a few Docker calls).
  jobs_left=$(jobs -p)
  if [ -n "$jobs_left" ]; then
    kill -TERM $jobs_left 2>/dev/null
    n=450
    while :; do
      still=""
      for p in $jobs_left; do alive "$p" && still="$still $p"; done
      [ -n "$still" ] || break
      if [ "$n" -le 0 ]; then
        echo "selftest: killing steps that did not stop:$still" >&2
        kill -KILL $still 2>/dev/null
        status=1
        break
      fi
      n=$((n - 1))
      sleep 0.2
    done
    wait 2>/dev/null
  fi
  id=$(cat "$dir/.lunar-ssh-lab" 2>/dev/null)
  bounded 90 "$LAB" down || status=1
  rm -rf "$scratch"
  if [ -n "$id" ] && [ -n "$(docker ps -aq --filter "label=lunar.ssh-lab=$id")" ]; then
    echo "selftest: containers of lab $id left behind" >&2
    status=1
  fi
  [ ! -e "$dir" ] || { echo "selftest: $dir left behind" >&2; status=1; }
  [ -n "$mode" ] || echo "selftest: cleanup done in $(($(date +%s) - started))s, exit $status" >&2
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

ssh_dir_state() { [ -d "$HOME/.ssh" ] && ls -lnT "$HOME/.ssh" 2>/dev/null || ls -ln --full-time "$HOME/.ssh" 2>/dev/null; }
before_ssh=$(ssh_dir_state)

up() { bounded 1000 "$LAB" up ${platform:+--platform "$platform"} "$@" || fail "up $*"; }

# The cleanup children: make one host, then fail or wait to be interrupted.
if [ -n "$mode" ]; then
  up --name main
  echo "$dir" >"${LAB_SELFTEST_READY:?}"
  # Lets the parent check the containers after the directory is gone.
  cat "$dir/.lunar-ssh-lab" >"$LAB_SELFTEST_READY.id"
  case "$mode" in
  fail) fail "intentional failure after startup" ;;
  hang) bounded 120 sleep 120; fail "was not interrupted" ;;
  esac
fi

echo "# docker $(docker version --format '{{.Server.Os}}/{{.Server.Arch}}'), client $(uname -sm), lab $dir"
up --name main --distro debian
up --name ubuntu --distro ubuntu --ipv6
up --name empty --distro debian --empty

for h in main ubuntu empty; do
  echo "# $h: $(rssh "$h" '. /etc/os-release; echo "$PRETTY_NAME $(uname -m) $(ssh -V 2>&1 | cut -d, -f1) $(tmux -V)"')"
done

# Client configuration: only the lab config, the alias comes from an Include,
# no agent and no forwarding.
for h in main ubuntu empty; do
  a=lunar-lab-$h
  conf=$(ssh -G -F "$dir/ssh/config" "$a")
  port=$(docker port "$(cat "$dir/hosts/$h")" 22/tcp | sed -n 's/^127\.0\.0\.1://p')
  eq "$h: alias from Include resolves to 127.0.0.1:$port" \
    "$(echo "$conf" | awk '$1=="hostname"||$1=="port"{printf "%s ", $2}')" "127.0.0.1 $port "
  eq "$h: no agent, no forwarding, pinned host key" \
    "$(echo "$conf" | fields 'identityagent|forwardagent|forwardx11|stricthostkeychecking|batchmode|hostkeyalias')" \
    "batchmode=yes forwardagent=no forwardx11=no hostkeyalias=$a identityagent=none stricthostkeychecking=true "
  eq "$h: only the lab key, no proxy" \
    "$(echo "$conf" | fields 'identityfile|proxycommand|identitiesonly')" \
    "identitiesonly=yes identityfile=$dir/ssh/id_ed25519 "
  eq "$h: published on loopback only" \
    "$(docker port "$(cat "$dir/hosts/$h")" | sed 's/:[0-9]*$//' | sort -u)" "22/tcp -> 127.0.0.1"
done
# A destination that is not a host of this lab never reaches the network, even
# while hosts are up (stubtest.sh covers more names offline).
for d in lunar-lab-missing 127.0.0.1; do
  bounded 30 env -u SSH_AUTH_SOCK /usr/bin/ssh -F "$dir/ssh/config" "$d" true 2>"$scratch/unknown.log" &&
    fail "$d: connected"
  grep -q "is not a host of this SSH lab" "$scratch/unknown.log" || fail "$d: not rejected locally: $(cat "$scratch/unknown.log")"
  ok "$d: rejected locally"
done

# The wrappers put plain "ssh" on PATH with the lab config, even with an agent
# socket in the environment.
eq "PATH wrapper runs a non-interactive command, no agent forwarded" \
  "$(eval "$(lab env)"; SSH_AUTH_SOCK=/nonexistent bounded 30 ssh lunar-lab-main 'echo "$(whoami) $HOME ${SSH_AUTH_SOCK:-noagent} $([ -t 0 ] && echo tty || echo notty)"')" \
  "lunar /home/lunar noagent notty"
eq "remote exit status is passed back" "$(rssh main 'exit 7'; echo $?)" 7

# Exercise the SSH guide's batch and directory checks with the pinned lab key.
rssh main -o BatchMode=yes true || fail "guide: batch connection"
rssh main 'test -d "$HOME/work/beta folder" && test -x "$HOME/work/beta folder"' ||
  fail "guide: directory with a space is not accessible"
if rssh empty 'test -d "$HOME/work/beta folder" && test -x "$HOME/work/beta folder"'; then
  fail "guide: missing directory passed the access check"
fi
rssh main 'command -v tmux' >/dev/null || fail "guide: tmux missing from noninteractive PATH"
ok "guide: batch connection, valid and missing directories, noninteractive PATH"

# Authentication: only the lab's key, only the lab user.
# IdentityFile adds up across config sources, so the stranger's attempt uses no
# config at all.
ssh-keygen -q -t ed25519 -N '' -f "$scratch/stranger" </dev/null || fail "ssh-keygen"
main_port=$(sed -n 's/^  Port //p' "$dir/ssh/config.d/main.conf")
bounded 30 env -u SSH_AUTH_SOCK /usr/bin/ssh -v -F /dev/null -i "$scratch/stranger" -o IdentitiesOnly=yes \
  -o IdentityAgent=none -o BatchMode=yes -o UserKnownHostsFile="$dir/ssh/known_hosts" \
  -o HostKeyAlias=lunar-lab-main -p "$main_port" lunar@127.0.0.1 true >"$scratch/stranger.log" 2>&1 </dev/null &&
  fail "a key other than the lab's was accepted"
grep -q 'Offering public key: .*stranger' "$scratch/stranger.log" || fail "stranger key was not offered"
ok "another key is refused"
eq "server offers public-key authentication only" \
  "$(sed -n 's/.*Authentications that can continue: //p' "$scratch/stranger.log" | tr -d '\r' | sort -u)" publickey
rssh main -l root true 2>/dev/null && fail "root login was accepted"
ok "root login is refused, even with the lab key"
eq "sshd: no passwords, no root, no agent or TCP forwarding" \
  "$(docker exec "$(cat "$dir/hosts/main")" sshd -T | fields 'passwordauthentication|kbdinteractiveauthentication|permitrootlogin|allowagentforwarding|allowtcpforwarding|allowusers')" \
  "allowagentforwarding=no allowtcpforwarding=no allowusers=lunar kbdinteractiveauthentication=no passwordauthentication=no permitrootlogin=no "
rssh main -o HostKeyAlias=lunar-lab-ubuntu true 2>/dev/null && fail "ubuntu's host key was accepted for main"
ok "each host has its own pinned host key"

# Writable folders, one with a space, and nothing of the fixtures on "empty".
for h in main ubuntu; do
  printf 'payload\n' | rssh "$h" 'cat > "$HOME/work/beta folder/upload.txt" && touch "$HOME/work/alpha/x" &&
    cat "$HOME/work/beta folder/upload.txt"' >"$scratch/got" || fail "$h: write to work folders"
  eq "$h: both work folders writable, one with a space" "$(cat "$scratch/got")" payload
done
# Under Rosetta emulation the account also holds ~/.cache/rosetta.
eq "empty: fresh account with no work folders" \
  "$(rssh empty 'ls -A "$HOME" | grep -vx .cache | tr "\n" " "; command -v tmux lab-agent | wc -l')" \
  ".bash_logout .bashrc .profile .ssh 2"

# No outbound network from the host. Both blocks are in place on every host,
# and a connection to a documentation address, made in a working SSH session,
# is refused at once instead of hanging. Without the rules it hangs (timeout
# exits 124): see README.md. "ubuntu" has an IPv6 route out, so its IPv6 probe
# would leave the host but for the block.
probe() { # host address: prints the probe's error and exit status
  rssh "$1" "timeout 3 bash -c 'exec 3<>/dev/tcp/$2/443' 2>&1 | sed 's/.*: //' | sort -u; echo \"rc=\${PIPESTATUS[0]}\""
}
for h in main ubuntu empty; do
  eq "$h: outbound IPv4 and IPv6 rejected by firewall rules" \
    "$(docker exec "$(cat "$dir/hosts/$h")" sh -c 'iptables -S OUTPUT; ip6tables -S OUTPUT' | grep -c -- '^-A OUTPUT -j REJECT')" 2
  eq "$h: outbound IPv4 connection refused at once" "$(probe "$h" 192.0.2.1 | tr '\n' ' ')" "Connection refused rc=1 "
done
rssh ubuntu 'ip -6 route get 2001:db8::1' >/dev/null || fail "ubuntu: no IPv6 route to test against"
ok "ubuntu: has an IPv6 route out"
eq "ubuntu: outbound IPv6 connection refused at once" "$(probe ubuntu 2001:db8::1 | tr '\n' ' ')" "Connection refused rc=1 "

# Real tmux: two namespaces (one per local profile) side by side, each running
# the fixture agent in a different work folder.
start_agents='
  tmux -L lunar-one new-session -d -s run -c "$HOME/work/beta folder" "lab-agent --name one --lines 12 --delay 0.25" &&
  tmux -L lunar-two new-session -d -s run -c "$HOME/work/alpha" "lab-agent --name two"'
pane() { rssh "$1" "tmux -L $2 capture-pane -p -J -S - -t run"; }
until_pane() { # host socket text: waits up to 15s for text in the pane
  local i=0
  while ! pane "$1" "$2" | grep -qF "$3"; do
    i=$((i + 1))
    [ "$i" -lt 30 ] || { pane "$1" "$2" >&2; fail "$1: [$3] not in $2"; }
    sleep 0.5
  done
}
for h in main ubuntu; do
  rssh "$h" "$start_agents" || fail "$h: start tmux agents"
  until_pane "$h" lunar-one "one ready pid="
  until_pane "$h" lunar-one "cwd=/home/lunar/work/beta folder"
  until_pane "$h" lunar-two "cwd=/home/lunar/work/alpha"
  ok "$h: fixture agents run in two tmux namespaces"
done

# Disconnect: SSH sessions die, the agent keeps writing, a new login sees it.
held_ssh main 'sleep 60' 2>/dev/null
held=$!
sleep 1
rssh main "tmux -L lunar-one send-keys -t run 'during disconnect' Enter" || fail "send-keys"
lab disconnect main
t=$(date +%s)
wait "$held"
eq "disconnect ends open sessions (exit 255)" "$?" 255
[ $(($(date +%s) - t)) -le 5 ] || fail "session took over 5s to end"
until_pane main lunar-one "turn=1 done"
eq "tmux agent finished its turn while disconnected" \
  "$(pane main lunar-one | grep -c 'turn=1 line=')" 12

# Partition: packets are dropped, so an open session only notices through
# keepalives and a new one times out; lifting it restores both.
held_ssh main -o ServerAliveInterval=1 -o ServerAliveCountMax=2 'sleep 60' 2>/dev/null
held=$!
sleep 1
lab partition main on || fail "partition on"
t=$(date +%s)
wait "$held"
eq "partition ends the open session through keepalive (exit 255)" "$?" 255
[ $(($(date +%s) - t)) -le 10 ] || fail "keepalive took over 10s"
rssh main -o ConnectTimeout=3 true 2>/dev/null && fail "login worked through the partition"
ok "new login times out during the partition"
lab partition main off || fail "partition off"
rssh main "tmux -L lunar-one has-session -t run" || fail "tmux gone after partition"
ok "login works again after the partition, tmux kept"

# Host restart: every process and /tmp go, the home and host key stay.
key_before=$(cat "$dir/ssh/known_hosts")
bounded 120 "$LAB" restart main || fail "restart"
eq "restart clears tmux and /tmp, keeps the home" \
  "$(rssh main 'ls -A /tmp | wc -l; cat "$HOME/work/beta folder/upload.txt"' | tr '\n' ' ')" "0 payload "
rssh main 'tmux -L lunar-one has-session -t run' 2>/dev/null && fail "tmux survived a restart"
eq "host key unchanged across restart" "$(cat "$dir/ssh/known_hosts")" "$key_before"
rssh ubuntu "tmux -L lunar-two has-session -t run" || fail "restarting main touched ubuntu"
ok "other hosts unaffected by the restart"

[ "$(ssh_dir_state)" = "$before_ssh" ] || fail "~/.ssh changed during the run"
ok "~/.ssh untouched"

if [ "$cleanup_cases" = 1 ]; then
  for case in fail hang; do
    ready=$(mktemp /tmp/lunar-ssh-lab-ready.XXXXXX) && : >"$ready"
    # Job control gives the child its own process group, so SIGINT reaches it
    # (and its docker and ssh children) as a Ctrl-C would.
    # bash cannot trap a signal ignored when it starts, as SIGINT is for a job
    # started in the background by a script, so the child gets it back first.
    set -m
    LAB_SELFTEST_MODE=$case LAB_SELFTEST_READY=$ready perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV or exit 127' \
      "$0" ${platform:+--platform "$platform"} >/dev/null 2>&1 &
    child=$!
    set +m
    i=0
    until [ -s "$ready.id" ]; do
      i=$((i + 1))
      if [ "$i" -ge 240 ] || ! kill -0 "$child" 2>/dev/null; then break; fi
      sleep 0.5
    done
    child_dir=$(cat "$ready")
    [ -n "$child_dir" ] || fail "$case child did not start"
    [ -s "$ready.id" ] || fail "$case child did not report its lab"
    [ "$case" = hang ] && kill -INT -- "-$child"
    t=$(date +%s)
    wait "$child"
    status=$?
    cp "$ready.id" "$child_dir.id" 2>/dev/null
    left=$(leftovers "$child_dir")
    rm -f "$ready" "$ready.id" "$child_dir.id"
    [ -z "$left" ] || fail "$case: left behind: $left"
    case "$case" in
    fail) eq "intentional failure exits 1 and removes everything" "$status" 1 ;;
    hang) eq "SIGINT exits 130 and removes everything" "$status" 130 ;;
    esac
    [ $(($(date +%s) - t)) -le 30 ] || fail "$case: cleanup took over 30s"
  done
fi

echo "selftest: all checks passed in $(($(date +%s) - started))s"
