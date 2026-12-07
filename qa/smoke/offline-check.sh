#!/bin/sh
# Checks offline.sh on Linux in the integration image: accepted with loopback
# only, isolated or rejected when partly routed. Build the image first.
set -eu
image=${1:-lunar-integration}

# The command given to offline.sh: only loopback is up, and off-host is refused.
# Any failed step fails it, including a connection attempt that merely hangs.
inside='set -e
links=$(ip -o link show up)
[ -n "$links" ]
if printf "%s\n" "$links" | grep -v ": lo:"; then exit 1; fi
node -e "const s = require(\"node:net\").connect(443, \"1.1.1.1\");
s.setTimeout(5000, () => process.exit(1));
s.on(\"connect\", () => process.exit(1));
s.on(\"error\", (e) => process.exit([\"ENETUNREACH\", \"EPERM\"].includes(e.code) ? 0 : 1));"
echo isolated'
# One destination is unreachable while the default route stays open.
partial='ip route add unreachable 192.0.2.1 && echo route-added &&
exec setpriv --reuid=runner --regid=runner --init-groups "$@"'

echo "loopback only: runs"
docker run --rm --network none "$image" qa/smoke/offline.sh sh -c "$inside"

echo "partly routed, namespaces allowed: isolated"
docker run --rm --privileged --user root "$image" sh -c "$partial" sh qa/smoke/offline.sh sh -c "$inside"

# A failing container is not enough: the route must have been set up and
# offline.sh itself must have refused.
echo "partly routed, namespaces denied: rejected"
status=0
out=$(docker run --rm --cap-add NET_ADMIN --user root "$image" sh -c "$partial" sh qa/smoke/offline.sh echo RAN-UNISOLATED 2>&1) || status=$?
printf '%s\n' "$out"
has() { printf '%s\n' "$out" | grep -qx "$1"; }
if [ "$status" -ne 1 ] || ! has route-added || ! has "offline.sh: outbound network is not blocked" || has RAN-UNISOLATED; then
  echo "offline-check: expected offline.sh to refuse (exit status $status)" >&2
  exit 1
fi
echo "offline-check: ok"
