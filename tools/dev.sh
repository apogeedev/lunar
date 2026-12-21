#!/usr/bin/env bash
# Builds Lunar with its page read from this checkout, and runs it on a board of
# its own until Ctrl-C. Works from any directory. See docs/DEVELOPMENT.md.
set -euo pipefail

usage() {
  cat >&2 <<'USAGE'
usage: tools/dev.sh web [lunar flags]   in a browser, on ~/.lunar-dev
       tools/dev.sh mac                 in the Lunar Dev app, on its own profile
USAGE
  exit 2
}

fail() {
  echo "tools/dev.sh: $*" >&2
  exit 1
}

[ $# -gt 0 ] || usage
host=$1
shift
checkout=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && /bin/pwd -P)

case $host in
  web)
    web=$checkout/cmd/lunar/web
    case $web in *\'*) fail "the checkout's path must not contain a single quote" ;; esac
    # With the caller's own tags and overlay, as in tools/build.sh.
    settings=$("$checkout/tools/relay.sh" --overlay --tags liveweb,relayassets)
    tags=${settings%%$'\n'*} overlay=${settings#*$'\n'}
    (cd -- "$checkout" && go build -tags "$tags" -overlay "$overlay" -ldflags "-X 'main.liveWebDir=$web'" -o bin/lunar-dev ./cmd/lunar)
    echo "Page from $web"
    exec "$checkout/bin/lunar-dev" "$@"
    ;;
  mac)
    [ $# -eq 0 ] || usage
    # One at a time, as they share a profile. It is left to its user to quit.
    running=$(ps -xo pid=,comm= | grep -F '/Lunar Dev.app/Contents/MacOS/Lunar' || true)
    [ -z "$running" ] || fail "Lunar Dev is already running; quit it first:"$'\n'"$running"
    "$checkout/tools/app.sh" --variant dev
    # Not through open(1), so that errors show here and Ctrl-C quits it.
    exec "$checkout/bin/Lunar Dev.app/Contents/MacOS/Lunar"
    ;;
  *) usage ;;
esac
