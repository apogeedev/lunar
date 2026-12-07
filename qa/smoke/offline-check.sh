#!/bin/sh
# Checks offline.sh on Linux in the integration image: accepted with loopback
# only, isolated or rejected when partly routed. Build the image first.
set -eu
image=${1:-lunar-integration}

# The command given to offline.sh: only loopback is up, and off-host is refused.
inside='ip -o link show up | grep -v ": lo:" && exit 1
node -e "require(\"node:net\").connect(443, \"1.1.1.1\").on(\"connect\", () => process.exit(1)).on(\"error\", () => process.exit(0))"
echo isolated'
# One destination is unreachable while the default route stays open.
partial='ip route add unreachable 192.0.2.1 && exec setpriv --reuid=runner --regid=runner --init-groups "$@"'

echo "loopback only: runs"
docker run --rm --network none "$image" qa/smoke/offline.sh sh -c "$inside"

echo "partly routed, namespaces allowed: isolated"
docker run --rm --privileged --user root "$image" sh -c "$partial" sh qa/smoke/offline.sh sh -c "$inside"

echo "partly routed, namespaces denied: rejected"
if docker run --rm --cap-add NET_ADMIN --user root "$image" sh -c "$partial" sh qa/smoke/offline.sh echo RAN-UNISOLATED; then
  echo "offline-check: ran on a routed network" >&2
  exit 1
fi
echo "offline-check: ok"
