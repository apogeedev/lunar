#!/usr/bin/env bash
# Builds the Linux relays that Lunar carries, once per change of their source, and
# prints the directory of the finished bundle. Needs only Go, on macOS and Linux.
# Works from any directory. See docs/SSH_RELAY_SUPERVISOR.md.
#
#   tools/relay.sh                       build, or reuse, the bundle in bin/relay
#   tools/relay.sh --overlay             the same, but print the file for go build
#                                        -tags relayassets -overlay <file>, with
#                                        what an -overlay in GOFLAGS replaces
#   tools/relay.sh --overlay --tags <t>  first print a line with these tags and
#                                        those in GOFLAGS, for -tags
#   tools/relay.sh --dir <directory>     keep the builds there instead
#   tools/relay.sh --verify <directory>  check a bundle of this version
set -euo pipefail

checkout=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && /bin/pwd -P)
# The caller's directory, for relative arguments.
cwd=$(/bin/pwd -P)
cd -- "$checkout"
# The tool runs here, whatever this environment builds for.
host_os=$(go env GOHOSTOS) host_arch=$(go env GOHOSTARCH)
tool=$(mktemp -d)
trap 'rm -rf -- "$tool"' EXIT
GOFLAGS='' GOOS=$host_os GOARCH=$host_arch CGO_ENABLED=0 go build -buildvcs=false -o "$tool/relaybuild" ./tools/relaybuild
"$tool/relaybuild" --checkout "$checkout" --cwd "$cwd" "$@"
