#!/usr/bin/env bash
# Makes tools/macos/Lunar.icns from Lunar.svg, with tools that macOS includes.
# Needed only after a change to the drawing; tools/app.sh uses the result.
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/Lunar.iconset"

for size in 16 32 128 256 512; do
  for scale in 1 2; do
    name=icon_${size}x$size
    [ "$scale" = 1 ] || name=$name@2x
    pixels=$((size * scale))
    sips -s format png -z "$pixels" "$pixels" Lunar.svg --out "$work/Lunar.iconset/$name.png" >/dev/null
  done
done
iconutil -c icns -o Lunar.icns "$work/Lunar.iconset"
