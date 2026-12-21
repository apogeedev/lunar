#!/usr/bin/env bash
# Builds bin/lunar in this checkout, with the Linux relays of tools/relay.sh
# inside, and, with --launch, runs it on the data in the current directory. Works from any directory. See README.md.
set -euo pipefail

usage() {
  cat >&2 <<'USAGE'
usage: tools/build.sh                         build bin/lunar
       tools/build.sh --launch [lunar flags]  build, then run Lunar

Launched Lunar keeps its data in -data, else $LUNAR_DATA, else the current
directory.
USAGE
  exit 2
}

# Whether Lunar would read a -data flag from these arguments. -addr takes the
# argument after it, whatever it looks like.
has_data_flag() {
  while [ $# -gt 0 ]; do
    case $1 in
      -data | --data | -data=* | --data=*) return 0 ;;
      -addr | --addr) shift ;;
      --) return 1 ;;
    esac
    [ $# -eq 0 ] || shift
  done
  return 1
}

refuse() {
  echo "tools/build.sh: not keeping Lunar data in $cwd: $1" >&2
  echo "Change to another directory, or pass -data <absolute path>." >&2
  exit 1
}

launch=
if [ $# -gt 0 ]; then
  [ "$1" = --launch ] || usage
  launch=1
  shift
fi

# The trailing x keeps $(...) from stripping newlines that end a directory name.
checkout=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && /bin/pwd -P && echo x)
checkout=${checkout%$'\nx'}

if [ -n "$launch" ] && [ -z "${LUNAR_DATA:-}" ] && ! has_data_flag "$@"; then
  # Not the builtin, which keeps the letter case typed in cd on macOS.
  cwd=$(/bin/pwd -P && echo x)
  cwd=${cwd%$'\nx'}
  case $cwd/ in
    "$checkout"/*) refuse "it is inside the Lunar checkout $checkout" ;;
  esac
  if [ -e .bdd/bdd.sqlite ] && [ ! -e board/db.sqlite ]; then
    refuse "it holds a bdd workspace that Lunar did not create"
  fi
  export LUNAR_DATA="$cwd"
fi

# The overlay adds the relays to the build and nothing to the checkout. Go takes
# only one, so the caller's would be ignored without a word.
case " $(go env GOFLAGS)" in
  *' -overlay'* | *' --overlay'*)
    echo "tools/build.sh: GOFLAGS must not set -overlay, which this build uses itself" >&2
    exit 1
    ;;
esac
overlay=$("$checkout/tools/relay.sh" --overlay) || exit
(cd -- "$checkout" && go build -tags relayassets -overlay "$overlay" -o bin/lunar ./cmd/lunar) || exit

[ -z "$launch" ] || exec "$checkout/bin/lunar" "$@"
