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
# Nor with its other build settings, from the environment or "go env -w": they
# could break the tool, and its bytes are part of the key of a bundle. Only those
# that say where Go and modules come from and are kept apply, as in goTool. An
# empty GOFLAGS alone would not do, as go then reads the one of "go env -w".
kept=(GOTOOLCHAIN GOPATH GOMODCACHE GOCACHE GOPROXY GONOPROXY GOSUMDB GONOSUMDB GOPRIVATE GOINSECURE GOVCS GOAUTH)
values=$(go env "${kept[@]}")
environment=(GOENV=off GOWORK=off GOFLAGS= GOEXPERIMENT= GOFIPS140= GO111MODULE= GOAMD64= GOARM64=)
i=0
while IFS= read -r value; do # a line for each, in order
  environment+=("${kept[i]}=$value")
  i=$((i + 1))
done <<<"$values"
env "${environment[@]}" GOOS=$host_os GOARCH=$host_arch CGO_ENABLED=0 go build -buildvcs=false -o "$tool/relaybuild" ./tools/relaybuild
# With the caller's environment, as it reads the tags and overlay in GOFLAGS.
"$tool/relaybuild" --checkout "$checkout" --cwd "$cwd" "$@"
