#!/bin/sh
# Runs "$@" with outbound network access limited to loopback, and refuses to run
# it if that cannot be shown. macOS uses sandbox-exec. Linux runs directly when
# the machine has no outbound route (e.g. docker --network none) and otherwise
# in its own network namespace.
set -eu

# Succeeds only if connecting off the machine is refused at once. 192.0.2.1 is a
# documentation address: with a route, the attempt hangs instead.
probe='const s = require("node:net").connect(443, "192.0.2.1");
s.setTimeout(2000, () => process.exit(1));
s.on("connect", () => process.exit(1));
s.on("error", (e) => process.exit(["EPERM", "ENETUNREACH"].includes(e.code) ? 0 : 1));'
guard='node -e "$0" || { echo "offline.sh: outbound network is not blocked" >&2; exit 1; }; exec "$@"'

case "$(uname -s)" in
Darwin)
  # ps is setuid, which a sandbox may not execute, so it alone runs outside.
  exec sandbox-exec -p '(version 1)
    (allow default)
    (deny network-outbound)
    (allow network-outbound (remote ip "localhost:*"))
    (allow process-exec (literal "/bin/ps") (with no-sandbox))' \
    sh -c "$guard" "$probe" "$@"
  ;;
Linux)
  if node -e "$probe"; then exec "$@"; fi
  exec unshare --user --map-root-user --net sh -c "ip link set lo up && $guard" "$probe" "$@"
  ;;
*)
  echo "offline.sh: no way to block the network on $(uname -s)" >&2
  exit 1
  ;;
esac
