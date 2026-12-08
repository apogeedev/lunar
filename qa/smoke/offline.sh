#!/bin/sh
# Runs "$@" with outbound network access limited to loopback, and refuses to run
# it if that cannot be shown. macOS uses sandbox-exec. Linux runs directly when
# loopback is the only interface that is up (e.g. docker --network none) and
# otherwise in its own network namespace.
set -eu

case "$(uname -s)" in
Darwin)
  # Succeeds only if connecting off the machine is refused at once. 192.0.2.1 is
  # a documentation address: unsandboxed, the attempt hangs instead.
  probe='const s = require("node:net").connect(443, "192.0.2.1");
s.setTimeout(2000, () => process.exit(1));
s.on("connect", () => process.exit(1));
s.on("error", (e) => process.exit(["EPERM", "ENETUNREACH"].includes(e.code) ? 0 : 1));'
  guard='node -e "$0" || { echo "offline.sh: outbound network is not blocked" >&2; exit 1; }; exec "$@"'
  # ps is setuid, which a sandbox may not execute, so it alone runs outside.
  # Of unix sockets only those of tmux servers started by the tests and by Lunar
  # itself are allowed through the sandbox.
  exec sandbox-exec -p '(version 1)
    (allow default)
    (deny network-outbound)
    (allow network-outbound (remote ip "localhost:*"))
    (allow network-outbound (remote unix-socket (path-regex #"^/private/tmp/lunar-oc-")))
    (allow network-outbound (remote unix-socket (path-regex #"^/private/tmp/lunar-it-")))
    (allow network-outbound (remote unix-socket (path-regex #"^/private/tmp/lunar-[0-9]+/")))
    (allow process-exec (literal "/bin/ps") (with no-sandbox))' \
    sh -c "$guard" "$probe" "$@"
  ;;
Linux)
  # No single failed connection shows isolation: other routes can stay open. So
  # require that no interface but loopback is up in this namespace.
  only_loopback='links=$(ip -o link show up) && [ -n "$links" ] && ! printf "%s\n" "$links" | grep -qv "^[0-9]*: lo:"'
  if sh -c "$only_loopback"; then exec "$@"; fi
  refuse="echo 'offline.sh: outbound network is not blocked' >&2; exit 1"
  unshare --user --map-root-user --net true || eval "$refuse"
  exec unshare --user --map-root-user --net sh -c "ip link set lo up && { $only_loopback; } ||
    { $refuse; }; exec \"\$@\"" sh "$@"
  ;;
*)
  echo "offline.sh: no way to block the network on $(uname -s)" >&2
  exit 1
  ;;
esac
